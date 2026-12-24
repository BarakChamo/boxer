// Package box is boxer's core: resolve where we are, make sure the VM for that scope exists, run
// things in it, take it down. Every subcommand and every hook goes through here.
package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/BarakChamo/boxer/internal/sh"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// Error is the agent-readable refusal from requirements §3.6.
type Error struct {
	Reason string
	Cause  string
	Fix    string
	Scope  scope.Scope
	// err is what the refusal stands for, when it stands for something callers test with
	// errors.As: an interruption, which sets the exit status.
	err error
}

func (e *Error) Unwrap() error { return e.err }

func (e *Error) Error() string {
	fix := e.Fix
	if fix == "" {
		fix = "no agent-side fix; ask the operator"
	}
	// A refusal before any scope was resolved has none to name, and "scope: (, )" said nothing.
	var b strings.Builder
	fmt.Fprintf(&b, "boxer: %s\n", e.Reason)
	if e.Scope.Key != "" {
		fmt.Fprintf(&b, "  scope:     %s (%s, %s)\n", e.Scope.Slug(), e.Scope.Key, e.Scope.Isolation)
	}
	if e.Scope.Root != "" {
		fmt.Fprintf(&b, "  worktree:  %s\n", e.Scope.Root)
	}
	fmt.Fprintf(&b, "  cause:     %s\n  fix:       %s", e.Cause, fix)
	return b.String()
}

// Env is one resolved invocation.
type Env struct {
	CWD     string
	Harness string
	Cfg     config.Config
	Git     scope.Git
	Scope   scope.Scope
	ID      scope.Identity // what the harness said about the caller, for hooks that re-invoke boxer
	VM      vm.Backend
	Stderr  io.Writer
	// Warnings collected during resolution, printed by doctor and by run when relevant.
	Warnings []string
	// HeldBack is the warning naming configuration keys held back until `boxer trust`, or "". It
	// is also in Warnings; run prints only this one, because it changes what the command gets.
	HeldBack string
	// secretsWarned stops HostSecrets naming the same missing secret on every exec.
	secretsWarned bool
	// FromPack names a saved pack (`boxer pack save`) this sandbox must be created from, instead
	// of the automatic environment/harness/image ladder. It is set by `boxer pack use` only.
	FromPack string
	// keepID, when set, is the uid:gid the next create maps the host user to — rootless podman's
	// answer to a guest user that cannot otherwise write the worktree. See matchUserUID.
	keepID string
	// seen is the last machine Exists looked at, so a second reader in the same command does not
	// pay another smolvm start-up. See seenMachine; anything that changes the machine clears it.
	seen *vm.Machine
	// sigs watches for SIGINT and SIGTERM while Ensure or RestartServices runs, so the service
	// and ready steps can notice one; nil otherwise.
	sigs *signals
	// built is what buildImage produced this command: the tag, or on smolvm the archive, which
	// only exists once the build has run and so cannot be predicted by Image beforehand.
	built string
	// adopted is set when create found another boxer making this scope's machine and waited for
	// it: the machine is that process's, so this one must not delete it, whether its own start
	// fails or it is interrupted.
	adopted bool
	// running is the built image an existing sandbox was created from (see adoptRunningImage).
	running string
	// retry provisions a running sandbox again when its setup failed or its services did not
	// come up last time. See RetryFailedSetup.
	retry bool
	// cold is set once a warm run found the sandbox gone or stopped. See warm.
	cold bool
}

// Resolve builds an Env for cwd. harness may be empty; id fields may be empty.
// ConfigError is a boxer.toml or devcontainer.json that could not be loaded. It is not "boxer is not
// in use here": the repository asked for a sandbox and said how, so callers that route commands
// must refuse them rather than let them run on the host.
type ConfigError struct{ Err error }

func (c *ConfigError) Error() string { return c.Err.Error() }
func (c *ConfigError) Unwrap() error { return c.Err }

func Resolve(cwd, harness string, id scope.Identity) (*Env, error) {
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return nil, err
		}
	}
	// git reports symlink-resolved paths; cwd must match or the guest workdir falls back to the root.
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	g, err := scope.Detect(cwd)
	if err != nil {
		return nil, err
	}
	// The trust step comes first, before anything reads the configuration: every return below,
	// the refusals included, hands back what a person approved, and a hook that decides from a
	// refusal's configuration must not see a mode or passthrough the guest wrote.
	cfg, trustWarn, err := LoadTrusted(g.Toplevel, g.RepoRoot())
	if err != nil {
		return nil, &ConfigError{Err: err}
	}
	if harness != "" {
		cfg = cfg.ForHarness(harness)
	}
	// The first thing that knows the configuration turns the event stream on, so every later
	// emission in this process — hooks, MCP, run — uses the repository's own [telemetry] policy.
	obs.ConfigureFrom(cfg.Telemetry)
	backend, err := vm.Default(cfg.Backend)
	if err != nil {
		return nil, err
	}
	e := &Env{CWD: cwd, Harness: harness, Cfg: cfg, Git: g, ID: id, VM: backend, Stderr: os.Stderr}
	if trustWarn != "" {
		// An agent reads this in its session brief and after `boxer run`, and told to run `boxer
		// trust` it would approve a configuration it may have written itself; the hook refuses that.
		trustWarn += " Only a person can approve it: an agent should ask them to run `boxer trust`."
		e.HeldBack = trustWarn
		e.Warnings = append(e.Warnings, trustWarn)
	}
	if g.Toplevel == "" {
		// A bare repository has no working tree to mount; `git init` there is the wrong advice.
		if out, _ := scope.GitCommand(cwd, "rev-parse", "--is-bare-repository").Output(); strings.TrimSpace(string(out)) == "true" {
			return e, &Error{Reason: "this is a bare repository, which has no working tree to sandbox", Cause: "NO_REPOSITORY", Fix: "git worktree add ../<name> <branch>, then cd there"}
		}
		return e, &Error{Reason: "not inside a git repository", Cause: "NO_REPOSITORY", Fix: "cd into a git worktree, or `git init`"}
	}
	if !g.Linked {
		switch cfg.RequireWorktree {
		case "require":
			return e, &Error{Reason: "a linked git worktree is required here", Cause: "WORKTREE_REQUIRED", Scope: scope.Scope{Root: g.Toplevel},
				Fix: "git worktree add ../<name> -b <branch> && cd ../<name>"}
		case "warn":
			e.Warnings = append(e.Warnings, "running in the main checkout; a linked worktree isolates this agent's files")
		}
	}
	tag := ""
	if cfg.Integration == "inside" {
		tag = "inside"
	}
	isolation := cfg.Isolation
	if cfg.Worktree.Manage == "detect" && !g.Linked && isolation == "worktree" {
		// The worktree may still appear (the agent runs `git worktree add` mid-session); until
		// it does, the main checkout shares the repository sandbox rather than owning one.
		isolation = "repo"
		e.Warnings = append(e.Warnings, "worktree.manage = detect: no linked worktree yet, sharing the repository sandbox")
	}
	s, err := scope.ResolveTagged(isolation, cfg.OnMissingID, g, id, tag)
	if err != nil {
		return e, &Error{Reason: err.Error(), Cause: "SCOPE_UNRESOLVED", Scope: scope.Scope{Root: g.Toplevel},
			Fix: "set isolation = \"worktree\" in boxer.toml, or pass --session/--agent"}
	}
	if s.Degraded {
		e.Warnings = append(e.Warnings, "isolation degraded: "+s.Reason)
	}
	e.Scope = s
	if cfg.MountAt == config.HostPath {
		e.Cfg.MountAt = s.Root
		if !config.Mountable(s.Root) {
			e.Cfg.MountAt = config.Defaults().MountAt
			e.Warnings = append(e.Warnings, fmt.Sprintf("mount_at = \"host\" needs a path of letters, digits, '.', '_', '-' and '/', and %s is not one; the worktree is at %s in the sandbox", s.Root, e.Cfg.MountAt))
		}
	}
	// After e.Scope is set: PrepWarnings reads the worktree to find what it would get wrong.
	e.Warnings = append(e.Warnings, e.PrepWarnings()...)
	e.event(obs.Resolve, obs.OK, 0, map[string]any{"isolation": s.Isolation, "degraded": s.Degraded, "warnings": len(e.Warnings)})
	return e, nil
}

// BackendError is backendError for callers outside this package (the status command).
func (e *Env) BackendError(err error) error { return e.backendError(err) }

// backendError presents a backend that is not answering — a stopped docker daemon, a missing
// smolvm — as an agent-readable refusal rather than the raw "docker ps: ..." text, which has no
// cause or fix. A known condition (not found, not running) is left as it is.
func (e *Env) backendError(err error) error {
	if err == nil {
		return nil
	}
	if vm.IsNotFound(err) || vm.IsAlreadyExists(err) || vm.IsNotRunning(err) || errors.Is(err, vm.ErrUnsupported) {
		return err
	}
	var be *Error
	if errors.As(err, &be) {
		return err
	}
	be = Unavailable(e.VM, err)
	be.Scope = e.Scope
	return e.fail(be)
}

// Unavailable is the BACKEND_UNAVAILABLE refusal for a backend whose CLI failed with err. A
// runtime whose program is not on PATH was reported as "not answering", with a start command for
// a program that is not there to start; it is said to be missing, with how to install it.
func Unavailable(b vm.Backend, err error) *Error {
	if !vm.Installed(b) {
		return &Error{Reason: b.Name() + " is not installed: there is no " + vm.Bin(b) + " on PATH", Cause: "BACKEND_UNAVAILABLE",
			Fix: InstallBackend(b.Name(), runtime.GOOS)}
	}
	msg := strings.Join(strings.Fields(err.Error()), " ") // one line: podman's own message runs to two
	return &Error{Reason: b.Name() + " is not answering: " + msg, Cause: "BACKEND_UNAVAILABLE", Fix: StartBackend(b.Name(), runtime.GOOS)}
}

// InstallBackend is how a backend's program is installed, or another backend chosen.
func InstallBackend(backend, goos string) string {
	or := `, or set backend in boxer.toml to one that is installed (boxer backends lists them)`
	for _, name := range vm.Names {
		if b, err := vm.Default(name); err == nil && name != backend && vm.Installed(b) {
			or = `, or use ` + name + `, which is installed: set backend = "` + name + `"`
			if !vm.CapsOf(b).Allowlist {
				or += ` and, under [network], mode = "on"`
			}
			or += " in boxer.toml"
			break
		}
	}
	switch {
	case backend == "smolvm":
		return "curl -sSL https://smolmachines.com/install.sh | bash" + or
	case backend == "docker" && goos == "darwin":
		return "brew install --cask orbstack (or Docker Desktop)" + or
	case backend == "docker":
		return "install Docker Engine: https://docs.docker.com/engine/install/" + or
	case backend == "podman" && goos == "darwin":
		return "brew install podman && podman machine init && podman machine start" + or
	case backend == "podman":
		return "install podman with your package manager" + or
	case backend == "container":
		return "install Apple container from https://github.com/apple/container/releases, then: container system start" + or
	case backend == "unkernel":
		return "npm install -g unkernel (it needs Node 24.20 or newer)" + or
	}
	return "boxer doctor"
}

// StartBackend is the command that starts a backend's runtime, which is what a backend that is not
// answering usually needs. smolvm has no daemon to start, so doctor is the next step for it.
func StartBackend(backend, goos string) string {
	// A CLI the environment points somewhere else asks that place, and starting the local runtime
	// would not change its answer.
	if v := map[string]string{"docker": "DOCKER_HOST", "podman": "CONTAINER_HOST"}[backend]; v != "" && os.Getenv(v) != "" {
		return "unset " + v + " (it points " + backend + " at " + os.Getenv(v) + "), or start what it points at"
	}
	// So does a docker context other than the runtime's own: `DOCKER_CONTEXT=x` or `docker context
	// use x` aimed at a socket nothing serves was told to `orb start`, which started nothing new.
	if backend == "docker" {
		if fix := dockerContextFix(goos); fix != "" {
			return fix
		}
	}
	switch {
	case backend == "podman" && goos == "darwin":
		return "podman machine start"
	case backend == "podman":
		return "systemctl --user start podman.socket"
	case backend == "docker" && goos == "darwin":
		return startDockerDarwin()
	case backend == "docker":
		return "sudo systemctl start docker"
	case backend == "container":
		return "container system start"
	}
	return "boxer doctor"
}

// startError is the refusal for a sandbox that would not start. A host port another process holds
// is the usual cause on the container backends, and recreating the sandbox, the fix it was given,
// does not free it. Apple container does not say which port, so the ones it publishes are tried.
func (e *Env) startError(err error) *Error {
	low := strings.ToLower(err.Error())
	if !strings.Contains(low, "address already in use") && !strings.Contains(low, "port is already allocated") {
		return e.fail(&Error{Reason: "sandbox failed to start: " + err.Error(), Cause: "START_FAILED", Scope: e.Scope, Fix: "boxer up --recreate"})
	}
	specs := slices.Clone(e.Cfg.Network.Ports)
	if m, ok := e.seenMachine(); ok {
		for _, h := range PortsOf(m) {
			specs = append(specs, h+":0")
		}
	}
	// One line naming the port: the runtime's own message said it again in other words, and a
	// port held through a wildcard listener, which binding alone does not see, got no name at all.
	if busy := vm.BusyHostPorts(specs, nil); len(busy) > 0 {
		_, port, _ := net.SplitHostPort(busy[0])
		return e.fail(&Error{Reason: "sandbox failed to start: " + busyPorts(busy) + " in use by another process",
			Cause: "START_FAILED", Scope: e.Scope,
			Fix: "lsof -nP -iTCP:" + port + " -sTCP:LISTEN names what holds it; stop that, or change network.ports in boxer.toml"})
	}
	return e.fail(&Error{Reason: "sandbox failed to start: a host port in network.ports is in use (" + err.Error() + ")", Cause: "START_FAILED", Scope: e.Scope,
		Fix: "change network.ports in boxer.toml, or stop what holds the port"})
}

// LeftOn is the backend this worktree's sandbox was created on when that is no longer the one
// configured: a change of `backend` leaves it running where nothing on this backend sees it.
func (e *Env) LeftOn() string {
	for _, b := range createdOn(e.Scope.Key) {
		if b != e.VM.Name() {
			return b
		}
	}
	return ""
}

// dockerApps is where the macOS docker runtimes install; a test points it at a directory of its own.
var dockerApps = "/Applications"

// startDockerDarwin is the command that starts the docker runtime this Mac has. It was `open -a
// Docker` on every Mac, which on one running OrbStack or colima only fails.
func startDockerDarwin() string {
	app := func(name string) bool { _, err := os.Stat(filepath.Join(dockerApps, name)); return err == nil }
	bin := func(name string) bool { _, err := exec.LookPath(name); return err == nil }
	switch {
	case app("OrbStack.app") || bin("orb"):
		return "orb start"
	case app("Docker.app"):
		return "open -a Docker"
	case bin("colima"):
		return "colima start"
	}
	return "start your docker daemon (docker info to check)"
}

// dockerContextFix is the fix for a docker that is not answering through a context someone chose,
// and empty when the context is the one a runtime installs, whose fix is to start that runtime.
func dockerContextFix(goos string) string {
	ctx := os.Getenv("DOCKER_CONTEXT")
	if ctx != "" && !runtimeContext[ctx] {
		if noContext(ctx) {
			return "unset DOCKER_CONTEXT (it points docker at context " + ctx + ", which does not exist; docker context ls lists those that do)"
		}
		return "unset DOCKER_CONTEXT (it points docker at context " + ctx + "), or start what that context points at"
	}
	if ctx == "" {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(c, "docker", "context", "show").Output()
		if ctx = strings.TrimSpace(string(out)); err != nil || ctx == "" || runtimeContext[ctx] {
			return ""
		}
	}
	home := "default"
	if goos == "darwin" {
		home = map[string]string{"orb start": "orbstack", "open -a Docker": "desktop-linux", "colima start": "colima"}[startDockerDarwin()]
		if home == "" {
			home = "default"
		}
	}
	// Only a context that exists: `docker context use orbstack` on a host without that context fails.
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(c, "docker", "context", "ls", "--format", "{{.Name}}").Output()
	use, also := "docker context use "+home, ", or start what "+ctx+" points at"
	if !slices.Contains(strings.Fields(string(out)), home) {
		use = "docker context use <name>"
	}
	// One that does not exist points at nothing to start.
	if noContext(ctx) {
		return use + " (the current context, " + ctx + ", does not exist; docker context ls lists those that do)"
	}
	if use == "docker context use <name>" {
		return use + " (the current context, " + ctx + ", is not answering; docker context ls shows the others and where each points)" + also
	}
	return use + " (the current context, " + ctx + ", is not answering; docker context ls shows where each points)" + also
}

// noContext reports whether docker says it has no context named ctx. Asked without
// DOCKER_CONTEXT, which docker would otherwise list as a context whether or not it exists.
func noContext(ctx string) bool {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, "docker", "context", "inspect", ctx)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "DOCKER_CONTEXT=") })
	out, err := cmd.CombinedOutput()
	return err != nil && strings.Contains(string(out), "not found")
}

// runtimeContext names the docker contexts a runtime creates for itself.
var runtimeContext = map[string]bool{"default": true, "orbstack": true, "desktop-linux": true, "colima": true, "rancher-desktop": true}

// turns is a writer that several goroutines may use.
type turns struct {
	mu sync.Mutex
	w  io.Writer
}

func (t *turns) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.w.Write(p)
}

// event records one event for this Env; the scope and harness are always the same two fields.
func (e *Env) event(name, outcome string, d time.Duration, payload map[string]any) {
	if !obs.On() {
		return
	}
	obs.Emit(obs.Event{Name: name, Scope: e.Scope.Key, Harness: e.Harness, Outcome: outcome, Duration: d, Payload: payload})
}

// fail records the refusal and returns it, so every error contract boxer produces is also an event.
func (e *Env) fail(err *Error) *Error {
	e.event(obs.Err, obs.Failed, 0, map[string]any{"cause": err.Cause, "reason": err.Reason})
	return err
}

// Inside reports whether the harness itself runs in the guest (integration = "inside").
func (e *Env) Inside() bool { return e.Cfg.Integration == "inside" }

// MountAt is the guest path of the worktree: the host path in inside mode, so every path the
// harness sees is valid on both sides; the configured mount otherwise. A sandbox already looked at
// answers with where its worktree really is: a mount_at changed since it was created does not move
// the mount, and commands sent to the new path found nothing there.
func (e *Env) MountAt() string {
	if e.Inside() {
		return e.Scope.Root
	}
	if e.seen != nil && e.seen.Labels[mountAtLabel] != "" {
		return e.seen.Labels[mountAtLabel]
	}
	return e.Cfg.MountAt
}

// mountAtLabel records the guest path the worktree was mounted at when the sandbox was created.
const mountAtLabel = vm.LabelPrefix + "mount_at"

// InsideHooks are supplied by package inside to avoid an import cycle: extra volumes, hosts, and
// the default image for inside mode.
var InsideHooks struct {
	// Mounts and AllowHosts are for one harness, or for every one when harness is "".
	Mounts     func(harness string) []string
	AllowHosts func(harness string) []string
	Image      string
	// InstallLine returns the harness's install command; it is part of the harness pack key so a
	// changed install line invalidates old packs.
	InstallLine func(harness string) string
}

// Image returns the guest image and the reason it was chosen (R-GUEST-1).
func (e *Env) Image() (string, string) {
	if e.built != "" {
		return e.built, "built from " + e.Cfg.Build
	}
	if e.running != "" {
		return e.running, "built from " + e.Cfg.Build
	}
	if e.Cfg.Build != "" {
		return e.buildTag(), "built from " + e.Cfg.Build
	}
	if e.Cfg.Smolfile != "" {
		return "", "smolfile " + e.Cfg.Smolfile
	}
	if e.Cfg.Image != "" {
		return e.Cfg.Image, "image from " + e.Cfg.Sources["image"]
	}
	if e.Inside() && InsideHooks.Image != "" {
		return InsideHooks.Image, "inside mode default (node for the harness)"
	}
	if e.VM != nil && e.VM.Name() == "unkernel" {
		return "alpine", "unkernel boots its own distributions, not a language image"
	}
	file, image := DetectedImage(e.Scope.Root)
	if file == "" {
		return image, "no lockfile found; boxer base"
	}
	return image, "detected " + file
}

// DetectedImage is the image for the first lockfile in detectors that root has, and that file: ""
// with boxer's base image when it has none.
func DetectedImage(root string) (file, image string) {
	for _, d := range detectors {
		if _, err := os.Stat(filepath.Join(root, d.file)); err == nil {
			return d.file, d.image
		}
	}
	return "", "debian:bookworm-slim"
}

// detectors map a lockfile to a guest image. Every entry is the *slim* variant, and that is a
// performance decision with a real trade-off behind it.
//
// A microVM boots by attaching the image's filesystem, so image size is start-up time, paid on
// every `boxer up` and every recreate. Measured on an M4, `boxer up` with the pack already built
// (bench/DEVSERVER.md has the method and the first-pack-build times):
//
//	node:24-bookworm        9.5s
//	node:24-bookworm-slim   2.5s
//	node:24-alpine          1.7s
//	alpine:3.21             0.6s
//
// The fat variants were costing 6 seconds of start-up for compilers and manpages almost no
// project uses. The trade is that a slim image has no build toolchain: a dependency that compiles
// from source (node-gyp, a Python package with no wheel) fails where it used to work. The fix is
// one line of `image_setup`, which is snapshotted into the pack and so is paid once rather than
// per start — see docs/troubleshooting.md.
//
// Alpine is faster still, and is not the default: it is musl rather than glibc, so a prebuilt
// binary that only ships a glibc build stops working, and that failure is much harder to read
// than a missing compiler. `image = "node:24-alpine"` is one line for anyone who wants it.
var detectors = []struct{ file, image string }{
	// Ruby and JVM first: a Rails or Spring app often carries a package.json for its assets, and
	// the language that runs the server is the one the image has to have.
	{"Gemfile.lock", "ruby:3-slim-bookworm"},
	{"pom.xml", "maven:3-eclipse-temurin-21"},
	{"build.gradle", "gradle:8-jdk21"},
	{"build.gradle.kts", "gradle:8-jdk21"},
	{"bun.lock", "oven/bun:1-slim"},
	{"bun.lockb", "oven/bun:1-slim"},
	{"pnpm-lock.yaml", "node:24-bookworm-slim"},
	{"package-lock.json", "node:24-bookworm-slim"},
	{"yarn.lock", "node:24-bookworm-slim"},
	{"uv.lock", "python:3.12-slim-bookworm"},
	{"requirements.txt", "python:3.12-slim-bookworm"},
	{"pyproject.toml", "python:3.12-slim-bookworm"},
	{"Cargo.lock", "rust:1-slim-bookworm"},
	// golang publishes no slim tag; the alpine one is a musl build and Go binaries are static, so
	// the usual musl objection does not apply unless the build needs cgo.
	{"go.sum", "golang:1-alpine"},
	{"go.mod", "golang:1-alpine"},
	{"composer.lock", "composer:2"},
	{"mix.lock", "elixir:1.18-slim"},
}

// languageTools are the programs a project in a language the default intercept list does not
// cover runs to build and test, keyed by the file that marks such a project. The default list
// cannot grow within 1.x, so doctor, the session brief and `boxer init` name what is missing.
var languageTools = []struct {
	file  string
	tools []string
}{
	{"Gemfile", []string{"ruby", "bundle", "rake", "rails", "rspec"}},
	{"pom.xml", []string{"mvn", "mvnw", "java"}},
	{"build.gradle", []string{"gradle", "gradlew", "java"}},
	{"build.gradle.kts", []string{"gradle", "gradlew", "java"}},
	{"composer.json", []string{"php", "composer"}},
	{"mix.exs", []string{"mix", "elixir", "iex"}},
	{"*.sln", []string{"dotnet"}},
	{"*.slnx", []string{"dotnet"}},
	{"*.csproj", []string{"dotnet"}},
}

// HostTools lists the programs this project builds and tests with that are not intercepted, and so
// run on the host.
func HostTools(root string, intercepted []string) []string {
	if slices.Contains(intercepted, "*") {
		return nil
	}
	entries, _ := os.ReadDir(root)
	var missing []string
	for _, l := range languageTools {
		if !slices.ContainsFunc(entries, func(d os.DirEntry) bool { ok, _ := filepath.Match(l.file, d.Name()); return ok }) {
			continue
		}
		for _, t := range l.tools {
			if !slices.Contains(intercepted, t) && !slices.Contains(missing, t) {
				missing = append(missing, t)
			}
		}
	}
	return missing
}

// IsLocalImage reports whether image names something on this machine rather than a registry: a
// `docker save` archive, an extracted rootfs directory, or stdin. A repository that builds its own
// image with its own tooling hands boxer the result this way, which is how E2B and Modal work too:
// the build happens outside the sandbox runtime.
func IsLocalImage(image string) bool { return config.LocalImage(image) }

// registryHosts returns the hosts a pull of image needs, since pulls happen in the guest.
func registryHosts(image string) []string {
	// A local image is not pulled, so it needs no registry host. smolvm takes a `docker save`
	// archive, a rootfs directory, or stdin as an image, and opening Docker Hub for one of those
	// widens the allowlist for a fetch that never happens.
	if IsLocalImage(image) {
		return nil
	}
	host := "docker.io"
	if i := strings.Index(image, "/"); i > 0 && strings.ContainsAny(image[:i], ".:") {
		host = image[:i]
	}
	switch host {
	case "docker.io", "index.docker.io":
		return []string{"registry-1.docker.io", "auth.docker.io", "production.cloudflare.docker.com", "index.docker.io"}
	case "ghcr.io":
		return []string{"ghcr.io", "pkg-containers.githubusercontent.com"}
	case "mirror.gcr.io", "gcr.io":
		// Google's Docker Hub mirror serves blobs from GCS; it has no anonymous pull quota to hit.
		return []string{host, "storage.googleapis.com"}
	case "public.ecr.aws":
		return []string{host, "d2glxqk2uabbnd.cloudfront.net"}
	default:
		return []string{host}
	}
}

// Exists reports the VM's current state without changing it.
func (e *Env) Exists() (vm.Machine, bool, error) {
	m, ok, err := e.VM.Status(e.Scope.Key)
	if err == nil && ok {
		e.seen = &m
	}
	return m, ok, err
}

// seenMachine returns the machine this Env has already looked at, asking smolvm only if it has
// not. Every smolvm invocation costs about 19ms of CLI start-up before it does anything, and a
// warm `boxer run` used to spend three of them: one in Ensure to check the sandbox is there, one
// for the command, and a third *after the command returned* purely to read a label for the run
// record. The third asked for state the first had already fetched in the same process.
//
// The memo is cleared wherever boxer changes the machine, so it can only ever be as stale as the
// process is long — which is one command.
func (e *Env) seenMachine() (vm.Machine, bool) {
	if e.seen != nil {
		return *e.seen, true
	}
	m, ok, err := e.Exists()
	return m, ok && err == nil
}

// Ensure makes the scope's VM exist and run. It creates only when allowed; `run` passes
// config.Has(CreateOn, "run"), hooks pass their own event. A per-scope file lock serialises
// concurrent callers (a SessionStart hook and the first tool call arrive together), because two
// smolvm creates or starts for one machine race into "connection closed".
func (e *Env) Ensure(allowCreate, recreate bool) (created bool, err error) {
	start := time.Now()
	defer func() {
		outcome := obs.OK
		if err != nil {
			outcome = obs.Failed
		}
		image, why := e.Image()
		e.event(obs.Provision, outcome, time.Since(start), map[string]any{"created": created, "image": image, "image_reason": why})
	}()
	// Provisioning is the moment worth sweeping at: it is when boxer is about to spend storage,
	// and when a host that has drifted full is most likely to be about to fail.
	// Marked used first: the sweep it starts must not find this sandbox idle and stop it on
	// the way in, which is the likeliest moment for an idle sandbox to be reclaimed.
	touchLastUsed(e.Scope.Key)
	// A call that ends with no sandbox, refused or interrupted before one was made, takes back the
	// stamp and the lock file it just wrote: they described a sandbox that never existed. After
	// the unlock, which is why it is deferred first. The stamp goes only with a lock nobody else
	// holds: another boxer waiting on the lock is about to make the sandbox the stamp describes.
	absent := false
	defer func() {
		if err != nil && absent && !created {
			if _, ok, serr := e.VM.Status(e.Scope.Key); serr == nil && !ok && removeLocks(e.Scope.Key) {
				_ = os.Remove(filepath.Join(stateRoot(), "last-used", e.Scope.Key))
			}
		}
	}()
	e.ReclaimDetached()
	unlock, err := lockScope(e.Scope.Key)
	if err != nil {
		var be *Error
		if errors.As(err, &be) {
			be.Scope = e.Scope
			return false, e.fail(be)
		}
		return false, err
	}
	defer unlock()
	// SIGINT and SIGTERM are caught from here to the end of provisioning, the ready wait included.
	// A signal used to end boxer outright between smolvm's `machine create` returning and the start,
	// during the start, or while the mount came up, which left a machine in state `created` holding
	// the forwarded ports and printed nothing; and during the services and the ready wait it was
	// ignored, reported as a transport failure, or ended boxer silently between two probes. It is
	// now acted on at once at the backend calls and waits below, and at the next step otherwise. A
	// sandbox this call created is deleted, one that was there already is left as it was, and the
	// refusal says which. A second signal ends boxer without cleaning up.
	sigs := watchSignals(e.Stderr)
	e.sigs = sigs
	// began is set once a create has been asked for: from then on an interrupt deletes the machine,
	// unless the create adopted another boxer's (e.adopted).
	began := false
	phase := "the sandbox was being provisioned"
	defer func() {
		sigs.stop()
		e.sigs = nil
		var be *Error
		if errors.As(err, &be) && be.Cause == "INTERRUPTED" {
			return
		}
		var intr *vm.Interrupted
		sig := sigs.caught()
		if errors.As(err, &intr) && sig == 0 {
			sig = intr.Signal
		}
		if sig == 0 {
			return
		}
		// Deleted with whatever the create left: the machine, its directory and its boot process.
		// Nothing about the signal is carried into the delete, which runs to its end. A machine
		// another boxer was creating, which this one waited for, is that one's and is left.
		removed := began && !e.adopted
		if removed {
			sigs.settle(vm.KillAfter + time.Second)
			e.discardCreated()
		}
		err = e.interruptedProvision(sig, removed, phase)
		created = false
	}()
	checkpoint := func() error {
		if sig := sigs.caught(); sig != 0 {
			return &vm.Interrupted{Signal: sig}
		}
		return nil
	}
	// Host-side prep runs alongside provisioning rather than before it. It touches only the
	// worktree, and provisioning touches only the backend, so the two have nothing to contend
	// over — and a pack boot is ~1.6s of otherwise dead time to install into. Joined before
	// `setup`, which is the first step that could observe what prep wrote.
	// Both sides say what they do, and a caller's buffer takes one writer at a time. A file does already,
	// and stays the terminal it may be.
	if w := e.Stderr; w != nil {
		if _, file := w.(*os.File); !file {
			e.Stderr = &turns{w: w}
			defer func() { e.Stderr = w }() // after prep has joined, below
		}
	}
	prep := make(chan error, 1)
	var cloned time.Time // when an earlier setup's result was put in the worktree
	go func() {
		err := e.Prep()
		if err == nil && e.reuseSetup() {
			cloned = time.Now()
		}
		prep <- err
	}()
	var prepErr error
	var prepOnce sync.Once
	joinPrep := func() error {
		prepOnce.Do(func() { prepErr = <-prep })
		return prepErr
	}
	// Every exit from here must join, or the process can end while prep is still writing to the
	// worktree — including the early returns below.
	defer func() {
		if perr := joinPrep(); perr != nil && err == nil {
			err = perr
		}
	}()

	if e.FromPack != "" {
		if _, err := e.fromPackPath(); err != nil {
			return false, err
		}
	}
	m, ok, err := e.Exists()
	if err != nil {
		return false, e.backendError(err)
	}
	if ok && !recreate && e.replaced(m) {
		if !allowCreate {
			return false, e.fail(&Error{Reason: "this scope's sandbox was made for a worktree that has since been deleted", Cause: "NO_SANDBOX", Scope: e.Scope, Fix: "boxer up"})
		}
		fmt.Fprintln(e.Stderr, "boxer: this worktree was deleted and made again since its sandbox was created; making a new sandbox")
		recreate = true
	}
	if ok && recreate {
		// The working sandbox is only given up for one the configuration can actually make.
		if err := e.refusal(); err != nil {
			return false, err
		}
		if err := e.obtainImage(); err != nil {
			return false, err
		}
		stopped, err := e.portsFree(m)
		if err != nil {
			return false, err
		}
		if err := e.deleteVM(); err != nil {
			// The sandbox stays, so it is put back as it was found.
			if stopped {
				_ = e.restartKept()
			}
			return false, err
		}
		ok = false
	}
	absent = !ok
	if ok {
		e.warnDrift(m)
		if back := e.ResolvesNow(m); len(back) > 0 {
			fmt.Fprintln(e.Stderr, "boxer: warning: "+ResolvesNowWarning(back))
		}
		e.adoptRunningImage(m)
	}
	if !ok {
		if !allowCreate {
			return false, e.fail(&Error{Reason: "no sandbox exists for this scope", Cause: "NO_SANDBOX", Scope: e.Scope, Fix: "boxer up"})
		}
		// The scope's sandbox on another backend, left by a change of `backend`, keeps running
		// where nothing on this backend sees it, and shares this worktree's state and volumes.
		if prev := e.LeftOn(); prev != "" {
			fmt.Fprintf(e.Stderr, "boxer: warning: this worktree's sandbox on %s is still there, and shares its volumes with the new one on %s; "+
				"remove it with: BOXER_BACKEND=%s boxer down\n", prev, e.VM.Name(), prev)
		}
		if err := checkpoint(); err != nil {
			return false, err
		}
		began = true
		if err := e.create(); err != nil {
			return false, err
		}
		setCreatedOn(e.Scope.Key, e.VM.Name())
		// A backend that cannot carry boxer's label gets the mark on boxer's side instead, so
		// `ls` and `gc` can still tell this machine apart from one boxer did not create.
		vm.RecordOwned(e.VM, e.Scope.Key)
		created = !e.adopted
	} else if p := provisioned(e.Scope.Key); m.Running() && p != "" && (!e.retry || p == "ok") && provisionedSetup(e.Scope.Key, setupHash(e.Cfg)) {
		e.warnStartChanged()
		// A running sandbox's routes are registered, but the proxy serving them may not be: it
		// does not survive a reboot or a crash. Checking is a pid-file read; starting it is paid
		// only when it is actually down.
		if e.Cfg.URLs.Enabled && len(e.Cfg.Network.Ports) > 0 && proxyDown() {
			if err := ensureProxy(e.Scope.Root); err != nil {
				fmt.Fprintf(e.Stderr, "boxer: warning: %v\n", err)
			}
		}
		e.rememberWarm()
		return false, nil
	}
	// Cleared before provisioning and set once setup has run, so a sandbox whose setup failed or
	// was interrupted is provisioned again by the next command rather than taken as ready because
	// it is running. A running one is not started again. Which `start` list its services run is
	// kept: they are still running it.
	launched := provisionedField(e.Scope.Key, 2)
	wasUnready := provisioned(e.Scope.Key) == "unready"
	setProvisioned(e.Scope.Key, "")
	phase = "the sandbox was starting"
	if ok && m.Running() {
		// fall through to the provisioning steps; each skips what is already done
	} else if err := sigs.during(func() error { return e.VM.Start(e.Scope.Key) }); err != nil {
		var intr *vm.Interrupted
		if errors.As(err, &intr) {
			return created, err
		}
		// Another boxer may have started it meanwhile: a start that lost that race is no failure.
		// A machine that failed to start is left for the next command, not deleted: a boxer that
		// does not share this one's locks (an older boxer, which took only the state directory's,
		// or one run with another HOME or XDG_CACHE_HOME) can start the same machine at once, and
		// the loser deleting it ended the winner's boot. Busy host ports, the usual reason a start
		// fails, are refused before create.
		if m2, ok2, xerr := e.Exists(); xerr != nil || !ok2 || !m2.Running() {
			return created, e.startError(err)
		}
	}
	if err := checkpoint(); err != nil {
		return created, err
	}
	if err := e.awaitMount(10); err != nil {
		// A container can keep the stale mount for its whole life rather than for a second, so
		// waiting longer is not the fix: a new container gets a new mount. Only for one this call
		// created — recreating a sandbox someone else is using would pull it out from under them.
		if !created {
			return created, err
		}
		fmt.Fprintf(e.Stderr, "boxer: the new sandbox's worktree mount is stale; recreating it once\n")
		if derr := e.deleteVM(); derr != nil {
			return created, err
		}
		if cerr := e.create(); cerr != nil {
			return created, cerr
		}
		vm.RecordOwned(e.VM, e.Scope.Key)
		if serr := e.VM.Start(e.Scope.Key); serr != nil {
			return created, e.startError(serr)
		}
		if err := e.awaitMount(25); err != nil {
			return created, err
		}
	}
	// A user that image_setup creates (devcontainer's onCreateCommand adding remoteUser) is not
	// there yet, and is matched once image_setup has run.
	userLater, err := e.matchUserUID(false)
	if err != nil {
		return created, err
	}
	// The sandbox is whole from here. A signal during image_setup or setup stops that step in the
	// sandbox (guestExec), and the sandbox stays, so the next command runs the step again; one
	// between the steps is acted on at the next checkpoint. One that arrived before this is too.
	if err := checkpoint(); err != nil {
		return created, err
	}
	// URLs are registered alongside setup rather than after it: they depend only on the host
	// ports, which are fixed once the machine exists, and three portless calls are otherwise a
	// few hundred milliseconds added to every start. Output is held until the join so it cannot
	// interleave with setup's.
	if e.Cfg.URLs.Enabled {
		if m, ok, err := e.Exists(); err == nil && ok {
			var buf bytes.Buffer
			done := make(chan struct{})
			go func() { e.publishURLs(m, &buf); close(done) }()
			var once sync.Once
			defer once.Do(func() { <-done; _, _ = e.Stderr.Write(buf.Bytes()) })
		}
	}
	// Two halves, in order. The image half changes the guest and is snapshotted; the worktree half
	// prepares the files the host mounted, and a snapshot can never stand in for it.
	ranImageSetup, err := e.imageSetup()
	if err != nil {
		return created, err
	}
	if userLater {
		if _, err := e.matchUserUID(true); err != nil {
			return created, err
		}
	}
	if ranImageSetup {
		e.PackEnv()
	}
	// Join before setup, not at return: setup prepares the same worktree prep was writing to, and
	// the two running at once is a race over one directory.
	if err := joinPrep(); err != nil {
		return created, err
	}
	if stale := vm.CapsOf(e.VM).Stale; !cloned.IsZero() && time.Since(cloned) < stale {
		e.freshen(stale, stale-time.Since(cloned))
	}
	if err := e.setup(); err != nil {
		var intr *vm.Interrupted
		if errors.As(err, &intr) {
			return created, err // left unstamped, so the next command provisions again
		}
		// Concluded, not interrupted: the sandbox stays usable, because the agent needs it to
		// find out why, and repeating a failing setup before every command would stop it doing
		// anything else. `boxer up` tries again.
		setProvisioned(e.Scope.Key, "failed "+setupHash(e.Cfg))
		return created, err
	}
	// "unready" until `ready` passes. `run` takes an unready sandbox as provisioned: a service that
	// never comes up is something an agent needs to run commands to debug, and holding every
	// command for ready_timeout would stop it. `up` provisions it again and waits for ready, so it
	// never reports up a sandbox whose last ready failed.
	setProvisioned(e.Scope.Key, strings.TrimSpace("unready "+setupHash(e.Cfg)+" "+launched))
	if err := checkpoint(); err != nil {
		return created, err
	}
	// Services come after the snapshot: a pack should carry what is installed, not a process that
	// was running when it was taken.
	phase = "its services were starting"
	if err := e.startServices(); err != nil {
		return created, err
	}
	// After a NOT_READY only `up` waits for ready again. Anything else provisioning the sandbox
	// once more (a setup list changed since) leaves it unready rather than hold its command for
	// ready_timeout, as it does when nothing needed provisioning.
	if wasUnready && !e.retry {
		e.warnStartChanged()
		return created, nil
	}
	phase = "boxer waited for it to be ready"
	if err := e.waitReady(); err != nil {
		return created, err
	}
	if err := checkpoint(); err != nil {
		return created, err
	}
	restamp(e.Scope.Key, "ok", "")
	e.warnStartChanged()
	return created, nil
}

// startHash names one `start` list.
func startHash(cfg config.Config) string {
	h := sha256.Sum256([]byte(strings.Join(cfg.Start, "\x00")))
	return hex.EncodeToString(h[:4])
}

// warnStartChanged says so when the `start` list changed after its services were launched. They
// launch when the sandbox starts, so a running sandbox keeps the old ones until a restart.
func (e *Env) warnStartChanged() {
	if was := provisionedField(e.Scope.Key, 2); was != "" && was != startHash(e.Cfg) {
		fmt.Fprintln(e.Stderr, "boxer: warning: the `start` list changed since the services were launched, and the sandbox still runs the old ones; fix: boxer restart")
	}
}

// settingLabel prefixes the labels that record, as a short hash each, the settings a sandbox was
// created with.
const settingLabel = vm.LabelPrefix + "set."

// createdSettings are the settings a backend takes once, at create, and never again: a running
// sandbox keeps the network, mounts and size it was made with whatever boxer.toml says now.
//
// What is hashed is what the sandbox gets, in a form that only changes when it does: the hosts it
// may reach with presets expanded, so a preset and the same hosts written out are one allowlist
// (a preset whose hosts an upgrade changes is then drift, and is); every list sorted, so a reordering is not a change; and memory in MiB as the
// configuration check reads it, so "1G", "1g", "1GiB", "1024M" and "1024" are one size. The host
// list counts only where it is enforced, mode "allowlist" on a backend with an allowlist: anywhere
// else editing it changes nothing in the sandbox. An image is compared as the reference it names,
// so "alpine", "alpine:latest" and "docker.io/library/alpine" are one image.
func (e *Env) createdSettings() map[string]string {
	n := e.Cfg.Network
	memory := any(e.Cfg.Memory)
	if mib, err := config.MemoryMiB(e.Cfg.Memory); err == nil {
		memory = mib
	}
	// The resolver is smolvm's alone, and only for a guest with a network; the container backends
	// never pass it on, so a change to it changes nothing there. The empty value keeps the hash a
	// sandbox was labelled with before.
	dns := n.DNS
	if e.VM.Name() != "smolvm" || n.Mode == "off" {
		dns = ""
	}
	network := []any{n.Mode, dns}
	if n.Mode == "allowlist" && vm.CapsOf(e.VM).Allowlist {
		// The hosts the guest can reach, presets expanded: a preset and its hosts written out are
		// one allowlist, and `capsule replay`, which records them expanded, warned of a change.
		var hosts []string
		for _, h := range n.AllowedHosts() {
			if h = strings.ToLower(h); !slices.Contains(hosts, h) { // a host name is the same host in any case
				hosts = append(hosts, h)
			}
		}
		network = append(network, sortedCopy(hosts))
		if n.EnforceSNI {
			network = append(network, "sni")
		}
	}
	ports := make([]string, len(n.Ports))
	for i, p := range n.Ports {
		ports[i] = samePort(p)
	}
	mounts := make([]string, len(e.Cfg.Mounts))
	for i, m := range e.Cfg.Mounts {
		mounts[i] = sameMount(m)
	}
	vals := map[string]any{
		"image":           []string{imageRef(e.Cfg.Image), e.Cfg.Build, e.Cfg.Smolfile},
		"network":         network,
		"network_written": e.writtenNetwork(),
		"ports":           sortedCopy(ports),
		"mounts":          sortedCopy(mounts),
		"volumes":         sortedCopy(e.Cfg.Volumes),
		"mount_at":        e.Cfg.MountAt,
		"sandbox_git":     e.Cfg.SandboxGit,
		"cpus":            e.Cfg.CPUs,
		"memory":          memory,
	}
	out := make(map[string]string, len(vals))
	for k, v := range vals {
		sum := sha256.Sum256(fmt.Appendf(nil, "%q", v))
		out[k] = hex.EncodeToString(sum[:4])
	}
	return out
}

// samePort spells a port forward one way for the drift check: a `/tcp` suffix is the default, and
// a host:guest with no address is bound to 127.0.0.1 anyway, so "18081:8081", "18081:8081/tcp" and
// "127.0.0.1:18081:8081" are one forward. The short form is the one kept, so a sandbox labelled
// before this spelled the usual forward the same way.
func samePort(p string) string {
	p = strings.TrimSuffix(p, "/tcp")
	if rest, ok := strings.CutPrefix(p, "127.0.0.1:"); ok && strings.Count(rest, ":") == 1 {
		return rest
	}
	return p
}

// sameMount spells a mount's host path one way for the drift check: cleaned, so a trailing slash
// or a `..` is not a change, and under the home directory as `~/`, so the `~` form and the full
// path are one mount. A path that is neither absolute nor `~/` is left as written.
func sameMount(m string) string {
	host, rest, found := strings.Cut(m, ":")
	if !strings.HasPrefix(host, "/") && !strings.HasPrefix(host, "~/") {
		return m
	}
	host = filepath.Clean(host)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if r, ok := strings.CutPrefix(host, filepath.Clean(home)+"/"); ok {
			host = "~/" + r
		}
	}
	if found {
		return host + ":" + rest
	}
	return host
}

// imageRef spells a Docker Hub reference one way: no docker.io/ or library/ prefix, and an
// explicit tag. A local archive or rootfs, a digest and any other registry are left as written.
func imageRef(image string) string {
	if image == "" || IsLocalImage(image) {
		return image
	}
	for _, p := range []string{"docker.io/", "index.docker.io/"} {
		image = strings.TrimPrefix(image, p)
	}
	image = strings.TrimPrefix(image, "library/")
	if !strings.Contains(image, "@") && !strings.Contains(image[strings.LastIndex(image, "/")+1:], ":") {
		image += ":latest"
	}
	return image
}

// Drift names the create-time settings boxer.toml has changed since m was created. A sandbox
// created before boxer recorded them has nothing to compare and reports none.
func (e *Env) Drift(m vm.Machine) []string {
	var changed []string
	now := e.createdSettings()
	for k, v := range now {
		was, ok := m.Labels[settingLabel+k]
		if !ok || was == v || k == "network_written" {
			continue
		}
		// The network is unchanged when either form matches: the reachable hosts (a preset
		// written out as its hosts, a capsule replayed) or the hosts and presets as written (a
		// preset whose hosts an upgrade moved). A sandbox labelled before the expanded form
		// carries the written one under "network".
		if k == "network" && (was == now["network_written"] || m.Labels[settingLabel+"network_written"] == now["network_written"]) {
			continue
		}
		changed = append(changed, k)
	}
	if e.dockerfileChanged(m) {
		changed = append(changed, "build")
	}
	sort.Strings(changed)
	return changed
}

// writtenNetwork is the network as boxer.toml spells it: the hosts and the presets as written,
// which is how sandboxes were labelled before the hosts were expanded.
func (e *Env) writtenNetwork() []any {
	n := e.Cfg.Network
	dns := n.DNS
	if e.VM.Name() != "smolvm" || n.Mode == "off" {
		dns = ""
	}
	network := []any{n.Mode, dns}
	if n.Mode == "allowlist" && vm.CapsOf(e.VM).Allowlist {
		hosts := make([]string, len(n.AllowHosts))
		for i, h := range n.AllowHosts {
			hosts[i] = strings.ToLower(h)
		}
		network = append(network, sortedCopy(hosts), sortedCopy(n.AllowPresets))
	}
	return network
}

// dirLabel holds the identity of the directory a sandbox was made for.
const dirLabel = vm.LabelPrefix + "dir"

// replaced reports whether the directory m mounts has been deleted and another made at its path. m still
// holds the deleted one: every command in it fails, and nothing but a new sandbox helps. With --scope, m
// can be another worktree's, about which this one's directory says nothing.
func (e *Env) replaced(m vm.Machine) bool {
	made := m.Labels[dirLabel]
	return made != "" && m.Labels[vm.LabelPrefix+"root"] == e.Scope.Root && made != dirID(e.Scope.Root)
}

// warnDrift says so when the sandbox m no longer matches boxer.toml. It does not recreate: that
// throws away whatever is installed in the sandbox, which is the person's call to make.
func (e *Env) warnDrift(m vm.Machine) {
	if d := e.Drift(m); len(d) > 0 {
		fmt.Fprintln(e.Stderr, DriftWarning(d))
	}
}

// DriftWarning is the line that names the settings a sandbox has not picked up. The change may be
// boxer.toml's, the person's own settings, or a held-back value that `boxer trust` just approved,
// so it names the configuration in effect rather than a file.
func DriftWarning(changed []string) string {
	return "boxer: warning: the configuration in effect now differs from the one this sandbox was created with (" +
		strings.Join(changed, ", ") + "), and the sandbox still runs with the old settings; fix: boxer up --recreate"
}

// refusal is what create would refuse without asking the backend: a setting this backend cannot
// honour, or a value that cannot be read. A recreate asks first, because it deletes the working
// sandbox before creating, and a refusal after the delete left nothing at all.
func (e *Env) refusal() error {
	caps := vm.CapsOf(e.VM)
	var err error
	switch {
	case e.Cfg.Network.Mode == "allowlist" && !caps.Allowlist:
		err = vm.Unsupported(e.VM, `enforce network.mode = "allowlist"`,
			`use "off" or "on", or set backend = "smolvm" to keep the allowlist`)
	case e.Cfg.Smolfile != "" && !caps.Packs:
		err = vm.Unsupported(e.VM, "build from a Smolfile", "set `image` to an OCI reference instead")
	default:
		err = vm.RefusePorts(e.VM, e.Cfg.Network.Ports)
		if u, ok := e.VM.(vm.Unkernel); ok {
			image, _ := e.Image()
			mib, _ := config.MemoryMiB(e.Cfg.Memory) // a value it cannot read is refused below
			err = u.Refuse(vm.CreateSpec{Image: image, Ports: e.Cfg.Network.Ports, MemoryMiB: mib, CPUs: e.Cfg.CPUs})
		}
	}
	if err != nil {
		return e.fail(&Error{Reason: err.Error(), Cause: "UNSUPPORTED", Scope: e.Scope,
			Fix: "change the setting it names, or set a backend that supports it"})
	}
	if _, err := config.MemoryMiB(e.Cfg.Memory); err != nil {
		return e.fail(&Error{Reason: err.Error(), Cause: "CONFIG_INVALID", Scope: e.Scope,
			Fix: "set memory = \"4G\" in boxer.toml"})
	}
	return nil
}

// obtainImage gets what the next create boots, before a recreate deletes the sandbox that works
// for it: a misspelt image used to cost the sandbox, and the create after the delete failed with
// nothing in its place. On smolvm that is the pack the create then boots from; on a container
// runtime, a pull; for `build`, the build, whose result create reuses.
func (e *Env) obtainImage() error {
	if e.FromPack != "" || e.Cfg.Smolfile != "" {
		return nil // a named pack was checked already, and a Smolfile is built by the create itself
	}
	if e.Cfg.Build != "" {
		built, err := e.buildImage()
		if err != nil {
			return err
		}
		e.built = built
		return nil
	}
	image, _ := e.Image()
	if image == "" || IsLocalImage(image) {
		return nil
	}
	var err error
	switch b := e.VM.(type) {
	case vm.Puller:
		err = b.Pull(image)
	case vm.Packer:
		if e.envPack(image) == "" && e.harnessPack(image) == "" {
			_, err = e.packed(image)
		}
	}
	var intr *vm.Interrupted
	if err == nil || errors.As(err, &intr) {
		return err
	}
	return e.fail(&Error{Reason: fmt.Sprintf("the image %s could not be obtained, so the sandbox was kept: %v", image, err),
		Cause: "CREATE_FAILED", Scope: e.Scope, Fix: "check `image` in boxer.toml, then: boxer up --recreate"})
}

// portsFree refuses a recreate when a fixed host port the configuration forwards is held by another
// process: the working sandbox was deleted, and the new one then failed to start with the port in
// use, which left nothing. A port the sandbox m holds itself is its own to give up, and its
// port.* labels say which those are. stopped reports that m was stopped to find out, which only a
// busy port its labels cannot vouch for needs (see mayHold): stopping one ends its in-flight
// commands and restarts its services, so it is not done when the labels can answer.
func (e *Env) portsFree(m vm.Machine) (stopped bool, err error) {
	own := PortsOf(m)
	busy := e.busyForRecreate(own)
	if len(busy) > 0 && m.Running() && mayHold(m, e.Cfg.Network.Ports, busy) {
		if err := e.stopVM(); err != nil {
			return false, e.backendError(err)
		}
		// docker under OrbStack keeps listening for half a second and more after the container is gone.
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if busy = e.busyForRecreate(own); len(busy) == 0 || time.Now().After(deadline) {
				break
			}
		}
		if len(busy) == 0 {
			return true, nil // the recreate deletes it next
		}
		if err := e.restartKept(); err != nil {
			return false, err
		}
	}
	if len(busy) == 0 {
		return false, nil
	}
	_, port, _ := net.SplitHostPort(busy[0])
	return false, e.fail(&Error{Reason: busyPorts(busy) + " in use by another process, so the sandbox was kept rather than recreated",
		Cause: "START_FAILED", Scope: e.Scope,
		Fix: "lsof -nP -iTCP:" + port + " -sTCP:LISTEN names what holds it; stop that, or change network.ports in boxer.toml, then: boxer up --recreate"})
}

// busyForRecreate is busyHostPorts for a recreate, which also looks past the ports the sandbox
// holds itself. The container backends bind a forward with no address on 127.0.0.1 alone, so
// another process can hold the same port on [::], and the new sandbox's port check, which dials
// 127.0.0.1, then reached that holder: the sandbox was deleted and its replacement refused. A
// foreign holder of one of its own ports on [::1] is busy. smolvm binds [::1] as well, where the
// holder there is the sandbox.
func (e *Env) busyForRecreate(own map[string]string) []string {
	busy := busyHostPorts(e.Cfg.Network.Ports, own)
	if e.VM.Name() == "smolvm" || len(own) == 0 || !ipv6Loopback() {
		return busy
	}
	mine := map[string]bool{}
	for _, h := range own {
		mine[h] = true
	}
	for _, p := range e.Cfg.Network.Ports {
		for _, at := range vm.HostAddrs(p) {
			host, port, _ := net.SplitHostPort(at)
			v6 := net.JoinHostPort("::1", port)
			if host == "127.0.0.1" && mine[port] && !slices.Contains(busy, v6) && !vm.HostPortFree(v6) {
				busy = append(busy, v6)
			}
		}
	}
	return busy
}

// ipv6Loopback reports whether this host has [::1] to bind; one without would read every port
// there as taken.
func ipv6Loopback() bool {
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// mayHold reports whether the sandbox m may itself hold one of the busy host addresses for all
// its labels say. A sandbox made before fixed forwards were labelled (boxer 1.4, which has no
// recorded settings either) labels only its `auto:` ports; and a range of 64 ports or more, or a
// bare port, is published without a label. A busy forward its labels could have named but do not
// is one it never had.
func mayHold(m vm.Machine, specs, busy []string) bool {
	if _, ok := m.Labels[settingLabel+"ports"]; !ok {
		return true
	}
	for _, p := range specs {
		if fixedForwards(p) != nil {
			continue
		}
		for _, at := range vm.HostAddrs(p) {
			if slices.Contains(busy, at) {
				return true
			}
		}
	}
	return false
}

// busyPorts names busy host addresses as a person wrote them, with the verb that agrees: the port
// alone on loopback, which is where a forward with no address binds, and the address otherwise,
// and each one whole when one port is busy on two addresses.
func busyPorts(busy []string) string {
	ports := map[string]int{}
	for _, at := range busy {
		_, port, _ := net.SplitHostPort(at)
		ports[port]++
	}
	names := make([]string, len(busy))
	for i, at := range busy {
		_, port, _ := net.SplitHostPort(at)
		names[i] = at
		if ports[port] == 1 {
			names[i] = strings.TrimPrefix(at, "127.0.0.1:")
		}
	}
	if len(names) == 1 {
		return "host port " + names[0] + " in network.ports is"
	}
	return "host ports " + strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1] + " in network.ports are"
}

// restartKept starts again, with its services, a sandbox the recreate stopped and then kept.
func (e *Env) restartKept() error {
	if err := e.VM.Start(e.Scope.Key); err != nil {
		return e.startError(err)
	}
	e.resumeServices("the port check")
	return nil
}

// busyHostPorts lists the fixed TCP host addresses that spec forwards and another process serves,
// leaving out the host ports in own (guest to host, as PortsOf reads them).
func busyHostPorts(spec []string, own map[string]string) []string {
	mine := map[string]bool{}
	for _, h := range own {
		mine[h] = true
	}
	return vm.BusyHostPorts(spec, mine)
}

func (e *Env) create() (err error) {
	e.seen = nil // the machine is about to change; a memoised one would describe the old one
	// A new machine is in use now. Recreating deletes the old one, and with it the stamp the
	// command had just set, and a sandbox with no stamp is never found idle.
	defer func() {
		if err == nil {
			touchLastUsed(e.Scope.Key)
		}
	}()
	if e.Cfg.Build != "" && e.built == "" { // a recreate built it before deleting anything
		built, err := e.buildImage()
		if err != nil {
			return err
		}
		e.built = built
	}
	image, why := e.Image()
	if image == "" && e.Cfg.Smolfile == "" {
		return e.fail(&Error{Reason: "no guest image could be chosen (" + why + ")", Cause: "NO_IMAGE", Scope: e.Scope,
			Fix: "set image = \"debian:bookworm-slim\" in boxer.toml"})
	}
	mem, err := config.MemoryMiB(e.Cfg.Memory)
	if err != nil {
		return e.fail(&Error{Reason: err.Error(), Cause: "CONFIG_INVALID", Scope: e.Scope,
			Fix: "set memory = \"4G\" in boxer.toml"})
	}
	hosts := e.Cfg.Network.AllowedHosts()
	if e.Cfg.Network.Mode == "allowlist" && image != "" {
		hosts = append(hosts, registryHosts(image)...)
	}
	labels := map[string]string{
		vm.LabelPrefix + "scope":       e.Scope.Key,
		vm.LabelPrefix + "isolation":   e.Scope.Isolation,
		vm.LabelPrefix + "root":        e.Scope.Root,
		dirLabel:                       dirID(e.Scope.Root),
		vm.LabelPrefix + "integration": e.Cfg.Integration,
		mountAtLabel:                   e.MountAt(),
	}
	for k, v := range e.createdSettings() {
		labels[settingLabel+k] = v
	}
	// Who this sandbox belongs to. The identity is already in the scope key, but a hash cannot be
	// read back: without these labels a listing can say "sb-4f2a" and not "Claude Code, session
	// 4f2a", which is the difference between a list and something a person can act on.
	for k, v := range map[string]string{"harness": e.Harness, "session": e.ID.SessionID, "agent": e.ID.AgentID} {
		if v != "" {
			labels[vm.LabelPrefix+k] = v
		}
	}
	// Ports are per worktree, and boxer.toml is committed: every worktree of a repository would
	// otherwise ask for the same host port, and the second one to start would fail with a message
	// about a busy address rather than about worktrees. "auto:3000" asks for a free host port
	// instead, and the mapping is recorded on the machine so `status` can say which one it got.
	// A stopped sandbox keeps its port in a label with nothing listening on it, so the operating
	// system would happily hand that port out again, and whichever started second would fail.
	taken := map[string]bool{}
	if ms, err := vm.Owned(e.VM); err == nil {
		for _, m := range ms {
			for _, host := range PortsOf(m) {
				taken[host] = true
			}
		}
	}
	ports, chosen, err := allocatePorts(e.Cfg.Network.Ports, taken)
	if err != nil {
		return e.fail(&Error{Reason: err.Error(), Cause: "NO_FREE_PORT", Scope: e.Scope,
			Fix: "free a port, or give `network.ports` fixed host ports"})
	}
	for guest, host := range chosen {
		labels[vm.LabelPrefix+"port."+guest] = host
	}
	for guest, addr := range forwardAddrs(e.Cfg.Network.Ports) {
		if addr != "127.0.0.1" {
			labels[addrLabel+guest] = addr
		}
	}
	volumes := []string{e.Scope.Root + ":" + e.MountAt()}
	for _, m := range e.Cfg.Mounts {
		volumes = append(volumes, expandMount(m))
	}
	// Appended here rather than folded into cfg.Mounts, deliberately: EnvKey hashes cfg.Mounts,
	// and a package cache changes nothing about what a pack contains. Putting them in the key
	// would rebuild every environment the first time a developer's ~/.npm appeared.
	volumes = append(volumes, e.CacheMounts()...)
	// Named volumes are not in EnvKey either: they hold data, not the environment.
	named, err := e.volumeMounts()
	if err != nil {
		return e.fail(&Error{Reason: "creating the sandbox's volumes: " + err.Error(), Cause: "CREATE_FAILED", Scope: e.Scope, Fix: "boxer doctor"})
	}
	volumes = append(volumes, named...)
	repo, err := e.gitMounts()
	if err != nil {
		return e.fail(&Error{Reason: "preparing git for the sandbox: " + err.Error(), Cause: "CREATE_FAILED", Scope: e.Scope, Fix: "boxer doctor"})
	}
	volumes = append(volumes, repo...)
	if e.Inside() {
		if e.Harness != "" {
			labels[InsideOnlyLabel] = e.Harness
		}
		if InsideHooks.Mounts != nil {
			volumes = append(volumes, InsideHooks.Mounts(e.Harness)...)
		}
		if InsideHooks.AllowHosts != nil && e.Cfg.Network.Mode == "allowlist" {
			hosts = append(hosts, InsideHooks.AllowHosts(e.Harness)...)
		}
	}
	from := ""
	if e.FromPack != "" {
		// A named pack is an explicit instruction, so it wins over the ladder below and a missing
		// one is an error rather than a silent fall back to pulling the image.
		p, err := e.fromPackPath()
		if err != nil {
			return err
		}
		from = p
	} else if e.Cfg.Smolfile == "" && image != "" {
		// Most specific first: an environment (setup already run), then a harness install, then
		// the bare image. Each is a superset of the one after it.
		if from = e.envPack(image); from == "" {
			if from = e.harnessPack(image); from == "" {
				if from, err = e.packed(image); err != nil {
					var intr *vm.Interrupted
					if errors.As(err, &intr) {
						return err
					}
					fmt.Fprintf(e.Stderr, "boxer: image cache failed, pulling directly: %v\n", err)
				}
			}
		}
	}
	if tag, record := e.envImage(image); tag != "" && from == "" && e.Cfg.Smolfile == "" {
		labels[vm.ImageLabel] = image
		image = tag
		now := time.Now()
		_ = os.Chtimes(record, now, now)
	}
	var unlockPack func()
	releasePack := func() { // once: a second unlock would act on a descriptor since reused
		if unlockPack != nil {
			unlockPack()
			unlockPack = nil
		}
	}
	defer releasePack()
	if from != "" {
		// Held until the machine carries the label: between choosing a pack and labelling the
		// machine, nothing else tells gc this pack is about to be used. Released right after,
		// because this process may rebuild the same pack later in Ensure.
		if unlock, err := lockFileHow(packLock(from), syscall.LOCK_SH); err == nil {
			unlockPack = unlock
		}
		// gc may have removed it between choosing it and taking the lock.
		if !packReady(from) && e.FromPack == "" {
			releasePack()
			from = ""
		}
	}
	if from != "" {
		labels[vm.LabelPrefix+"pack"] = from // the exact reference gc needs before pruning a pack
		now := time.Now()
		_ = os.Chtimes(from, now, now) // a pack's mtime is its last use
	}
	// Hostnames and address ranges are separate rules to smolvm. Validate has already refused
	// anything that is neither, so an error here is a list boxer built itself.
	egress, err := config.SplitAllow(hosts)
	if err != nil {
		return e.fail(&Error{Reason: err.Error(), Cause: "CONFIG_INVALID", Scope: e.Scope, Fix: "fix network.allow_hosts in boxer.toml"})
	}
	allowed := e.resolvable(egress.Hosts)
	var unresolved []string
	for _, h := range egress.Hosts {
		if !slices.Contains(allowed, h) {
			unresolved = append(unresolved, h)
		}
	}
	if len(unresolved) > 0 {
		labels[unresolvedLabel] = strings.Join(unresolved, ",")
	}
	spec := vm.CreateSpec{
		Name:       e.Scope.Key,
		Image:      image,
		From:       from,
		Smolfile:   e.Cfg.Smolfile,
		Volumes:    volumes,
		Labels:     labels,
		CPUs:       e.Cfg.CPUs,
		MemoryMiB:  mem,
		Network:    e.Cfg.Network.Mode,
		AllowHosts: allowed,
		AllowCIDRs: egress.CIDRs,
		DNS:        e.Cfg.Network.DNS,
		EnforceSNI: e.Cfg.Network.EnforceSNI,
		Ports:      ports,
		KeepID:     e.keepID,
	}
	// A pack someone saved by name is theirs: a create that cannot use it says so and stops, rather
	// than deleting what `boxer pack save` was asked to keep.
	if err = e.VM.Create(spec); err != nil && from != "" && e.FromPack == "" && badPack(err) {
		// A pack can be truncated: an interrupted `pack create` leaves a file smaller than its
		// own footer, and every later create from it fails with the same unhelpful I/O error
		// until someone deletes it by hand. Delete it and pull the image instead.
		//
		// Only for an error that is actually about the file. This used to fire on *any* create
		// failure, which made it destructive under the load boxer is designed for: several
		// worktrees provisioning together lose a race on smolvm's store lock, and boxer deleted
		// the environment pack all of them were about to boot from and pulled the image instead.
		// Four parallel provisions cost 27s each rather than 2s, and the pack had to be rebuilt
		// afterwards. vm.Create now waits out the lock, and a lock error never condemns a pack.
		fmt.Fprintf(e.Stderr, "boxer: cached image unusable, pulling directly: %v\n", err)
		releasePack()
		_, _ = removePack(from, true)
		spec.From = ""
		delete(labels, vm.LabelPrefix+"pack")
		spec.Labels = labels
		err = e.VM.Create(spec)
	}
	releasePack()
	if err != nil {
		var intr *vm.Interrupted
		if errors.As(err, &intr) {
			return err // the backend removed what it had made; there is nothing to diagnose
		}
		if vm.IsAlreadyExists(err) {
			// Another boxer that does not share this one's locks is creating this scope: an older
			// boxer, which took only the state directory's lock, or one run with another HOME or
			// XDG_CACHE_HOME. Wait for it rather than fail the command.
			e.adopted = true
			return e.awaitCreated()
		}
		// A refusal is not a failure to be retried or diagnosed — it is this backend saying it
		// cannot do what the configuration asks, and the fix is in the configuration. Keeping it
		// as CREATE_FAILED would send an agent to `boxer doctor` for something doctor cannot fix.
		if errors.Is(err, vm.ErrUnsupported) {
			return e.fail(&Error{Reason: err.Error(), Cause: "UNSUPPORTED", Scope: e.Scope,
				Fix: "change the setting it names, or set a backend that supports it"})
		}
		// The container backends refuse a busy host port before creating (vm.HostPortFree); the fix
		// is the one a start that hit the same port gets, naming the port and what holds it.
		if strings.Contains(err.Error(), "address already in use") {
			return e.startError(err)
		}
		return e.fail(&Error{Reason: "sandbox could not be created: " + err.Error(), Cause: "CREATE_FAILED", Scope: e.Scope,
			Fix: "boxer doctor"})
	}
	return nil
}

// badPack reports a create that failed because the pack file itself is unusable: smolvm says
// "read checkpoint footer: I/O error: sidecar file too small to contain footer" for a truncated
// one and "invalid magic: expected SMOLPACK" for one that is not a pack. Only those. Any other
// failure (a missing mount source, a bad volume, a resource limit) is not the pack's, and
// deleting the shared pack for it made every worktree pay for image_setup again.
func badPack(err error) bool {
	s := err.Error()
	return strings.Contains(s, "checkpoint footer") || strings.Contains(s, "expected SMOLPACK")
}

// resolvable drops allowlist hosts that do not resolve, and says which. smolvm resolves every
// --allow-host when the machine is created and refuses the whole create if one fails — so a single
// hostname that has been retired turned every sandbox that listed it into CREATE_FAILED. That
// happened: statsig.anthropic.com stopped resolving, it was on the inside placement's list, and
// every inside sandbox on the host failed to start with an error about a host nobody had asked
// for. A host that does not resolve cannot be reached through the allowlist anyway; dropping it
// loses nothing but the failure. Address ranges never reach it: they are CIDR rules, split off before.
// lookupHost is the resolver resolvable asks; tests replace it, because some networks answer
// every name and a test that depends on the local resolver skips there and proves nothing.
var lookupHost = net.DefaultResolver.LookupHost

func (e *Env) resolvable(hosts []string) []string {
	// unkernel looks a name up when the guest asks for it, so none is lost to a lookup now.
	if e.Cfg.Network.Mode != "allowlist" || len(hosts) == 0 || e.VM != nil && e.VM.Name() == "unkernel" {
		return hosts
	}
	ok := make([]bool, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		name := h
		if net.ParseIP(name) != nil {
			ok[i] = true
			continue
		}
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			// A name that does not exist is an answer. A resolver that timed out is not, and one
			// slow lookup used to leave the host out for the sandbox's whole life.
			for range 3 {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				addrs, err := lookupHost(ctx, name)
				cancel()
				ok[i] = err == nil && len(addrs) > 0
				var dns *net.DNSError
				if ok[i] || errors.As(err, &dns) && dns.IsNotFound {
					return
				}
			}
		}(i, name)
	}
	wg.Wait()
	var out, dropped []string
	for i, h := range hosts {
		if ok[i] {
			out = append(out, h)
		} else {
			dropped = append(dropped, h)
		}
	}
	if len(dropped) > 0 {
		fmt.Fprintf(e.Stderr, "boxer: warning: allowlist host(s) do not resolve and were left out: %s\n", strings.Join(dropped, ", "))
	}
	return out
}

// InsideOnlyLabel names the one harness whose login and model hosts an inside sandbox was given.
const InsideOnlyLabel = vm.LabelPrefix + "inside_only"

// unresolvedLabel records the allowlist hosts a sandbox was made without, because they did not
// resolve then.
const unresolvedLabel = vm.LabelPrefix + "unresolved"

// ResolvesNow lists the allowlist hosts m was made without that resolve now, so that it is told
// apart from a host the network refuses for any other reason.
func (e *Env) ResolvesNow(m vm.Machine) []string {
	if m.Labels[unresolvedLabel] == "" {
		return nil
	}
	var back []string
	for _, h := range strings.Split(m.Labels[unresolvedLabel], ",") {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if addrs, err := lookupHost(ctx, h); err == nil && len(addrs) > 0 {
			back = append(back, h)
		}
		cancel()
	}
	return back
}

// ResolvesNowWarning says what to do about them.
func ResolvesNowWarning(hosts []string) string {
	return "allowlist host(s) that did not resolve when this sandbox was created do now, and it still cannot reach them: " +
		strings.Join(hosts, ", ") + "; fix: boxer up --recreate"
}

// awaitCreated polls for a machine another process is creating for this scope.
func (e *Env) awaitCreated() error {
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok, err := e.Exists(); err == nil && ok {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return &Error{Reason: "another boxer is still creating this sandbox", Cause: "CREATE_FAILED", Scope: e.Scope,
		Fix: "boxer doctor"}
}

// PackDir is where the host keeps its .smolmachine packs: one per image, one per image and
// harness in inside mode. BOXER_PACKS overrides it (the eval shares one across isolated state dirs).
func PackDir() string {
	if dir := os.Getenv("BOXER_PACKS"); dir != "" {
		return dir
	}
	return filepath.Join(filepath.Dir(LastUsedDir()), "packs")
}

// PackPath is the .smolmachine for a cache key (the image, or image and harness).
func PackPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(PackDir(), hex.EncodeToString(sum[:8])+".smolmachine")
}

// EnvKey names the guest an environment produces: the image plus everything that changes what is
// installed in it. Two worktrees of the same repository share a key, which is the point — the
// second starts from the first one's pack with `setup` already run.
//
// It is a hash of the inputs, not of the result, exactly like a Docker layer: change a setup line
// and the key changes, so the old pack is no longer used and `gc` reclaims it. Only `setup` shapes
// it today; the keys that 1.1 adds (start, env, mounts) join it as they land.
func EnvKey(image string, cfg config.Config) string {
	key := image + "\x00env"
	// Only what the pack actually contains: the image and the commands that change it. `setup`
	// prepares the worktree, which no pack carries, so it does not belong in the key.
	for _, c := range cfg.ImageSetup {
		key += "\x00image_setup:" + c
	}
	for _, k := range sortedKeys(cfg.Env) {
		key += "\x00env:" + k + "=" + cfg.Env[k]
	}
	for _, m := range sortedCopy(cfg.Mounts) {
		key += "\x00mount:" + m
	}
	// `start` and `ready` do not change what is installed, but they do change what a VM made from
	// the pack is expected to be running, and a pack that disagrees with them is confusing rather
	// than useful.
	for _, c := range cfg.Start {
		key += "\x00start:" + c
	}
	if cfg.Ready != "" {
		key += "\x00ready:" + cfg.Ready
	}
	return key
}

// sortedKeys and sortedCopy keep the key stable: a map has no order, and a mount list reordered by
// hand is the same environment.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// envPack returns the pack of image with this repository's setup already run, when one exists.
func (e *Env) envPack(image string) string {
	if len(e.Cfg.ImageSetup) == 0 {
		return ""
	}
	side := PackPath(EnvKey(image, e.Cfg))
	if !packReady(side) {
		return ""
	}
	return side
}

// DropEnvPack deletes this environment's cached pack, so the next provision runs setup again. It
// returns the path it removed, or "" when there was nothing cached.
func (e *Env) DropEnvPack() (string, error) {
	// A rebuild means "prepare this from scratch", which includes the worktree half, whether or not
	// there is a pack to drop. This was once removed only alongside a pack, so on docker, podman
	// and Apple container, or with no image_setup, `--rebuild` never ran `setup` again.
	_ = os.Remove(setupMarkerPath(e.Scope.Root, e.worktreeKey(), e.Cfg))
	e.dropSetup()
	image, _ := e.Image()
	if image == "" || len(e.Cfg.ImageSetup) == 0 {
		return "", nil
	}
	if tag, record := e.envImage(image); tag != "" {
		return tag, os.Remove(record) // the tag moves to what is made next
	}
	// On smolvm a built image boots from an archive, and the pack is keyed by the archive's path,
	// which is known only after the build. Every archive of this Dockerfile is a candidate.
	images := []string{image}
	if e.Cfg.Build != "" && e.built == "" {
		archives, _ := filepath.Glob(filepath.Join(stateRoot(), "images", e.buildTag()+"-*.tar"))
		images = append(images, archives...)
	}
	dropped := ""
	for _, img := range images {
		side := PackPath(EnvKey(img, e.Cfg))
		if !packReady(side) {
			continue
		}
		if _, err := removePack(side, true); err != nil {
			return "", err
		}
		dropped = side
	}
	return dropped, nil
}

func packLock(pack string) string { return strings.TrimSuffix(pack, ".smolmachine") + ".lock" }

// RemovePack deletes a pack nobody is writing or creating from, and its lock. A pack in use is
// skipped and reported as not removed.
func RemovePack(pack string) (bool, error) { return removePack(pack, false) }

func removePack(pack string, wait bool) (bool, error) {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	unlock, err := lockFileHow(packLock(pack), how)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	digest := vm.PackDigest(pack)
	err = os.Remove(pack)
	unlock()
	removeUnheldLock(packLock(pack))
	if err == nil {
		dropSeed(digest)
	}
	return err == nil, err
}

// seedsToDrop names the seeds whose pack boxer deleted, by digest. The pack is gone, so for a seed that
// is in use this is the only record that it was boxer's.
func seedsToDrop() string { return filepath.Join(stateRoot(), "seeds") }

func dropSeed(digest string) {
	if digest == "" || vm.RemoveSeed(digest) {
		return
	}
	if os.MkdirAll(seedsToDrop(), 0o755) == nil {
		_ = os.WriteFile(filepath.Join(seedsToDrop(), digest), nil, 0o644)
	}
}

// PackEnv snapshots the scope's VM, setup already run, into the pack envPack looks for. Without
// it every new worktree repeats `bun install` from scratch while a pack of the bare image sits
// beside it, which is the most expensive thing about boxer before 1.1.
//
// smolvm packs only a stopped VM, so the VM is stopped and restarted around it: a few seconds,
// once per host per environment. Failure is reported and never blocks the run.
func (e *Env) PackEnv() {
	image, _ := e.Image()
	if image == "" || e.Cfg.Smolfile != "" || len(e.Cfg.ImageSetup) == 0 || e.Inside() {
		return
	}
	// Caching a prepared filesystem is optional. A backend without it re-runs `image_setup` for
	// every worktree, which is slower and still correct — so this returns quietly rather than
	// refusing, the same as every other reason this function declines.
	packer, ok := e.VM.(vm.Packer)
	if !ok {
		e.commitEnv(image)
		return
	}
	side := PackPath(EnvKey(image, e.Cfg))
	stub := strings.TrimSuffix(side, ".smolmachine")
	if packReady(side) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(side), 0o755); err != nil {
		return
	}
	unlock, err := lockFile(stub + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	if packReady(side) { // packed while we waited
		return
	}
	if free, crowded := packingWouldCrowdTheDisk(e.minFree()); crowded {
		fmt.Fprintf(e.Stderr, "boxer: not caching this environment: %s free, below min_free_gb (%.1f GB). The next worktree runs setup again; `boxer gc` reclaims space.\n",
			humanBytes(free), e.Cfg.MinFreeGB)
		e.event(obs.Pack, obs.Skipped, 0, map[string]any{"kind": "env", "image": image, "free_bytes": free})
		return
	}
	fmt.Fprintln(e.Stderr, "boxer: caching this environment so the next worktree skips setup (once per host)")
	start := time.Now()
	err = e.stopVM()
	if err == nil {
		_, err = packer.PackFromVM(e.Scope.Key, stub)
	}
	if serr := e.VM.Start(e.Scope.Key); serr != nil && err == nil {
		err = serr
	}
	outcome := obs.OK
	if err != nil {
		outcome = obs.Failed
		fmt.Fprintf(e.Stderr, "boxer: environment cache failed: %v\n", err)
	}
	e.event(obs.Pack, outcome, time.Since(start), map[string]any{"kind": "env", "image": image, "path": side})
}

func harnessKey(image, harness string, imageSetup []string) string {
	// The install line names no version, so a pack keeps the harness as it was the day it was cut.
	// shortcut: a new pack each month, ask the registry for the version if a month is too stale
	key := image + "\x00" + harness + "\x00" + now().Format("2006-01")
	if InsideHooks.InstallLine != nil {
		key += "\x00" + InsideHooks.InstallLine(harness)
	}
	// The snapshot is taken after image_setup ran, so it carries what image_setup installed: keyed
	// without it, another repository with the same image and harness booted this one's packages
	// and skipped its own image_setup, because the guest's marker said it was done.
	for _, c := range imageSetup {
		key += "\x00image_setup:" + c
	}
	return key
}

// harnessSetup is what the harness pack carries besides image_setup: `setup` ran before the
// snapshot, with the repository's secrets, and what it wrote outside the worktree (a token in
// ~/.npmrc, a global install) is in the pack. Keyed with it, another repository does not boot that.
func harnessSetup(cfg config.Config) []string {
	return append(append([]string{}, cfg.ImageSetup...), cfg.Setup...)
}

// harnessPack returns the pack of image with this harness installed when one exists, so a new
// inside-mode VM skips the install (R-GUEST-4).
// PortsOf reads back the guest-to-host port mapping a machine was created with. A fork child has
// none: smolvm copies the parent's labels onto it, ports included, but the child publishes no
// port, and status and `url --all` reported the parent's as the child's.
func PortsOf(m vm.Machine) map[string]string {
	var out map[string]string
	if ParentOf(m.Name) != "" {
		return nil
	}
	for k, v := range m.Labels {
		if guest, found := strings.CutPrefix(k, vm.LabelPrefix+"port."); found {
			if out == nil {
				out = map[string]string{}
			}
			out[guest] = v
		}
	}
	return out
}

// allocatePorts turns the configured list into what smolvm takes, resolving any "auto:<guest>"
// entry to a free host port. It returns the resolved list and the guest-to-host mapping, so the
// machine can carry it as labels and a person can find out where their dev server actually is.
func allocatePorts(spec []string, taken map[string]bool) (resolved []string, chosen map[string]string, err error) {
	chosen = map[string]string{}
	// A fixed forward is recorded as well: only "auto:" ones were, so status, url and MCP said a
	// sandbox published nothing while 18089 was open, and an "auto:" elsewhere could be handed a
	// port a stopped sandbox holds with a fixed forward.
	for _, p := range spec {
		for guest, host := range fixedForwards(p) {
			chosen[guest] = host
			taken[host] = true
		}
	}
	for _, p := range spec {
		host, guest, found := strings.Cut(p, ":")
		if !found || host != "auto" {
			resolved = append(resolved, p)
			continue
		}
		var free string
		for range 20 {
			if free, err = freePort(); err != nil || !taken[free] {
				break
			}
		}
		if err == nil && taken[free] {
			err = errors.New("every port offered belongs to another sandbox")
		}
		if err != nil {
			return nil, nil, fmt.Errorf("no free host port for guest port %s: %w", guest, err)
		}
		taken[free] = true
		chosen[guest] = free
		resolved = append(resolved, free+":"+guest)
	}
	return resolved, chosen, nil
}

// fixedForwards reads a TCP "[ADDR:]HOST:GUEST" entry, ranges one to one, as guest port to host
// port. A bare guest port, whose host port the backend picks, and "auto:" give none.
//
// ponytail: a range is recorded only up to 64 ports, one label each; a wider one is published but
// not listed. Record the range itself if someone forwards hundreds.
func fixedForwards(p string) map[string]string {
	spec, proto, _ := strings.Cut(p, "/")
	if proto != "" && proto != "tcp" {
		return nil
	}
	if strings.HasPrefix(spec, "[") {
		_, spec, _ = strings.Cut(spec, "]:")
	} else if strings.Count(spec, ":") == 2 {
		_, spec, _ = strings.Cut(spec, ":")
	}
	host, guest, ok := strings.Cut(spec, ":")
	if !ok || host == "auto" {
		return nil
	}
	span := func(r string) (int, int) {
		a, b, isRange := strings.Cut(r, "-")
		lo, _ := strconv.Atoi(a)
		hi := lo
		if isRange {
			hi, _ = strconv.Atoi(b)
		}
		return lo, hi
	}
	hlo, hhi := span(host)
	glo, ghi := span(guest)
	if hlo < 1 || glo < 1 || hhi-hlo != ghi-glo || hhi-hlo >= 64 {
		return nil
	}
	out := map[string]string{}
	for i := 0; i <= hhi-hlo; i++ {
		out[strconv.Itoa(glo+i)] = strconv.Itoa(hlo + i)
	}
	return out
}

// freePort asks the operating system for one, which is the only answer that is true at the moment
// it is given. A scan of a range would be a guess, and two boxers starting together would make the
// same guess.
var freePort = func() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close() //nolint:errcheck // the listener exists only to learn a free port number
	_, port, err := net.SplitHostPort(l.Addr().String())
	return port, err
}

// packReady reports whether a pack file is present and whole. A zero-length or truncated pack is
// what an interrupted `pack create` leaves behind, and smolvm reports it as a checkpoint footer
// error at create time rather than as a missing file. A pack that is present but truncated past
// that gets caught at create time instead, where the create retries without it.
func packReady(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Size() > 0
}

func (e *Env) harnessPack(image string) string {
	if !e.Inside() || e.Harness == "" {
		return ""
	}
	side := PackPath(harnessKey(image, e.Harness, harnessSetup(e.Cfg)))
	if !packReady(side) {
		return ""
	}
	return side
}

// PackHarness snapshots the scope's VM, harness installed, into the pack harnessPack looks for.
// smolvm packs only a stopped VM, so the VM is stopped and restarted around the pack (a few
// seconds, once per image and harness per host). Failure is reported and never blocks the run.
func (e *Env) PackHarness() {
	image, _ := e.Image()
	if !e.Inside() || e.Harness == "" || image == "" || e.Cfg.Smolfile != "" {
		return
	}
	packer, ok := e.VM.(vm.Packer)
	if !ok {
		return
	}
	side := PackPath(harnessKey(image, e.Harness, harnessSetup(e.Cfg)))
	stub := strings.TrimSuffix(side, ".smolmachine")
	if packReady(side) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(side), 0o755); err != nil {
		return
	}
	// The pack stops the VM: another boxer arriving meanwhile must wait rather than start it under
	// the snapshot. Taken before the pack's lock, the order Ensure takes them in.
	unlockScope, err := lockScope(e.Scope.Key)
	if err != nil {
		return
	}
	defer unlockScope()
	unlock, err := lockFile(stub + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	if packReady(side) { // packed while we waited
		return
	}
	if free, crowded := packingWouldCrowdTheDisk(e.minFree()); crowded {
		fmt.Fprintf(e.Stderr, "boxer: not caching the %s install: %s free, below min_free_gb (%.1f GB). The next worktree pays the install again; `boxer gc` reclaims space.\n",
			e.Harness, humanBytes(free), e.Cfg.MinFreeGB)
		e.event(obs.Pack, obs.Skipped, 0, map[string]any{"kind": "harness", "image": image, "free_bytes": free})
		return
	}
	fmt.Fprintf(e.Stderr, "boxer: caching %s with %s installed (once per host)\n", image, e.Harness)
	start := time.Now()
	err = e.stopVM()
	if err == nil {
		_, err = packer.PackFromVM(e.Scope.Key, stub)
	}
	if serr := e.VM.Start(e.Scope.Key); serr != nil && err == nil {
		err = serr
	}
	outcome := obs.OK
	if err != nil {
		outcome = obs.Failed
		fmt.Fprintf(e.Stderr, "boxer: harness cache failed: %v\n", err)
	}
	e.event(obs.Pack, outcome, time.Since(start), map[string]any{"kind": "harness", "image": image, "path": side})
	e.resumeServices("caching")
}

// StalePacks lists packs no machine references (by its boxer.pack label), by two rules that catch
// different things. Age: unused for longer than idle, which is `idle_timeout`; idle <= 0 disables
// it, matching `idle_timeout = "never"`. Count: beyond keepLast, oldest first, which is what
// catches an environment that changes often — a pack per version, every one of them young.
func StalePacks(ms []vm.Machine, idle time.Duration, keepLast int) []string {
	used := map[string]bool{}
	for _, m := range ms {
		used[m.Labels[vm.LabelPrefix+"pack"]] = true
	}
	packs, _ := filepath.Glob(filepath.Join(PackDir(), "*.smolmachine"))
	type pack struct {
		path string
		age  time.Time
	}
	var unused []pack
	for _, p := range packs {
		if st, err := os.Stat(p); err == nil && !used[p] {
			unused = append(unused, pack{p, st.ModTime()})
		}
	}
	sort.Slice(unused, func(i, j int) bool { return unused[i].age.After(unused[j].age) }) // newest first
	stale := map[string]bool{}
	for i, p := range unused {
		if idle > 0 && time.Since(p.age) > idle {
			stale[p.path] = true
		}
		if keepLast > 0 && i >= keepLast {
			stale[p.path] = true
		}
	}
	var out []string
	for _, p := range unused {
		if stale[p.path] {
			out = append(out, p.path)
		}
	}
	return out
}

// packed returns the cached .smolmachine for image, packing it on first use under a per-image
// lock. smolvm pulls a registry image again for every machine, and that pull is the slow, flaky
// step (rate limits, stalled blobs); packing moves it to once per image per host. `boxer gc`
// prunes packs. The error is the pack's: create falls back to a direct pull on any but
// *vm.Interrupted, so a pack problem never blocks a sandbox, and a recreate refuses on it.
func (e *Env) packed(image string) (string, error) {
	// First, before the lock, the disk check and the "caching…" line. A backend with no pack
	// store does none of this, and announcing a cache it will not write is its own small lie.
	packer, ok := e.VM.(vm.Packer)
	if !ok {
		return "", nil
	}
	// A local archive or rootfs is not pulled, so a pack of it saves nothing, and smolvm refuses
	// to pack one: every create printed that refusal and paid for the attempt.
	if IsLocalImage(image) {
		return "", nil
	}
	side := PackPath(image)
	stub := strings.TrimSuffix(side, ".smolmachine")
	if packReady(side) {
		return side, nil
	}
	if err := os.MkdirAll(filepath.Dir(side), 0o755); err != nil {
		return "", nil
	}
	unlock, err := lockFile(stub + ".lock")
	if err != nil {
		return "", nil
	}
	// Through a closure: unlock is replaced once it is released early below.
	defer func() { unlock() }()
	if packReady(side) { // packed while we waited
		return side, nil
	}
	if free, crowded := packingWouldCrowdTheDisk(e.minFree()); crowded {
		fmt.Fprintf(e.Stderr, "boxer: not caching %s: %s free, below min_free_gb (%.1f GB). The image is pulled instead; `boxer gc` reclaims space.\n",
			image, humanBytes(free), e.Cfg.MinFreeGB)
		e.event(obs.Pack, obs.Skipped, 0, map[string]any{"kind": "image", "image": image, "free_bytes": free})
		return "", nil
	}
	fmt.Fprintf(e.Stderr, "boxer: caching %s (once per host)\n", image)
	start := time.Now()
	if _, err := packer.Pack(image, stub); err != nil {
		e.event(obs.Pack, obs.Failed, time.Since(start), map[string]any{"kind": "image", "image": image})
		// The lock of a pack that was never written, interrupted or failed (an image that cannot
		// be pulled), is not left for gc.
		unlock()
		unlock = func() {}
		removeUnheldLock(stub + ".lock")
		return "", err
	}
	e.event(obs.Pack, obs.OK, time.Since(start), map[string]any{"kind": "image", "image": image, "path": side})
	return side, nil
}

// GuestEnv is the repository's own `env` table, as KEY=VALUE. It is configuration, not secrets:
// it travels into the environment pack, while EnvPassthrough and Secrets are read from the host at
// run time and never snapshotted.
func (e *Env) GuestEnv() []string {
	out := make([]string, 0, len(e.Cfg.Env)+2)
	for _, k := range sortedKeys(e.Cfg.Env) {
		out = append(out, k+"="+e.Cfg.Env[k])
	}
	if PollsForHostEdits(e.Cfg.Backend, runtime.GOOS) {
		for _, kv := range [][2]string{{"CHOKIDAR_USEPOLLING", "1"}, {"WATCHPACK_POLLING", "true"}} {
			if _, set := e.Cfg.Env[kv[0]]; !set {
				out = append(out, kv[0]+"="+kv[1])
			}
		}
	}
	return append(out, e.gitEnv()...)
}

// PollsForHostEdits reports a backend whose shared worktree does not deliver host edits the way
// dev-server watchers read them, so boxer turns on their polling mode by default. Measured with a
// Next.js 16 dev server, five host edits each: on smolvm, webpack and Turbopack both saw none;
// on Apple container and podman's Mac VM nothing inotify-based saw any; OrbStack's docker saw all
// of them. With WATCHPACK_POLLING webpack saw all five everywhere. Turbopack has no polling that
// works on these backends, which doctor says for a Next.js project.
func PollsForHostEdits(backend, goos string) bool {
	switch backend {
	case "", "smolvm", "container", "unkernel":
		return true
	case "podman":
		return goos == "darwin"
	}
	return false
}

// DeniedHosts lists the distinct hosts the egress allowlist has refused in the sandbox's recorded
// history, newest first, or nothing when the allowlist is not in play. That is what `doctor` asks:
// what is wrong here. A failed command asks what it was refused, which is egressMark.
//
// It is a diagnostic: every failure to read it is swallowed, because a command that already
// failed must not also fail to explain itself.
func DeniedHosts(client vm.Backend, name string, cfg config.Config) []string {
	if cfg.Network.Mode != "allowlist" {
		return nil
	}
	reporter, ok := client.(vm.EgressReporter)
	if !ok {
		return nil // this backend does not record denials; the caller falls back to a plain failure
	}
	evs, err := reporter.Egress(name, egressLimit)
	if err != nil {
		return nil
	}
	return deniedHosts(evs)
}

// egressMark reads the sandbox's egress denials as a command starts, so that the denials it
// caused can be told from those of every command before it. It returns the function the command
// calls when it ends: with failed set, the distinct hosts refused since the mark, newest first;
// without, nothing, once the read has finished.
//
// The timestamps cannot do this. smolvm stamps an event when `machine egress-events` first reads
// it out, not when the connection was refused, so a refusal from two commands ago, never read
// since, carried this command's time and was blamed on it. What can be compared is the list
// itself: denials only accumulate, so the ones after what the mark saw are this command's.
//
// The read runs alongside the command rather than before it, so a warm run pays nothing for it
// (each read is a smolvm start-up, about 40ms).
// ponytail: a command that is refused within the read's first milliseconds can land in the mark
// and go unnamed; reading before the command starts would close that, for 40ms on every run.
func (e *Env) egressMark() func(failed bool) refusal {
	reporter, ok := e.VM.(vm.EgressReporter)
	if e.Cfg.Network.Mode != "allowlist" || !ok {
		return func(bool) refusal { return refusal{} }
	}
	before := make(chan []vm.EgressEvent, 1)
	go func() {
		evs, _ := reporter.Egress(e.Scope.Key, egressLimit)
		before <- evs
	}()
	return func(failed bool) refusal {
		seen := <-before
		if !failed {
			return refusal{}
		}
		after, err := reporter.Egress(e.Scope.Key, egressLimit)
		if err != nil {
			return refusal{}
		}
		evs, maybe := newEgress(seen, after)
		return refusal{hosts: deniedHosts(evs), maybe: maybe}
	}
}

// egressLimit is how many of the most recent denials boxer asks smolvm for.
const egressLimit = 50

// newEgress is what after holds beyond before. A list of the most recent denials can have lost
// its oldest entries as new ones arrived, so the overlap is found as the longest end of before
// that after starts with. Timestamps are left out of the comparison: they are smolvm's reading
// time, not part of what happened.
//
// maybe reports that what it returns is a guess: two full lists that match tell nothing. Fifty
// refusals of one host read the same before and after fifty more, and the command's refusals went
// unnamed; smolvm gives no count or sequence to tell them apart, so the newest is returned as
// possibly this command's. It was named as certainly this command's, when the command may have
// caused no refusal at all, and the caller now words it as a possibility.
func newEgress(before, after []vm.EgressEvent) (evs []vm.EgressEvent, maybe bool) {
	same := func(a, b vm.EgressEvent) bool { return a.Operation == b.Operation && a.Dest == b.Dest }
	for k := min(len(before), len(after)); k > 0; k-- {
		if slices.EqualFunc(before[len(before)-k:], after[:k], same) {
			if k == len(after) && len(before) >= egressLimit && len(after) >= egressLimit {
				return after[len(after)-1:], true
			}
			return after[k:], false
		}
	}
	return after, false
}

// refusal is what egressMark found a command refused: the hosts, newest first, and whether that is
// only possibly so (see newEgress).
type refusal struct {
	hosts []string
	maybe bool
}

// verb is the refusal's verb phrase, "refused" or "may have refused".
func (r refusal) verb() string {
	if r.maybe {
		return "may have refused"
	}
	return "refused"
}

// deniedHosts is the distinct hosts in evs, newest first.
func deniedHosts(evs []vm.EgressEvent) []string {
	var out []string
	for i := len(evs) - 1; i >= 0; i-- {
		if host := evs[i].Host(); host != "" && !slices.Contains(out, host) {
			out = append(out, host)
		}
	}
	return out
}

// HostSecrets returns the GUEST=HOSTVAR pairs for `secrets` and `env_passthrough`, naming only the
// variables the host actually sets. Both are read from the host at run time, and neither may go
// through `-e KEY=VALUE`: that puts the value in smolvm's argv, where `ps` shows it to every other
// process on the machine. `--secret-env` passes the name and lets smolvm read the value itself.
func (e *Env) HostSecrets() []string {
	names := append(append([]string{}, e.Cfg.Secrets...), e.Cfg.EnvPassthrough...)
	slices.Sort(names)
	// A secret the repository declared but the host does not set is the likeliest reason a test
	// that needs it fails, and dropping it silently made that hard to see. env_passthrough is
	// optional by nature (CI is unset on a laptop), so only `secrets` are named.
	if !e.secretsWarned && e.Stderr != nil {
		for _, k := range e.Cfg.Secrets {
			if _, ok := os.LookupEnv(k); !ok {
				fmt.Fprintf(e.Stderr, "boxer: warning: secret %s is not set on the host, so the sandbox will not have it\n", k)
			}
		}
		e.secretsWarned = true
	}
	out := []string{}
	for _, k := range slices.Compact(names) {
		if _, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+k)
		}
	}
	return out
}

// expandMount resolves a leading ~ in the host half of a "host:guest[:ro]" mount, because that is
// where a dependency cache usually lives and smolvm does no shell expansion.
func expandMount(m string) string {
	if !strings.HasPrefix(m, "~/") {
		return m
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return m
	}
	return filepath.Join(home, m[2:])
}

// startLog is where a started service's own output goes, so a readiness failure can show it.
const startLog = "/tmp/boxer-start.log"

// startServices runs the `start` list detached, once per running VM. This is how a database or a
// dev server runs: `setup` installs it, `start` launches it, `ready` waits for it. A marker in
// memory-backed /tmp is exactly right here, because it must not survive a restart: a restarted VM
// has no processes and has to start them again.
//
// smolvm has a native persistent workload (`machine create --init`) and it is the wrong tool for
// this: it launches at machine *start*, which is before `setup` has run, so the very common
// `start = ["npm run dev"]` against a worktree that `setup` populates dies immediately and is
// never relaunched. The eval's flow tier proved exactly that. `start` means "after setup", and
// only a post-setup launch can mean it.
const startMarker = "/tmp/boxer-started"

// bootToken is the start time of the guest's PID 1, which is new for every boot of a VM and every
// start of a container. The start marker holds it: only smolvm's /tmp is emptied by a stop, and
// on docker, podman and Apple container a marker that merely existed survived the stop and start,
// so services were never launched again after idle reclaim or a restart.
//
// The kernel's boot id is part of it because Apple container boots a fresh VM for every start,
// and PID 1 can start the same number of ticks after each boot.
const bootToken = `{ cat /proc/sys/kernel/random/boot_id; cut -d' ' -f22 /proc/1/stat; } 2>/dev/null | tr -d '\n'`

// startedThisBoot succeeds when the marker names this boot; otherwise it clears the previous
// boot's pid files, whose numbers now belong to other processes. A token that cannot be read
// never matches. An empty marker is the form before the token, and counts while a supervisor it
// started is still alive, so an upgrade does not launch every service a second time.
const startedThisBoot = `t=$(` + bootToken + `); [ -n "$t" ] && [ "$(cat ` + startMarker + ` 2>/dev/null)" = "$t" ] && exit 0
if [ -f ` + startMarker + ` ] && [ ! -s ` + startMarker + ` ]; then for f in ` + serviceDir + `/*.pid; do [ -f "$f" ] && kill -0 "$(cat "$f")" 2>/dev/null && exit 0; done; fi
rm -rf ` + serviceDir + `; exit 1`

func (e *Env) startServices() error {
	if len(e.Cfg.Start) == 0 {
		restamp(e.Scope.Key, "", startHash(e.Cfg))
		return nil
	}
	out, code, err := vm.Output(e.VM, e.Scope.Key, "", "sh", "-c", startedThisBoot)
	if sig := e.sigs.after(err != nil || vm.TransportFailure(out)); sig != 0 {
		return &vm.Interrupted{Signal: sig}
	}
	if err != nil || vm.TransportFailure(out) {
		return e.fail(&Error{Reason: "could not read the start marker: " + firstNonEmpty(errText(err), strings.TrimSpace(out)), Cause: "TRANSPORT_FAILED", Scope: e.Scope,
			Fix: "boxer up --recreate"})
	}
	if code == 0 {
		return nil
	}
	for i, cmd := range e.Cfg.Start {
		fmt.Fprintf(e.Stderr, "boxer: start: %s\n", firstLineOf(cmd))
		// Detached and disowned: the command that launches a server must not wait for it.
		line := "cd " + e.MountAt() + " && " + superviseLine(i, cmd, e.Cfg.Restart)
		var out strings.Builder
		// Services see the same environment as `setup` and every `boxer run`: a dev server that
		// reads DATABASE_URL or a secret from [env] or `secrets` needs it when it starts. Run
		// through guestExec, so a signal stops the step in the guest by its run marker, which the
		// service it launched carries too; the ones launched before it are stopped with it.
		code, sig, _, err := e.guestExec(vm.ExecOpts{Name: e.Scope.Key, Workdir: e.MountAt(), User: e.Cfg.User,
			Env: e.GuestEnv(), SecretEnv: e.HostSecrets(),
			Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out}, []string{"sh", "-c", line})
		if sig == 0 {
			sig = e.sigs.after(err != nil || code != 0)
		}
		if sig != 0 {
			_ = e.StopServices()
			return &vm.Interrupted{Signal: sig}
		}
		if err != nil || code != 0 {
			return e.fail(&Error{Reason: fmt.Sprintf("start step failed (exit %d): %s", code, cmd), Cause: "START_FAILED", Scope: e.Scope,
				Fix: "check the `start` list in boxer.toml, then: boxer up"})
		}
	}
	_, _, _ = vm.Output(e.VM, e.Scope.Key, "", "sh", "-c", bootToken+" > "+startMarker)
	restamp(e.Scope.Key, "", startHash(e.Cfg))
	return nil
}

// serviceDir holds one pid file per `start` line: the supervisor's pid, which is also its process
// group when setsid exists, so `boxer restart` can stop a service and everything it spawned.
const serviceDir = "/tmp/boxer-svc"

// superviseLine launches one `start` command detached, under a supervisor that restarts it when
// it crashes (restart = "on-failure", the default) or that only records it ("never").
//
// A service that exits 0 is taken to have finished and is not restarted. One that fails is
// restarted after 1s, then 2s, doubling to 30s; a run that lasted 10s or more resets the delay,
// and five quick failures in a row stop the loop, so a service that cannot start does not spin
// forever. Every restart is a line in the start log.
func superviseLine(i int, cmd, restart string) string {
	script := superviseScript(fmt.Sprintf("%s/%d.pid", serviceDir, i), cmd, restart)
	// setsid, where the image has it, makes the supervisor a process group of its own, so
	// StopServices can stop the service and everything it spawned with one signal. The whole list
	// is backgrounded, as a single `&`, so the exec that launches it returns at once. HUP is
	// ignored with trap rather than nohup, which some minimal images lack: the launch is
	// backgrounded, so a missing nohup failed where nothing could see it.
	launch := `trap "" HUP; command -v setsid >/dev/null 2>&1 && exec setsid sh -c "$0"; exec sh -c "$0"`
	return "mkdir -p " + serviceDir + " && sh -c " + sh.Quote(launch) + " " + sh.Quote(script) + " >>" + startLog + " 2>&1 &"
}

// superviseScript is the supervisor itself, a POSIX sh loop, so it needs nothing in the image.
func superviseScript(pid, cmd, restart string) string {
	run := shellWords(guestShell(cmd))
	label := sh.Quote(cmd)
	var script string
	if restart == "never" {
		script = "echo $$ > " + pid + "; exec " + run
	} else {
		script = "echo $$ > " + pid + "\n" +
			"fast=0; delay=1\n" +
			"while :; do\n" +
			"  began=$(date +%s)\n" +
			"  " + run + "\n" +
			"  code=$?\n" +
			"  [ \"$code\" = 0 ] && exit 0\n" +
			"  if [ $(( $(date +%s) - began )) -ge 10 ]; then fast=0; delay=1; else fast=$((fast + 1)); fi\n" +
			"  if [ \"$fast\" -ge 5 ]; then echo \"boxer: start: gave up after 5 quick crashes (exit $code): \"" + label + "; exit \"$code\"; fi\n" +
			"  echo \"boxer: start: exited $code; restarting in ${delay}s: \"" + label + "\n" +
			"  sleep \"$delay\"; delay=$((delay * 2)); [ \"$delay\" -gt 30 ] && delay=30\n" +
			"done"
	}
	return script
}

// StopServices stops every `start` service and its children, and clears the marker that says
// they are running, so the next startServices launches them again.
func (e *Env) StopServices() error {
	// Signal each supervisor's process group and wait, up to 5s, for all of it to go: the
	// supervisor dies at once, but a dev server or a database shutting down still holds its port,
	// and a relaunch into that fails with "address in use". Then KILL, and report what survives
	// even that. "stuck" is not an error in the script: the caller decides what to do about it.
	// `sleep 0.1 || sleep 1`, because a minimal busybox or toybox sleep takes whole seconds only.
	alive := `{ kill -0 -"$p" 2>/dev/null || kill -0 "$p" 2>/dev/null; }`
	stop := "for f in " + serviceDir + "/*.pid; do [ -f \"$f\" ] || continue; p=$(cat \"$f\"); " +
		"kill -TERM -\"$p\" 2>/dev/null || { pkill -TERM -P \"$p\" 2>/dev/null; kill -TERM \"$p\" 2>/dev/null; }; " +
		"end=$(( $(date +%s) + 5 )); while " + alive + " && [ $(date +%s) -lt $end ]; do sleep 0.1 2>/dev/null || sleep 1; done; " +
		"if " + alive + "; then kill -KILL -\"$p\" 2>/dev/null || kill -KILL \"$p\" 2>/dev/null; sleep 1; " + alive + " && echo stuck; fi; " +
		"rm -f \"$f\"; done; rm -f " + startMarker
	out, code, err := vm.Output(e.VM, e.Scope.Key, "", "sh", "-c", stop)
	if err != nil || code != 0 {
		return fmt.Errorf("stopping services: %s", firstNonEmpty(errText(err), strings.TrimSpace(out)))
	}
	if !strings.Contains(out, "stuck") {
		return nil
	}
	// A process boxer started could not be signalled from another exec. Docker on Ubuntu does
	// this: AppArmor stacks docker-default with unconfined for every `docker exec`, and
	// docker-default only accepts signals from plain docker-default, so even root is refused.
	// Stopping the sandbox ends every process in it and keeps its files, so it is the same
	// restart by other means.
	if err := e.stopVM(); err != nil {
		return fmt.Errorf("stopping services: a service would not stop, and neither would the sandbox: %w", err)
	}
	if err := e.VM.Start(e.Scope.Key); err != nil {
		return fmt.Errorf("stopping services: restarting the sandbox: %w", err)
	}
	e.seen = nil
	_, _, err = vm.Output(e.VM, e.Scope.Key, "", "sh", "-c", "rm -rf "+serviceDir+" "+startMarker)
	return err
}

// RestartServices stops the `start` services and launches them again, then waits for `ready`,
// without recreating the sandbox: whatever the services keep in the guest, such as a database, stays.
func (e *Env) RestartServices() error {
	m, ok, err := e.Exists()
	if err != nil {
		return e.backendError(err)
	}
	if !ok || !m.Running() {
		return e.fail(&Error{Reason: "this worktree's sandbox is not running", Cause: "NO_SANDBOX", Scope: e.Scope, Fix: "boxer up"})
	}
	if err := e.StopServices(); err != nil {
		// Not --recreate: restart keeps what is in the sandbox (an installed package, a database),
		// which recreating would wipe. A plain up reattaches to the running sandbox.
		return e.fail(&Error{Reason: err.Error(), Cause: "START_FAILED", Scope: e.Scope, Fix: "boxer restart; if it persists, boxer up"})
	}
	// A signal while the services start or ready is waited for is caught, as in Ensure: it was
	// ignored, misreported or ended boxer silently. The sandbox stays; services a start step
	// launched before the signal are stopped with it, and ones already up are left up.
	e.sigs = watchSignals(e.Stderr)
	defer func() { e.sigs.stop(); e.sigs = nil }()
	interrupted := func(err error, while string) error {
		var intr *vm.Interrupted
		if errors.As(err, &intr) {
			return e.interruptedProvision(intr.Signal, false, while)
		}
		return err
	}
	if err := e.startServices(); err != nil {
		return interrupted(err, "its services were starting")
	}
	err = e.waitReady()
	restamp(e.Scope.Key, map[bool]string{true: "ok", false: "unready"}[err == nil], "")
	return interrupted(err, "boxer waited for it to be ready")
}

// startTail is the service's own last words, which are the whole diagnosis when a sandbox does
// not come up.
func (e *Env) startTail() string {
	out, _, err := vm.Output(e.VM, e.Scope.Key, "", "sh", "-c", "tail -n 5 "+startLog)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// waitReady polls the `ready` command until it exits zero. A server accepts connections when it
// accepts them; a fixed sleep is either too short, which fails, or too long, which everyone pays.
func (e *Env) waitReady() error {
	if e.Cfg.Ready == "" {
		return nil
	}
	timeout, err := time.ParseDuration(e.Cfg.ReadyTimeout)
	if err != nil || timeout <= 0 {
		timeout = time.Minute
	}
	deadline := time.Now().Add(timeout)
	// Poll tight and then back off. A fixed 250ms interval spends, on average, half of it waiting
	// after the service is already up — real money against a bring-up measured in single-digit
	// seconds, and most of the total for something that starts quickly. The cap is the old
	// interval, so a service that takes a minute is polled no harder than before.
	wait := 25 * time.Millisecond
	for {
		var probe bytes.Buffer
		code, err := e.VM.Exec(vm.ExecOpts{Name: e.Scope.Key, Workdir: e.MountAt(), User: e.Cfg.User,
			Env: e.GuestEnv(), SecretEnv: e.HostSecrets(),
			Stdin: strings.NewReader(""), Stdout: &probe, Stderr: &probe}, guestShell(e.Cfg.Ready)...)
		// A signal ends the wait: it was ignored here, or ended boxer between two probes with
		// nothing said, and a background job, which starts with SIGINT ignored, waited out the
		// whole ready_timeout. The services stay as they are; the next `up` waits again.
		if sig := e.sigs.after(err != nil); sig != 0 {
			return &vm.Interrupted{Signal: sig}
		}
		if err == nil && code == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			// Show the service's own last words rather than telling the reader where to find
			// them: by the time this fails, whatever the server printed is the whole diagnosis.
			reason := fmt.Sprintf("the sandbox never became ready: %q did not succeed within %s", e.Cfg.Ready, timeout)
			if out := e.startTail(); out != "" {
				reason += "\n  service:   " + strings.ReplaceAll(out, "\n", "\n             ")
			}
			return e.fail(&Error{Reason: reason, Cause: "NOT_READY", Scope: e.Scope,
				Fix: "check the `start` list and the `ready` command in boxer.toml"})
		}
		if sig := e.sigs.pause(wait); sig != 0 {
			return &vm.Interrupted{Signal: sig}
		}
		if wait < 250*time.Millisecond {
			wait = wait * 3 / 2
		}
	}
}

// imageSetupMarker lives in the guest, so it travels in the pack: that is exactly what lets a new
// VM skip work that is already in the image.
const imageSetupMarker = "/var/lib/boxer/image-setup-done"

// setup prepares the worktree the host mounted — installing dependencies into it, usually. Its
// marker is on the host, keyed to the scope and to what the setup list says, because the work
// lands in the worktree rather than in the guest: a pack cannot carry it, and a VM recreated for
// the same worktree should not repeat it.
func (e *Env) setup() error {
	if len(e.Cfg.Setup) == 0 {
		return nil
	}
	marker := setupMarkerPath(e.Scope.Root, e.worktreeKey(), e.Cfg)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	e.Snapshot(e.Stderr)
	keep := e.keepSetup()
	for _, cmd := range e.Cfg.Setup {
		fmt.Fprintf(e.Stderr, "boxer: setup: %s\n", firstLineOf(cmd))
		denied := e.egressMark()
		code, sig, serr, err := e.guestExec(vm.ExecOpts{Name: e.Scope.Key, Workdir: e.MountAt(), Env: e.GuestEnv(),
			SecretEnv: e.HostSecrets(), User: e.Cfg.User,
			Stdin: strings.NewReader(""), Stdout: e.Stderr, Stderr: e.Stderr}, guestShell(cmd))
		hosts := denied(sig == 0 && (err != nil || code != 0))
		if sig != 0 {
			// Not a failure: nothing records it, so the next command runs setup again.
			return e.interrupted("setup", sig, serr)
		}
		if err != nil || code != 0 {
			// The VM stays: the guest is fine and the next attempt should not pay for a new one.
			// An image-setup failure is the opposite — a half-built guest is worth throwing away.
			return e.fail(e.setupError("setup", "`setup`", code, cmd, hosts))
		}
	}
	keep()
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, nil, 0o644)
}

// awaitMount waits until the worktree mount answers in a sandbox that has just started. On docker
// (measured on OrbStack) a container created moments after the same path was removed and added
// again — what an orchestrator does when it reuses a task name — can see a stale mount for up to a
// second: `chdir to cwd ("/workspace") … no such file or directory`, and the first `setup` step
// failed for a reason that had nothing to do with it. One exec when the mount is fine; a few
// retries when it is not.
// mountProbe proves the worktree mount is the live one: its .git is there, and a file written
// through it can be removed through it.
const mountProbe = "test -e .git && p=.boxer-mount-probe-$$ && : > \"$p\" && rm -f \"$p\""

func (e *Env) awaitMount(tries int) error {
	var last error
	passed := 0
	for i := 0; i < tries; i++ {
		// Not just "the directory exists": a stale mount can answer for the path and still be the
		// directory that was removed, and it can flap — readable on one exec, gone on the next, so
		// a probe that saw .git was followed by a setup step that could not create a file. So the
		// probe does what setup will do, a write, and must pass twice running. The file lives for
		// milliseconds, before any setup step or service has started.
		_, code, err := vm.Output(e.VM, e.Scope.Key, e.MountAt(), "sh", "-c", mountProbe)
		if err == nil && code == 0 {
			if passed++; passed >= 2 {
				return nil
			}
			continue
		}
		passed = 0
		last = err
		if last == nil {
			last = fmt.Errorf("exit %d", code)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return e.fail(&Error{Reason: fmt.Sprintf("the worktree mount at %s never became usable: %v", e.MountAt(), last),
		Cause: "START_FAILED", Scope: e.Scope, Fix: "boxer up --recreate"})
}

// matchUserUID makes sure the configured guest user can write the worktree, giving it the
// mount owner's uid when it cannot. Without it `user = "node"` on smolvm could read the worktree
// and write nothing to it: the mount is 501:755 and node is 1000, so setup's `npm install` failed
// on the first file. devcontainer calls this updateRemoteUserUID and defaults it on, for exactly
// this reason. It runs as root, once per VM — the marker lives in the guest and travels in a pack.
//
// A user the image does not have yet is left for later when image_setup may create it, which
// is what later reports; afterSetup is set once image_setup has run, and then it must exist.
func (e *Env) matchUserUID(afterSetup bool) (later bool, err error) {
	u := e.Cfg.User
	if u == "" || u == "root" || u == "0" || strings.ContainsAny(u, ":") {
		return false, nil
	}
	if _, err := strconv.Atoi(u); err == nil {
		return false, nil // a numeric user is already a uid; it is the caller's to choose
	}
	// Asked of the mount, not of the backend: whether the user can write it depends on how this
	// runtime maps ownership on this host, which a capability flag guessed wrong. smolvm shows the
	// worktree owned by the host uid; OrbStack maps it to whoever asks; rootless podman on Linux
	// maps the host user to the container's root, so it looks root-owned inside.
	marker := "/var/lib/boxer/uid-" + u
	probe := fmt.Sprintf(`test -f %[2]s && exit 0
id -u %[1]s >/dev/null 2>&1 || { echo nouser; exit 0; }
su -s /bin/sh %[1]s -c 'p=.boxer-user-probe-$$; : > "$p" && rm -f "$p"' 2>/dev/null && exit 0
stat -c '%%u %%g' . 2>/dev/null || echo unknown`, u, marker)
	out, code, err := vm.Output(e.VM, e.Scope.Key, e.MountAt(), "sh", "-c", probe)
	if err == nil && strings.TrimSpace(out) == "nouser" {
		if !afterSetup && len(e.Cfg.ImageSetup) > 0 {
			return true, nil
		}
		// Not the mapping message below: the mount's owner answered for a user that is not there,
		// which blamed rootless podman on docker.
		name := "user"
		if strings.Contains(e.Cfg.Sources["user"], "devcontainer") {
			name = "remoteUser"
		}
		where := "the image"
		if afterSetup {
			where = "the image, and image_setup did not create it"
		}
		return false, e.fail(&Error{Reason: fmt.Sprintf("%s %q does not exist in %s", name, u, where), Cause: "CONFIG_INVALID", Scope: e.Scope,
			Fix: "create the user in the Dockerfile or in image_setup (devcontainer's onCreateCommand), or remove `" + name + "`"})
	}
	if err != nil {
		return false, e.fail(&Error{Reason: "could not check whether " + u + " can write the worktree: " + err.Error(), Cause: "SETUP_FAILED", Scope: e.Scope,
			Fix: "boxer up --recreate"})
	}
	owner, group, _ := strings.Cut(strings.TrimSpace(out), " ")
	if code == 0 && owner == "" {
		return false, nil // the user can already write it, or this sandbox was set up before
	}
	if owner == "0" && e.VM.Name() == "podman" && e.keepID == "" {
		// Rootless podman maps the host user to the container's root. podman's own answer is
		// keep-id, which maps it to a chosen user instead — but the uid has to be known when the
		// container is created, and it lives in the image. So read it, and create the sandbox
		// again with the mapping. Once: a second failure is refused below.
		// ponytail: every new sandbox with a `user` pays this extra create (about a second on
		// podman); remember the uid per image and user if that ever matters.
		ids, _, ierr := vm.Output(e.VM, e.Scope.Key, "", "sh", "-c", "id -u "+sh.Quote(u)+" && id -g "+sh.Quote(u))
		f := strings.Fields(ids)
		if ierr == nil && len(f) == 2 {
			e.keepID = f[0] + ":" + f[1]
			fmt.Fprintf(e.Stderr, "boxer: recreating the sandbox so %s (uid %s) owns the worktree, as rootless podman needs\n", u, f[0])
			if err := e.deleteVM(); err != nil {
				return false, err
			}
			if err := e.create(); err != nil {
				return false, err
			}
			vm.RecordOwned(e.VM, e.Scope.Key)
			if err := e.VM.Start(e.Scope.Key); err != nil {
				return false, e.startError(err)
			}
			if err := e.awaitMount(25); err != nil {
				return false, err
			}
			// A user image_setup created went with the old container; the new one needs it again.
			if afterSetup {
				if _, err := e.imageSetup(); err != nil {
					return false, err
				}
			}
			return e.matchUserUID(afterSetup)
		}
	}
	if owner == "0" {
		return false, e.fail(&Error{
			Reason: fmt.Sprintf("guest user %q cannot write the worktree: this runtime maps you to the container's root, so the "+
				"worktree is root's inside it (rootless podman does this)", u),
			Cause: "UNSUPPORTED", Scope: e.Scope,
			Fix: "remove `user` (commands then run as the container's root, which is you on the host), or run podman rootful"})
	}
	uid, cerr := strconv.Atoi(owner)
	if cerr != nil {
		return false, e.fail(&Error{Reason: fmt.Sprintf("guest user %q cannot write the worktree, and its owner could not be read: %q", u, owner),
			Cause: "SETUP_FAILED", Scope: e.Scope, Fix: "check that `user` names a user the image has, or remove `user`"})
	}
	// The group too: on Linux smolvm's file server runs as the host user and cannot give a new
	// file a group it is not in, so a user whose primary group is the image's gets EPERM on
	// every create even with the right uid. Kept as it is when the owner's group is unknown.
	gid := "$oldg"
	if g, gerr := strconv.Atoi(group); gerr == nil {
		gid = strconv.Itoa(g)
	}
	// busybox has no usermod, so the passwd line is edited directly; the home directory follows.
	script := fmt.Sprintf(`set -e
old=$(id -u %[1]s); oldg=$(id -g %[1]s)
if [ "$old:$oldg" != "%[2]d:%[4]s" ]; then
  sed -i "s/^%[5]s:\([^:]*\):$old:$oldg:/%[1]s:\1:%[2]d:%[4]s:/" /etc/passwd
  home=$(awk -F: '$1=="%[1]s"{print $6}' /etc/passwd)
  [ -n "$home" ] && [ -d "$home" ] && chown -R %[2]d:%[4]s "$home"
fi
mkdir -p /var/lib/boxer && touch %[3]s`, u, uid, marker, gid, strings.ReplaceAll(u, ".", `\.`))
	out, code, err = vm.Output(e.VM, e.Scope.Key, "", "sh", "-c", script)
	if err != nil || code != 0 {
		return false, e.fail(&Error{Reason: fmt.Sprintf("could not give guest user %q the worktree owner's uid %d: %s", u, uid, firstNonEmpty(errText(err), strings.TrimSpace(out))),
			Cause: "SETUP_FAILED", Scope: e.Scope, Fix: "check that `user` names a user the image has, or set user = \"root\""})
	}
	return false, nil
}

// guestShell is the argv that runs a configured command line — setup, image_setup, start, ready —
// in the guest: a login shell, so profile scripts a toolchain relies on are read, with the image's
// own PATH put back in front.
//
// A plain `sh -lc` lost it. Alpine's /etc/profile assigns PATH outright, so every directory the
// image added with ENV PATH vanished: `go run .` in `start` on golang:alpine failed with "go: not
// found", while `boxer run -- go version` in the same sandbox worked, because `run` does not use a
// login shell. Node images keep node in /usr/local/bin, which the profile does set, so nothing
// built on them ever noticed.
func guestShell(cmd string) []string {
	return []string{"sh", "-c", `exec sh -lc 'PATH="$1:$PATH"; export PATH; eval "$2"' boxer "$PATH" "$0"`, cmd}
}

// shellWords quotes argv for a shell line.
func shellWords(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = sh.Quote(a)
	}
	return strings.Join(q, " ")
}

// quoteList renders hosts as a TOML array body: "a", "b".
func quoteList(hosts []string) string {
	q := make([]string, len(hosts))
	for i, h := range hosts {
		q[i] = strconv.Quote(h)
	}
	return strings.Join(q, ", ")
}

// AllowFix is the fix for hosts the egress allowlist refused. The approval and the recreate are part
// of it: a host the repository adds is held back until `boxer trust`, and the allowlist is fixed when
// the sandbox is created, so an edit to boxer.toml alone changes nothing.
func (e *Env) AllowFix(denied []string) string {
	if fix := e.HeldAllow(denied); fix != "" {
		return fix
	}
	return fmt.Sprintf("add %s to network.allow_hosts in boxer.toml, ask the person running boxer to approve it with `boxer trust`, "+
		"then: boxer up --recreate (the allowlist is set when the sandbox is created)", quoteList(denied))
}

// HeldAllow is HeldFix for refused hosts: the held-back network would let at least one of them through.
func (e *Env) HeldAllow(denied []string) string {
	return e.HeldFix("network", func(c config.Config) bool {
		allow, _ := config.SplitAllow(c.Network.AllowedHosts())
		return c.Network.Mode == "on" || slices.ContainsFunc(denied, func(host string) bool {
			ip, _ := netip.ParseAddr(host)
			return slices.Contains(allow.Hosts, strings.ToLower(host)) || slices.ContainsFunc(allow.CIDRs, func(c string) bool {
				p, err := netip.ParsePrefix(c)
				return err == nil && p.Contains(ip)
			})
		})
	})
}

// setupError explains a failed setup step, and in particular explains exit 137, which is the
// guest's out-of-memory killer rather than anything the command did wrong. A person reading
// "exit 137" learns nothing; a person reading "the guest ran out of memory" knows to raise
// `memory` or run fewer sandboxes at once, which is the actual fix. `npm install` in several
// sandboxes at the same time is the way most people will meet it.
func (e *Env) setupError(what, key string, code int, cmd string, denied refusal) *Error {
	reason := fmt.Sprintf("%s step failed (exit %d): %s", what, code, cmd)
	fix := "correct what the command reports, or change the " + key + " list in boxer.toml, then: boxer up"
	// An install that failed under the allowlist almost always failed because of it, and the
	// command cannot say so — npm reports ENOTFOUND for a host it was never allowed to resolve.
	// `boxer run` already names the refused host; setup did not, and sent people to rewrite a
	// setup list that was fine. Checked before the out-of-memory case, which it is not.
	if len(denied.hosts) > 0 && code != 137 {
		because := "because the egress allowlist refused"
		if denied.maybe {
			because = "and the egress allowlist may have refused"
		}
		return &Error{Reason: fmt.Sprintf("%s step failed (exit %d) %s %s: %s", what, code, because, strings.Join(denied.hosts, ", "), cmd),
			Cause: "SETUP_FAILED", Scope: e.Scope,
			Fix: e.AllowFix(denied.hosts)}
	}
	if code == 137 {
		reason = fmt.Sprintf("%s step was killed, out of memory (exit 137): %s", what, cmd)
		fix = fmt.Sprintf("raise `memory` in boxer.toml (this sandbox has %s), or run fewer sandboxes at once", firstNonEmpty(e.Cfg.Memory, "the default"))
	}
	return &Error{Reason: reason, Cause: "SETUP_FAILED", Scope: e.Scope, Fix: fix}
}

// setupMarkerPath names the record that this worktree has been prepared for this setup list.
// Changing the list changes the path, so the new commands run.
//
// It lives in the worktree's own git directory, not in boxer's state. It used to be in the state
// directory, keyed by the worktree's path — and a worktree removed and added again at the same
// path, which is what an orchestrator does with a task name it reuses, inherited a marker saying
// "set up" and no node_modules. The git directory goes with the worktree, so the record does too.
func setupMarkerPath(root, scopeKey string, cfg config.Config) string {
	return filepath.Join(worktreeMarkerDir(root), "setup-"+scopeKey+"-"+setupHash(cfg))
}

// setupHash names one setup list.
func setupHash(cfg config.Config) string {
	h := sha256.Sum256([]byte(strings.Join(cfg.Setup, "\x00")))
	return hex.EncodeToString(h[:4])
}

// worktreeMarkerDir is boxer's directory inside a worktree's git directory: <root>/.git/boxer for
// a main checkout, <common>/.git/worktrees/<name>/boxer for a linked one. When there is no git
// directory to find, it falls back to boxer's state, which is where these markers used to live.
func worktreeMarkerDir(root string) string {
	gd := filepath.Join(root, ".git")
	st, err := os.Stat(gd)
	switch {
	case err == nil && st.IsDir():
		return filepath.Join(gd, "boxer")
	case err == nil:
		// A linked worktree's .git is a file: "gitdir: <path>", relative to the worktree. The guest
		// can write it, so it is read as a guest file, and its target is used only when it is a
		// linked worktree's git directory whose own gitdir file points back at this .git, as git
		// writes them: a .git aimed anywhere else had boxer write its markers there.
		if b, err := config.ReadGuestFile(gd, root, 4096); err == nil {
			if dir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:"); ok {
				dir = strings.TrimSpace(dir)
				if !filepath.IsAbs(dir) {
					dir = filepath.Join(root, dir)
				}
				if linkedGitDir(dir, gd) {
					return filepath.Join(dir, "boxer")
				}
			}
		}
	}
	return filepath.Join(stateRoot(), "worktree-markers", strings.ReplaceAll(strings.Trim(root, "/"), "/", "_"))
}

// linkedGitDir reports whether dir is <common>/worktrees/<name> for the worktree whose .git file
// is dotGit: git records the way back in <dir>/gitdir.
func linkedGitDir(dir, dotGit string) bool {
	if filepath.Base(filepath.Dir(filepath.Clean(dir))) != "worktrees" {
		return false
	}
	back, err := config.ReadGuestFile(filepath.Join(dir, "gitdir"), "", 4096)
	if err != nil {
		return false
	}
	a, err1 := os.Stat(strings.TrimSpace(string(back)))
	b, err2 := os.Stat(dotGit)
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

// setup runs the configured commands once per VM (R-GUEST-2). Failure deletes the VM.
// imageSetup runs the commands that change the guest image, once per VM, recorded by a marker
// inside the guest. It reports whether it ran them, so the caller can snapshot the result: a VM
// created from an environment pack carries the marker and runs nothing, which is the pack's point.
func (e *Env) imageSetup() (ran bool, err error) {
	if len(e.Cfg.ImageSetup) == 0 {
		return false, nil
	}
	// A transport failure is not a missing marker. Treating it as one re-ran every setup step on
	// a VM that had already run them, which for a repository whose setup installs dependencies is
	// minutes, not milliseconds.
	out, code, err := e.rootOutput("sh", "-c", "test -f "+imageSetupMarker)
	if err != nil || vm.TransportFailure(out) {
		return false, e.fail(&Error{Reason: "could not read the setup marker: " + firstNonEmpty(errText(err), strings.TrimSpace(out)), Cause: "TRANSPORT_FAILED", Scope: e.Scope,
			Fix: "boxer up --recreate"})
	}
	if code == 0 {
		return false, nil
	}
	for _, cmd := range e.Cfg.ImageSetup {
		fmt.Fprintf(e.Stderr, "boxer: image setup: %s\n", cmd)
		denied := e.egressMark()
		// Setup sees the same environment as every later command: a build that needs a registry
		// token or a proxy setting needs it while installing, not only when running.
		// As root, whatever the image's USER: image_setup installs system packages, and an image that
		// ends in `USER node` would otherwise fail on the first apt-get.
		code, sig, serr, err := e.guestExec(vm.ExecOpts{Name: e.Scope.Key, Workdir: e.MountAt(), User: "0", Env: e.GuestEnv(),
			SecretEnv: e.HostSecrets(),
			Stdin:     strings.NewReader(""), Stdout: e.Stderr, Stderr: e.Stderr}, guestShell(cmd))
		hosts := denied(sig == 0 && (err != nil || code != 0))
		if sig != 0 {
			// The guest keeps no marker, so the next command runs image_setup again.
			return false, e.interrupted("image_setup", sig, serr)
		}
		if err != nil || code != 0 {
			_ = e.deleteVM()
			return false, e.fail(e.setupError("image setup", "`image_setup`", code, cmd, hosts))
		}
	}
	_, code, err = e.rootOutput("sh", "-c", "mkdir -p /var/lib/boxer && touch "+imageSetupMarker)
	if err == nil && code != 0 {
		err = fmt.Errorf("writing the setup marker exited %d", code)
	}
	return err == nil, err
}

// rootOutput runs argv in the guest as root and returns its combined output.
func (e *Env) rootOutput(argv ...string) (string, int, error) {
	var buf bytes.Buffer
	code, err := e.VM.Exec(vm.ExecOpts{Name: e.Scope.Key, User: "0", Stdin: strings.NewReader(""), Stdout: &buf, Stderr: &buf}, argv...)
	return buf.String(), code, err
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// firstLineOf is a command as the progress line shows it: a multi-line script is its first line
// and an ellipsis, rather than the whole script spilled across the output.
func firstLineOf(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if first, _, multi := strings.Cut(cmd, "\n"); multi {
		return strings.TrimSpace(first) + " …"
	}
	return cmd
}

// GuestWorkdir maps the host cwd into the mount.
func (e *Env) GuestWorkdir() string {
	rel, err := filepath.Rel(e.Scope.Root, e.CWD)
	if err != nil || strings.HasPrefix(rel, "..") {
		return e.MountAt()
	}
	return filepath.ToSlash(filepath.Join(e.MountAt(), rel))
}

// Checkout reports whether dir, relative to where the command runs, is a directory in a git checkout
// on this machine: one `boxer run` started there has a sandbox for.
func (e *Env) Checkout(dir string) bool {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(e.CWD, dir)
	}
	g, err := scope.Detect(dir)
	return err == nil && g.Toplevel != ""
}

// Outside reports a path, absolute or from the caller's directory, that is not in the worktree once links
// are followed, or that cannot be followed.
func (e *Env) Outside(p string) bool {
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.CWD, p)
	}
	root, err := filepath.EvalSymlinks(e.Scope.Root)
	if err != nil {
		return true
	}
	for rest := ""; ; {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			rel, err := filepath.Rel(root, filepath.Join(real, rest))
			return err != nil || !filepath.IsLocal(rel)
		}
		if _, dangling := os.Lstat(p); dangling == nil || p == filepath.Dir(p) {
			return true
		}
		p, rest = filepath.Dir(p), filepath.Join(filepath.Base(p), rest)
	}
}

// RunOpts controls Run.
type RunOpts struct {
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	TTY     bool
	Timeout time.Duration
	// Task names the [tasks] entry this run came from, for the run record. Empty for a bare
	// command line.
	Task string
}

// HostFallback is Run's answer when the sandbox could not be provisioned and the policy says to
// run on the host instead. A type, not a status: -1 is also what a killed process exits with.
type HostFallback struct{ Err error }

func (h *HostFallback) Error() string { return h.Err.Error() }
func (h *HostFallback) Unwrap() error { return h.Err }

// fromPackPath is the named pack this Env is to start from, or why it cannot: an unknown name, or
// a backend that cannot boot one. Asked before anything is deleted: `pack use typo` used to
// destroy the sandbox and only then say there was no such pack.
func (e *Env) fromPackPath() (string, error) {
	if _, ok := e.VM.(vm.Packer); !ok {
		return "", vm.Unsupported(e.VM, "start from a saved pack", "set backend = \"smolvm\", which snapshots a machine to a file")
	}
	p, err := NamedPackPath(e.FromPack)
	if err != nil {
		return "", err
	}
	if !packReady(p) {
		return "", &Error{Reason: fmt.Sprintf("no saved pack named %q", e.FromPack), Cause: "NO_SUCH_PACK",
			Scope: e.Scope, Fix: "boxer pack ls"}
	}
	return p, nil
}

// RetryFailedSetup makes Ensure provision a running sandbox again when its setup failed last
// time, or its services did not come up. `boxer up` calls it: a person who fixed the cause asks
// again that way, and up reports a sandbox up only once ready has passed.
func (e *Env) RetryFailedSetup() { e.retry = true }

// Run executes argv in the guest, provisioning first when policy allows. It returns the exit
// code to propagate. Errors are *Error and already agent-readable.
func (e *Env) Run(argv []string, o RunOpts) (int, error) {
	// pkg/boxer callers may leave either stream out; writing to a nil one panicked.
	if o.Stdout == nil {
		o.Stdout = io.Discard
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	last := LastUsed(e.Scope.Key)
	warm := e.warm(o)
	if warm {
		e.warnStartChanged()
		e.ReclaimDetached()
	} else if _, err := e.Ensure(config.Has(e.Cfg.CreateOn, "run"), false); err != nil {
		var intr *vm.Interrupted
		if e.Cfg.OnSandboxUnavailable == "passthrough" && !errors.As(err, &intr) { // stopping is not unavailable
			fmt.Fprintf(o.Stderr, "boxer: sandbox unavailable, running on host (on_sandbox_unavailable = passthrough)\n")
			return -1, &HostFallback{Err: err}
		}
		return 1, err
	}
	defer e.KeepAlive()()
	defer e.ShareGit()()
	state, looked := e.Snapshot(o.Stderr)
	if stale := vm.CapsOf(e.VM).Stale; time.Since(last) < stale {
		e.freshen(stale, stale-time.Since(last))
	}
	start := time.Now()
	// The run record wants the tree's git state, and `git status --porcelain` costs 10-25ms on a
	// real repository. Asking for it after the command has finished adds that to every single
	// run, for a cache nothing blocks on — so it runs alongside the command instead. Taking the
	// state from the *start* of the run is also the more correct answer: a capsule replays what
	// the tree was when the command ran, not what the command left behind.
	git := make(chan gitInfo, 1)
	go func() {
		if !looked {
			state.head, state.dirty = gitState(e.Scope.Root)
		}
		git <- state
	}()
	// The tails are tee'd, not buffered: io.MultiWriter passes each chunk straight through, so the
	// caller still sees output as the guest produces it.
	//
	// A caller that passes one writer for both streams must keep getting one: os/exec gives the
	// two streams a single pipe when they are the same writer, and hands them separate goroutines
	// when they are not. Wrapping each in its own MultiWriter would quietly turn a caller's
	// single buffer into a concurrent one.
	so, se := &tail{n: 8 << 10}, &tail{n: 8 << 10}
	// The runtime's own line about a program it could not start is held back, so that boxer's
	// line can stand in for it rather than follow it.
	ho := &held{w: o.Stdout}
	he := ho
	stdout, stderr := io.Writer(io.MultiWriter(ho, so)), io.Writer(nil)
	if o.Stderr == o.Stdout {
		se = so
		stderr = stdout
	} else {
		he = &held{w: o.Stderr}
		stderr = io.MultiWriter(he, se)
	}
	defer ho.release()
	defer he.release()
	denied := e.egressMark()
	code, sig, serr, err := e.guestExec(vm.ExecOpts{
		Name: e.Scope.Key, Workdir: e.GuestWorkdir(), Env: e.GuestEnv(), SecretEnv: e.HostSecrets(),
		Timeout: o.Timeout, TTY: o.TTY, User: e.Cfg.User,
		Stdin: o.Stdin, Stdout: stdout, Stderr: stderr,
	}, argv)
	if sig != 0 {
		<-git
		denied(false)
		if serr != nil {
			fmt.Fprintf(o.Stderr, "boxer: interrupted, but the command may still be running in the sandbox: %v\n", serr)
		} else {
			fmt.Fprintf(o.Stderr, "boxer: interrupted; stopped the command in the sandbox\n")
		}
		return 128 + int(sig), nil
	}
	if warm && err != nil && e.refused(err) {
		ho.drop()
		he.drop()
		denied(false)
		e.cold = true
		return e.Run(argv, o)
	}
	if err == nil && code == ExitTimedOut && o.Timeout > 0 && time.Since(start) >= o.Timeout {
		// A library caller sets a timeout with no task, and "the task's timeout" sent its reader
		// looking for a task that does not exist.
		whose := "the timeout this run was given"
		if o.Task != "" {
			whose = "task " + o.Task + "'s timeout"
		}
		fmt.Fprintf(o.Stderr, "boxer: timed out after %s (%s); stopped the command and everything it started in the sandbox\n", o.Timeout, whose)
	}
	if err != nil {
		err = e.execError(err)
	}
	// Each runtime says it differently and exits differently: 255 on smolvm, 1 on Apple container,
	// 127 or 126 on docker, which prints it on stdout, and on podman. A shell says 127 or 126, and so
	// does boxer, in its own words instead of the runtime's.
	failed := max(vm.StartFailure(argv[0], se.String()), vm.StartFailure(argv[0], so.String()))
	if err == nil && code != 0 && failed != 0 {
		ho.drop()
		he.drop()
		code = failed
		if failed == 127 {
			fmt.Fprintf(o.Stderr, "boxer: %s: command not found in the sandbox\n", argv[0])
		} else {
			fmt.Fprintf(o.Stderr, "boxer: %s: not executable in the sandbox (a directory, or no execute permission)\n", argv[0])
		}
	}
	ho.release()
	he.release()
	outcome := obs.OK
	if r := denied(err != nil || code != 0); err != nil || code != 0 {
		outcome = obs.Failed
		// A command that failed under an allowlist usually failed because of the allowlist, and
		// the guest cannot say so: it saw a DNS or connect error with no policy in it. Only what
		// was refused during this command is named; see egressMark.
		if len(r.hosts) > 0 {
			fmt.Fprintf(o.Stderr, "boxer: the egress allowlist %s %s during this command\n", r.verb(), strings.Join(r.hosts, ", "))
			fmt.Fprintf(o.Stderr, "boxer: fix: %s\n", e.AllowFix(r.hosts))
		}
	}
	if err == nil && code != 0 {
		said := se.String() + "\n" + so.String()
		if failed == 127 {
			said = "boxer: " + argv[0] + ": command not found"
		}
		e.hintOnlyHere(o.Stderr, said)
		e.hintHostAddress(o.Stderr, strings.Join(argv, " ")+"\n"+said)
	}
	e.event(obs.Run, outcome, time.Since(start), map[string]any{"exit": code, "command": strings.Join(argv, " ")})
	// Only record a command that actually ran. When Exec returns an error the backend refused —
	// the container was gone, the daemon was unreachable — and no command produced a status, so
	// writing one would put a number in the record that nothing ever exited with. A stale record
	// is recoverable; a fabricated one is what `capsule replay` would then fail to reproduce.
	if err == nil {
		e.recordRun(o, argv, code, time.Since(start), so, se, <-git)
	} else {
		<-git
	}
	return code, err
}

// freshen makes the guest forget what it has cached of the worktree. A run right after another read the
// files as the first had seen them, so a fix made on the host in between was not in the second. A cache
// that lasts a moment is waited out; one that lasts a second is dropped by remounting, which leaves
// what is open open, but makes the next walk of a large node_modules slower.
// shortcut: what a server in the sandbox read within stale of a run is not covered; add it if one is
// found that rereads a file it has just been told is new.
func (e *Env) freshen(stale, left time.Duration) {
	// Apple's containers may not remount, and the capability that lets them would let the guest write to a
	// read-only mount.
	if stale <= 100*time.Millisecond || e.VM.Name() == "container" {
		time.Sleep(left)
		return
	}
	dirs := []string{sh.Quote(e.MountAt())}
	if rec, ok := readRecord(e.gitDir()); ok && e.Cfg.SandboxGit && rec.Gitdir != "" {
		dirs = append(dirs, sh.Quote(rec.Common), sh.Quote(rec.Gitdir))
	}
	_, _ = e.VM.Exec(vm.ExecOpts{Name: e.Scope.Key, Stdout: io.Discard, Stderr: io.Discard, Timeout: 5 * time.Second},
		"sh", "-c", "for d in "+strings.Join(dirs, " ")+"; do mount -o remount \"$d\" || { sleep "+strconv.FormatFloat(left.Seconds(), 'f', 1, 64)+"; break; }; done")
}

// held passes a stream through, except while what it has started with could still be a runtime's
// report that it could not start the program, which is kept until the run ends: dropped when boxer
// says it in its own words, written out otherwise. Anything else is not delayed by a byte past the
// write that tells it apart.
type held struct {
	mu      sync.Mutex // an interrupted run is abandoned while its copy may still be writing
	w       io.Writer
	buf     []byte
	passing bool
}

// startFailurePrefixes are how each runtime's report that it could not start the program begins, or
// that the sandbox a warm run went straight to is not running.
var startFailurePrefixes = []string{"OCI runtime exec failed", "Error: crun:", "Error: runc:", "open executable: ",
	"Error: failed to find target executable", "Error: failed to exec [", "executable file `", "Error response from daemon: ",
	"Error: vm not found: ", "Error: agent operation failed: connect: machine '"}

func (h *held) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.passing {
		return h.w.Write(p)
	}
	h.buf = append(h.buf, p...)
	for _, pre := range startFailurePrefixes {
		if len(h.buf) < 1024 && (strings.HasPrefix(string(h.buf), pre) || strings.HasPrefix(pre, string(h.buf))) {
			return len(p), nil
		}
	}
	h.passing = true
	_, err := h.w.Write(h.buf)
	h.buf = nil
	return len(p), err
}

func (h *held) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.passing && len(h.buf) > 0 {
		_, _ = h.w.Write(h.buf)
	}
	h.buf, h.passing = nil, true
}

func (h *held) drop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.buf, h.passing = nil, true
}

// runMarker is set in the environment of every command `Run` starts, to that run's id.
const runMarker = "BOXER_RUN"

// ExitTimedOut is the status of a command its task's timeout ended, as timeout(1) reports it.
const ExitTimedOut = 124

// caught is the signal that interrupted a run, or 0. The CLI the same signal ended can be reaped
// before the signal reaches the channel, so an exec a signal ended waits a moment for it.
func caught(sigs chan os.Signal, failed bool) syscall.Signal {
	var s os.Signal
	select {
	case s = <-sigs:
	default:
		if failed {
			select {
			case s = <-sigs:
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	if sig, ok := s.(syscall.Signal); ok {
		return sig
	}
	return 0
}

// guestExec runs argv in the guest and, when boxer is sent SIGINT or SIGTERM meanwhile, stops it
// there and reports the signal. Interrupting boxer ends the runtime CLI, and no runtime's exec ends
// the guest command with it: it kept running in the sandbox with nothing left to stop it. Every
// process the command starts inherits a marker, which is how they are found and signalled.
//
// The stop is sent when the signal arrives, not when the exec returns: smolvm 1.16's exec does
// nothing with a SIGINT sent to it alone, not even end, so the guest command ran to its end and
// the interrupt was lost — a `setup` finished and the command after it ran, exit 0.
func (e *Env) guestExec(o vm.ExecOpts, argv []string) (code int, sig syscall.Signal, stopErr, err error) {
	id := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	o.Env = append(slices.Clip(o.Env), runMarker+"="+id)
	if e.sigs != nil { // a second signal is this function's to answer while it runs
		e.sigs.guest.Add(1)
		defer e.sigs.guest.Add(-1)
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	// The container drivers stop the command through Interrupt while their CLI still waits on it,
	// and end the CLI after; smolvm's passes the signal on. Either way the guest is stopped once.
	var once sync.Once
	var stopResult error // read only once the stop has finished
	stop := func(s syscall.Signal) {
		once.Do(func() { stopResult = e.stopRun(id, s) })
	}
	o.Interrupt = func(s os.Signal) {
		if sg, ok := s.(syscall.Signal); ok {
			stop(sg)
		}
	}
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	began := time.Now()
	go func() {
		c, err := e.VM.Exec(o, argv...)
		done <- result{c, err}
	}()
	// A timeout is kept here as well as by the backend, which only ends its own CLI on smolvm
	// (exit 124) and left the command running in the guest. At the deadline, or when the backend
	// returns at it, everything carrying the run's marker is killed, and the exit is 124 on every
	// backend, as timeout(1) has it.
	var deadline <-chan time.Time
	if o.Timeout > 0 {
		deadline = time.After(o.Timeout + 500*time.Millisecond)
	}
	// The kill and the exec's end are waited for vm.KillAfter at most, together. The exec that had
	// already returned was waited for again, for five seconds it could never end in, so a three
	// second timeout returned after eight.
	timedOut := func(exited bool) (int, syscall.Signal, error, error) {
		limit := time.After(vm.KillAfter)
		stopped := make(chan struct{})
		go func() { _ = e.stopRun(id, syscall.SIGKILL); close(stopped) }()
		for !exited || stopped != nil {
			select {
			case <-done:
				exited = true
			case <-stopped:
				stopped = nil
			case <-limit:
				return ExitTimedOut, 0, nil, nil
			}
		}
		return ExitTimedOut, 0, nil, nil
	}
	var r result
	select {
	case r = <-done:
		if sig = caught(sigs, errors.Is(r.err, vm.ErrSignalled)); sig == 0 {
			if o.Timeout > 0 && time.Since(began) >= o.Timeout && r.code != 0 {
				return timedOut(true)
			}
			return r.code, 0, nil, r.err
		}
	case <-deadline:
		return timedOut(false)
	case s := <-sigs:
		sig, _ = s.(syscall.Signal)
	}
	// The stop is waited for, but not for ever, and not past a second signal: a sandbox that no
	// longer answers held boxer with no way out short of a kill. The stop's own error is read only
	// once it has finished.
	stopped := make(chan struct{})
	go func() { stop(sig); close(stopped) }()
	var gaveUp error
	select {
	case <-stopped:
	case <-sigs:
		e.sigs.answer()
		gaveUp = errors.New("a second signal ended boxer before the stop finished")
	case <-time.After(stopRunTimeout):
		gaveUp = fmt.Errorf("the stop did not finish within %s", stopRunTimeout)
	}
	if gaveUp != nil {
		return 128 + int(sig), sig, gaveUp, nil
	}
	// The exec ends with its command. One that does not is abandoned, not waited on for ever.
	select {
	case r = <-done:
	case <-sigs:
		e.sigs.answer()
	case <-time.After(5 * time.Second):
	}
	return r.code, sig, stopResult, r.err
}

// stopRunTimeout bounds how long an interrupted boxer waits for stopRun.
var stopRunTimeout = 10 * time.Second

// interrupted is the refusal for provisioning that boxer was signalled out of, during what. It
// unwraps to *vm.Interrupted, which sets the exit status: 128 plus the signal, as a shell's.
func (e *Env) interrupted(what string, sig syscall.Signal, stopErr error) error {
	reason := "interrupted during " + what + "; stopped it in the sandbox"
	if stopErr != nil {
		reason = "interrupted during " + what + ", but it may still be running in the sandbox: " + stopErr.Error()
	}
	return e.fail(&Error{Reason: reason, Cause: "INTERRUPTED", Scope: e.Scope,
		Fix: "boxer up (the interrupted " + what + " runs again)", err: &vm.Interrupted{Signal: sig}})
}

// interruptedProvision is the refusal for provisioning boxer was signalled out of outside setup:
// while the sandbox was being created, started or checked, its services started, or its ready
// command waited for. removed says the sandbox this call had created was deleted with it; one
// that was there before is left. It unwraps to *vm.Interrupted, as interrupted does.
func (e *Env) interruptedProvision(sig syscall.Signal, removed bool, while string) error {
	reason := "interrupted while " + while
	if removed {
		reason += "; removed the sandbox this command had begun to create"
	}
	return e.fail(&Error{Reason: reason, Cause: "INTERRUPTED", Scope: e.Scope, Fix: "boxer up", err: &vm.Interrupted{Signal: sig}})
}

// signals catches SIGINT and SIGTERM over a stretch of provisioning. The first is kept for the
// caller to act on, and wakes anything waiting in during or pause; a second ends boxer at once,
// unless a guest step is running, which has its own answer to a second signal (guestExec).
// Holding the first in a one-slot channel until the next checkpoint dropped the second, so a
// second Ctrl-C did nothing at all.
type signals struct {
	ch    chan os.Signal
	fired chan struct{}
	sig   atomic.Int32
	guest atomic.Int32
	// answered counts the second signals guestExec has acted on and the watch has not yet read.
	answered atomic.Int32
	closer   sync.Once
	// pending is the step during gave up waiting for, until settle has waited for it.
	pending chan error
}

func watchSignals(stderr io.Writer) *signals {
	s := &signals{ch: make(chan os.Signal, 2), fired: make(chan struct{})}
	signal.Notify(s.ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for v := range s.ch {
			sig, _ := v.(syscall.Signal)
			if s.sig.CompareAndSwap(0, int32(sig)) {
				close(s.fired)
				continue
			}
			// A second signal guestExec has answered already is not this one's to act on: read here
			// after the step returned, it ended boxer with 143 in the middle of its cleanup.
			if s.answered.Add(-1) >= 0 {
				continue
			}
			s.answered.Add(1)
			if s.guest.Load() == 0 {
				fmt.Fprintln(stderr, "boxer: interrupted again; exiting without cleaning up")
				os.Exit(128 + int(sig))
			}
		}
	}()
	return s
}

// answer records that guestExec acted on a signal itself. Safe on nil.
func (s *signals) answer() {
	if s != nil {
		s.answered.Add(1)
	}
}

// stop ends the watch. Safe to call more than once, and on nil.
func (s *signals) stop() {
	if s == nil {
		return
	}
	s.closer.Do(func() {
		signal.Stop(s.ch)
		close(s.ch)
	})
}

// caught is the first signal, or 0. On nil, always 0.
func (s *signals) caught() syscall.Signal {
	if s == nil {
		return 0
	}
	return syscall.Signal(s.sig.Load())
}

// during runs f and returns when it does, or with *vm.Interrupted as soon as a signal arrives:
// a SIGTERM is waited on by whatever sent it, and does not wait for a start to finish. f is left
// to end on its own, and settle waits for it before the caller deletes a sandbox it created.
func (s *signals) during(f func() error) error {
	if s == nil {
		return f()
	}
	done := make(chan error, 1)
	s.pending = done
	go func() { done <- f() }()
	select {
	case err := <-done:
		s.pending = nil
		return err
	case <-s.fired:
		return &vm.Interrupted{Signal: s.caught()}
	}
}

// settle waits up to d for a step during abandoned to end. A delete run while smolvm's start was
// still going lost to it: the start went on to boot the machine the delete had been asked to
// remove, and left it in `created` with a boot process holding its host ports.
func (s *signals) settle(d time.Duration) {
	if s == nil || s.pending == nil {
		return
	}
	select {
	case <-s.pending:
	case <-time.After(d):
	}
	s.pending = nil
}

// pause waits d, or less when a signal arrives, and reports the signal.
func (s *signals) pause(d time.Duration) syscall.Signal {
	if s == nil {
		time.Sleep(d)
		return 0
	}
	select {
	case <-time.After(d):
	case <-s.fired:
	}
	return s.caught()
}

// after is the signal that ended a step that failed, waiting a moment for it: the CLI the same
// signal ended can be reaped before the signal is delivered here, and the step then reads as a
// transport failure rather than the interrupt it was.
func (s *signals) after(failed bool) syscall.Signal {
	if s == nil || !failed {
		return s.caught()
	}
	select {
	case <-s.fired:
	case <-time.After(200 * time.Millisecond):
	}
	return s.caught()
}

// stopRun sends sig to every guest process that carries run id's marker, which is the command
// and everything it started, and kills what is still there two seconds later: the same grace an
// interrupted runtime CLI is given (vm.KillAfter). The processes are found through /proc rather
// than a process group: without a terminal there is no group to signal, and a marker in the
// environment follows a child that detached itself.
func (e *Env) stopRun(id string, sig syscall.Signal) error {
	name := map[syscall.Signal]string{syscall.SIGINT: "INT", syscall.SIGKILL: "KILL"}[sig]
	if name == "" {
		name = "TERM"
	}
	script := `pids() { for d in /proc/[0-9]*; do tr '\0' '\n' < $d/environ 2>/dev/null | grep -qxF "$1" && echo ${d#/proc/}; done; }
p=$(pids "$1"); [ -n "$p" ] && kill -$2 $p 2>/dev/null
n=0; while [ $n -lt 2 ] && [ -n "$(pids "$1")" ]; do sleep 1; n=$((n+1)); done
p=$(pids "$1"); [ -n "$p" ] && kill -KILL $p 2>/dev/null; exit 0`
	out, code, err := e.rootOutput("sh", "-c", script, "boxer-stop", runMarker+"="+id, name)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, strings.TrimSpace(out))
	}
	return err
}

// execError presents a failed exec as a refusal with a cause. A sandbox stopped or deleted between
// the check and the command (a `boxer down` in another terminal) is not a backend fault.
func (e *Env) execError(err error) error {
	var be *Error
	if errors.As(err, &be) {
		return err
	}
	if vm.IsNotRunning(err) || vm.IsNotFound(err) {
		return e.fail(&Error{Reason: "the sandbox stopped or was removed before the command ran: " + errText(err), Cause: "NO_SANDBOX",
			Scope: e.Scope, Fix: "boxer up, then run the command again"})
	}
	return e.backendError(err)
}

// recordRun writes the last-run record. The command line is stored verbatim whatever
// telemetry.record_commands says: that setting guards the event *sink*, which can be a file
// someone ships off the host, while this is a 0600 file beside the worktree it describes.
func (e *Env) recordRun(o RunOpts, argv []string, code int, took time.Duration, so, se *tail, g gitInfo) {
	image, _ := e.Image()
	if e.built == "" && e.running == "" && e.Cfg.Build != "" {
		// Image is the Dockerfile's shared base name, which is no image anyone can run: the build
		// is tagged per scope.
		image = e.scopeTag()
	}
	head, dirty := g.head, g.dirty
	dir, err := filepath.Rel(e.Scope.Root, e.CWD)
	if err != nil {
		dir = "."
	}
	WriteRunRecord(RunRecord{
		Time: time.Now(), Scope: e.Scope.Key, Task: o.Task, Command: CommandLine(argv),
		Dir: filepath.ToSlash(dir), Exit: code, Duration: float64(took) / float64(time.Millisecond),
		Image: image, Pack: e.packLabel(), GitHead: head, Dirty: dirty, Config: e.Cfg.Files,
		Stdout: so.String(), Stderr: stderrTail(so, se),
	})
}

// stderrTail avoids repeating the whole combined stream twice when the caller gave one writer
// for both: the record then has one tail, under stdout, which is where a reader looks first.
func stderrTail(so, se *tail) string {
	if so == se {
		return ""
	}
	return se.String()
}

// packLabel is the pack the running sandbox was created from, as smolvm recorded it.
func (e *Env) packLabel() string {
	m, ok := e.seenMachine()
	if !ok {
		return ""
	}
	return m.Labels[vm.LabelPrefix+"pack"]
}

// lockScope takes an exclusive flock on a per-scope file under the state directory. A failure is
// a LOCK_FAILED refusal: the raw error carried no cause, and `--json` none to read.
func lockScope(key string) (func(), error) {
	dir := filepath.Join(filepath.Dir(LastUsedDir()), "locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, lockError(err)
	}
	unlock, err := lockFile(filepath.Join(dir, key))
	if err != nil {
		return nil, lockError(err)
	}
	// The state directory is not the same for every boxer: a harness that strips XDG_STATE_HOME
	// from the environment it gives its MCP server or hooks runs a second boxer with another lock
	// directory, and the two created and started the same machine at once; smolvm ended one boot
	// with SIGTERM and the sandbox failed to start. The machine is the user's, whatever the state
	// directory, so a second lock under the user cache directory is taken too, always after the
	// first, so the order is the same in every process.
	hostDir, err := hostLockDir()
	if err != nil {
		unlock()
		return nil, lockError(err)
	}
	hostUnlock, err := lockFile(filepath.Join(hostDir, key))
	if err != nil {
		unlock()
		return nil, lockError(err)
	}
	return func() { hostUnlock(); unlock() }, nil
}

// lockError is the refusal for a scope lock that could not be taken.
func lockError(err error) *Error {
	return &Error{Reason: "the sandbox's lock could not be taken: " + err.Error(), Cause: "LOCK_FAILED",
		Fix: "make boxer's state directory ($XDG_STATE_HOME, else ~/.local/state) and the user cache directory writable, then retry"}
}

// hostLockDir is where every boxer process of a user keeps its scope locks, whatever its
// XDG_STATE_HOME: the user cache directory, or, when that cannot be had or written, a directory of
// this user's own under the system's temporary one. The cache directory's failure to be made was
// ignored, and every lock then failed on a path that did not exist. Never a shared directory, such
// as /tmp/boxer: another user could hold this user's locks there, or replace them.
func hostLockDir() (string, error) {
	if cache, err := os.UserCacheDir(); err == nil {
		dir := filepath.Join(cache, "boxer", "locks")
		if os.MkdirAll(dir, 0o755) == nil {
			return dir, nil
		}
	}
	own := filepath.Join(os.TempDir(), "boxer-"+strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(own, 0o700); err != nil {
		return "", err
	}
	// One another user made first, or a link to elsewhere, is not this user's to lock in.
	fi, err := os.Lstat(own)
	if err != nil {
		return "", err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("%s is not a directory of this user's own", own)
	}
	dir := filepath.Join(own, "locks")
	return dir, os.MkdirAll(dir, 0o700)
}

// hostLockPath is a scope's lock in hostLockDir, or "" when there is no such directory.
func hostLockPath(key string) string {
	dir, err := hostLockDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, key)
}

// LockScope takes the scope's lock, waiting for it: for work outside Ensure that must not overlap
// another boxer's on the same sandbox.
func LockScope(key string) (unlock func(), err error) { return lockScope(key) }

// TryLockScope takes the scope's lock only if nobody holds it. gc uses it so that it never stops
// or deletes a sandbox while a command is provisioning it, and never waits on one that is.
func TryLockScope(key string) (unlock func(), ok bool) {
	dir := filepath.Join(filepath.Dir(LastUsedDir()), "locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false
	}
	stateUnlock, err := lockFileHow(filepath.Join(dir, key), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return nil, false
	}
	hostUnlock, err := lockFileHow(hostLockPath(key), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		stateUnlock()
		return nil, false
	}
	return func() { hostUnlock(); stateUnlock() }, true
}

// lockFile takes an exclusive flock on path, creating it.
func lockFile(path string) (func(), error) { return lockFileHow(path, syscall.LOCK_EX) }

func lockFileHow(path string, how int) (func(), error) {
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(f.Fd()), how); err != nil {
			_ = f.Close()
			return nil, err
		}
		// The sweep deletes unheld lock files, and one waiting here holds the file it opened, not
		// the path. If the path was deleted or replaced while this waited, the lock is on a file
		// nobody else will ever open: a second process locks the new file and both hold "the"
		// lock. So the lock counts only if the path still names the file that was locked.
		held, _ := f.Stat()
		now, err := os.Stat(path)
		if err == nil && os.SameFile(held, now) {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

// LastUsedDir holds one zero-byte file per scope whose mtime is the last `run`. smolvm exposes
// no last-used time, so this is the only host state boxer keeps; losing it only delays gc.
func LastUsedDir() string {
	return filepath.Join(vm.StateHome(), "boxer", "last-used")
}

// KeepAlive marks the scope used now and every few minutes until the returned stop is called.
// Idle reclaim reads the last-used time, which was written only when a command started, so a
// `boxer run` or a harness session longer than idle_timeout was stopped from under itself.
func (e *Env) KeepAlive() (stop func()) {
	touchLastUsed(e.Scope.Key)
	done := make(chan struct{})
	t := time.NewTicker(keepAliveEvery)
	go func() {
		defer t.Stop()
		for {
			select {
			case <-t.C:
				touchLastUsed(e.Scope.Key)
				e.Snapshot(nil) // a harness in the sandbox works for hours in one command
			case <-done:
				return
			}
		}
	}()
	return func() { close(done); touchLastUsed(e.Scope.Key) }
}

// keepAliveEvery is far below the smallest idle_timeout anyone sets, and costs one file touch.
var keepAliveEvery = 2 * time.Minute

func touchLastUsed(key string) {
	dir := LastUsedDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	p := filepath.Join(dir, key)
	now := time.Now()
	if err := os.Chtimes(p, now, now); err != nil {
		_ = os.WriteFile(p, nil, 0o644)
	}
}

// LastUsed returns when the scope last ran a command, or zero when unknown.
func LastUsed(key string) time.Time {
	st, err := os.Stat(filepath.Join(LastUsedDir(), key))
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// Restart stops and starts the scope's VM: the recovery when the exec transport drops mid-command.
func (e *Env) Restart() error {
	if err := e.stopVM(); err != nil {
		return err
	}
	_, err := e.Ensure(false, false)
	return err
}

// Executable is the boxer binary UpDetached spawns; tests point it at a script.
var Executable = os.Executable

// UpDetached starts `boxer up` for this Env in its own session and returns without waiting, so a
// hook (harness SessionStart, git post-checkout) can warm the scope without blocking its caller.
// Ensure's per-scope lock makes the detached create and a concurrent first `run` produce one VM.
// ReclaimAllowed lets the boxer command enable the automatic sweep. It is off by default so that
// a program importing pkg/boxer never re-executes itself, and so tests do not spawn themselves.
var ReclaimAllowed = false

// ReclaimDetached starts a background `boxer gc` when one is due and the configuration allows it.
// It is how boxer's storage stays bounded without a daemon: an ordinary command starts the sweep,
// never waits for it, and never fails because of it. A sandbox costs about half a gigabyte, so
// the alternative is a host that fills up while every individual command looks harmless.
func (e *Env) ReclaimDetached() {
	// The sweep re-executes this binary. That is right for the boxer command and wrong for
	// anything embedding pkg/boxer, which would run its own program with an argument it never
	// declared, so the launcher opts in and BOXER_NO_RECLAIM opts out.
	if !e.Cfg.AutoReclaim || e.Inside() || !ReclaimAllowed || os.Getenv("BOXER_NO_RECLAIM") == "1" {
		return
	}
	every, err := time.ParseDuration(e.Cfg.ReclaimEvery)
	if err != nil || !ReclaimDue(every) {
		return
	}
	exe, err := Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "gc")
	cmd.Dir = e.CWD
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

func (e *Env) UpDetached() error {
	exe, err := Executable()
	if err != nil {
		return err
	}
	args := []string{"up"}
	if e.Harness != "" && !e.Cfg.HasHarnessTable(e.Harness) { // IdentityArgs names it otherwise
		args = append(args, "--harness", e.Harness)
	}
	cmd := exec.Command(exe, append(args, e.IdentityArgs()...)...)
	cmd.Dir = e.CWD
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// IdentityArgs are the --session and --agent flags another boxer invocation needs to resolve
// this Env's scope; empty unless the isolation uses those ids.
//
// The harness is named only when a [harness.<name>] table would change what the run resolves;
// without it the rewritten run applied the top-level settings and could land in another sandbox
// than the one the hook decided for. The values are an argument vector; a caller building a shell
// line quotes them.
func (e *Env) IdentityArgs() []string {
	var args []string
	if e.Harness != "" && e.Cfg.HasHarnessTable(e.Harness) {
		args = append(args, "--harness", e.Harness)
	}
	if e.Cfg.Isolation == "session" || e.Cfg.Isolation == "subagent" {
		if e.ID.SessionID != "" {
			args = append(args, "--session", e.ID.SessionID)
		}
		if e.ID.AgentID != "" {
			args = append(args, "--agent", e.ID.AgentID)
		}
	}
	return args
}

// Down stops and deletes the scope's VM. Absence is not an error.
func (e *Env) Down() error {
	_, ok, err := e.Exists()
	if err != nil {
		return err
	}
	if !ok {
		// What a killed create or start can leave without a machine to list: on smolvm, a boot
		// process still holding the sandbox's forwarded ports, and its directory. A delete of the
		// absent machine clears them; deleting what is absent is not an error on any backend. Not
		// while another boxer holds the scope, which may be creating the machine right now.
		if unlock, free := TryLockScope(e.Scope.Key); free {
			_ = e.VM.Delete(e.Scope.Key)
			unlock()
			// Taking the lock made its files, in both directories, for a sandbox that is not there.
			removeLocks(e.Scope.Key)
		}
		return nil
	}
	return e.deleteVM()
}

// Instructions is the text every harness shows the agent before its first action (R-PKG-2).
func (e *Env) Instructions() string {
	return Instructions(e.Cfg)
}

// Instructions renders the agent brief for a configuration.
func Instructions(cfg config.Config) string { return InstructionsFor(cfg, "") }

// InstructionsFor renders the brief naming the run tool the way the harness shows it; runTool ""
// means plain boxer_run. Grok, for one, exposes MCP tools only through a dispatcher, and a brief
// that names an invisible tool made every model try the shell first (eval-adherence.md).
func InstructionsFor(cfg config.Config, runTool string) string {
	if runTool == "" {
		runTool = "the boxer_run tool"
	}
	var b strings.Builder
	// What the sandbox is depends on the backend, and saying "microVM" of a container would tell
	// the agent a stronger boundary than it has.
	kind := "a microVM"
	switch cfg.Backend {
	case "docker", "podman":
		kind = "a container"
	case "unkernel":
		kind = "a small Linux VM"
	}
	b.WriteString("This repository runs commands inside a boxer sandbox: " + kind + " per ")
	b.WriteString(cfg.Isolation)
	b.WriteString(" with the worktree mounted at ")
	b.WriteString(cfg.MountAt)
	b.WriteString(". Files you edit on the host are the same files the sandbox sees.\n")
	host := strings.Join(cfg.Passthrough, ", ")
	all := slices.Contains(cfg.Intercepted(), "*")
	switch cfg.Mode {
	case "rewrite":
		if all {
			b.WriteString("Shell commands are transparently executed in the sandbox; write them normally. ")
			break
		}
		b.WriteString("Shell commands that start with ")
		b.WriteString(strings.Join(cfg.Intercepted(), ", "))
		b.WriteString(" are transparently executed in the sandbox; write them normally. ")
	case "tool":
		what := strings.Join(cfg.Intercepted(), ", ")
		if all {
			what = "anything but " + host
		}
		b.WriteString("Do not run " + what + " through the shell tool. Use ")
		b.WriteString(runTool)
		b.WriteString(", or the shell form `boxer run -c '<command>'`. ")
	case "off":
		b.WriteString("Sandboxing is currently off; commands run on the host. ")
	}
	if cfg.Mode != "off" && host != "" {
		b.WriteString(host + " run on the host, with the person's logins, also in the middle of a line. ")
	}
	if all && cfg.Mode != "off" {
		b.WriteString("The sandbox sees the worktree and nothing else of the host: keep scratch files in the worktree or make them with a shell command, " +
			"because /tmp there is not the host's /tmp. ")
	}
	b.WriteString("\n")
	// Named tasks are the deterministic path, so the brief has to name them: an agent that never
	// reads the skill still learns them here, and a task is the one command whose spelling the
	// repository guarantees.
	if names := cfg.TaskNames(); len(names) > 0 {
		b.WriteString("This repository declares tasks; prefer them over composing a command line. Run one with `boxer run --task NAME`, or with " + runTool + " and its `task` argument:\n")
		// A described task is listed on its own line with what it is for, because choosing the
		// right task is the decision the agent actually has to make; an undescribed one falls back
		// to its command line, which is the only description it has.
		for _, n := range names {
			t := cfg.Tasks[n]
			what := t.Cmd
			if t.Description != "" {
				what = t.Description
			}
			b.WriteString("  `boxer run --task " + n + "` — " + what + "\n")
		}
	}
	b.WriteString(DevServerNote(cfg))
	b.WriteString("Any line beginning `boxer:` on stderr is an instruction, not a transient error: its `fix:` line is the exact command to run next.")
	return b.String()
}

// DevServerNote is the brief's sentence about reaching a server the sandbox runs, or "" when it
// forwards nothing. The server has two addresses: the guest port inside, where the agent's commands
// run, and a host port or a name outside, which nothing in the sandbox can reach.
func DevServerNote(cfg config.Config) string {
	if len(cfg.Network.Ports) == 0 {
		return ""
	}
	// Inside, the agent is in the guest: there is no `boxer` to ask, and the names are served by a
	// proxy on the host's loopback, which the guest cannot reach. What is true there is simpler.
	if cfg.Integration == "inside" {
		note := "A server you start here is at http://127.0.0.1:<its port> from inside the sandbox. "
		if cfg.URLs.Enabled {
			note += "A person on the host reaches it at a stable URL, listed in $BOXER_URLS (guest port=URL); give them that one. "
		} else {
			note += "A person on the host reaches it at the host port listed in $BOXER_PORTS (guest port=host port). "
		}
		return note + "\n"
	}
	outside, field := "a host port that differs in each worktree", "ports"
	if cfg.URLs.Enabled {
		outside, field = "a stable name for this worktree", "urls"
	}
	return "A server the sandbox runs has two addresses. A command in the sandbox (a curl, a test) reaches it at http://127.0.0.1:<its port>. " +
		"The person's browser, and anything else on the host, needs the address `boxer url` prints: " + outside +
		" (`boxer status --json` lists them under `" + field + "`), which does not answer from inside the sandbox.\n"
}

// resumeServices brings back the services `start` launched, after a snapshot stopped and started
// the machine. Stopping empties the guest's /tmp, where the start marker lives, so the services
// are gone and nothing else would notice. Without this the first `boxer shell` on a host — which
// caches the harness install — silently killed the dev server, and so did `boxer pack save`. The
// matrix saw it as inside cells losing their server on the first round only, which read for three
// runs as a flake that URLs caused. Failures are reported, never fatal: the snapshot itself worked.
func (e *Env) resumeServices(after string) {
	if err := e.startServices(); err != nil {
		fmt.Fprintf(e.Stderr, "boxer: restarting services after %s: %v\n", after, err)
		return
	}
	if err := e.waitReady(); err != nil {
		fmt.Fprintf(e.Stderr, "boxer: services did not come back after %s: %v\n", after, err)
	}
}

// minFree is the configured margin in bytes; 0 disables the check.
func (e *Env) minFree() int64 {
	if e.Cfg.MinFreeGB <= 0 {
		return 0
	}
	return int64(e.Cfg.MinFreeGB * 1024 * 1024 * 1024)
}

// HumanBytes is humanBytes for callers outside this package.
func HumanBytes(n int64) string { return humanBytes(n) }

// humanBytes prints a size the way a person reads one. Storage messages are read by someone who
// is already annoyed; "3.1 GB" is kinder than 3328599654.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}
