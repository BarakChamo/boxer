// Command boxer puts agent shell commands in a smolvm microVM keyed to the git worktree.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/bundle"
	"github.com/BarakChamo/boxer/internal/cli"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/hook"
	"github.com/BarakChamo/boxer/internal/inside"
	"github.com/BarakChamo/boxer/internal/install"
	"github.com/BarakChamo/boxer/internal/mcp"
	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/shim"
	"github.com/BarakChamo/boxer/internal/vm"
)

// Version is stamped by the release build with -ldflags -X. It MUST stay a plain string constant
// initializer: the linker refuses to rewrite a variable initialized by anything else, silently,
// so computing a fallback here would unstamp every release. version() resolves the fallback at
// the point of use instead.
var Version = "dev"

// version is the version to report: the release stamp when there is one, otherwise the module
// version the toolchain recorded for a `go install ...@v1.2.3`, and only then "dev".
func version() string { return versionOrBuildInfo(Version) }

func versionOrBuildInfo(stamped string) string {
	if stamped != "dev" && stamped != "" {
		return stamped
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

const usage = `boxer — run agent commands in a sandbox per worktree

See what is here
  boxer ls [-A] [--pr] [--resources]   sandboxes, their backend, branch, git state and URLs (-A: every backend)
  boxer backends [NAME] [--probe]      which backends are installed and answering; --probe runs a real sandbox
  boxer integrations [add NAME]        harnesses, orchestrators and tools, and whether boxer is wired into each
                                       add: <harness>, skill (npx skills), plugin (npx plugins), git,
                                       conductor, paradev, codex-app
  boxer url [PORT] | boxer open [PORT] where this worktree's server is, by name when [urls] gives it one
  boxer url --all | boxer open --all  every running sandbox's servers

Manage sandboxes
  boxer stop|rm [NAME...] [--all|--gone|--stopped] [-i] [-y]   stop or remove; -i to choose
  boxer rm --volumes ...           also delete the named volumes rm otherwise keeps

Run and configure
  boxer init [--print]             write a boxer.toml for this project: image, setup, registries
  boxer up [--recreate|--rebuild|--detach]   create and start the sandbox for this scope (--detach: in the background)
  boxer run -c '<shell>'           run a shell line in the sandbox
  boxer run -- <prog> [args]       run a program in the sandbox
  boxer down [--volumes | --all | --scope NAME]  delete this scope's sandbox (--volumes: and its volumes), every one, or one by name
  boxer status                     this scope's sandbox; exit 0 running, 3 stopped, 4 absent
  boxer restart                    stop and relaunch the start services, then wait for ready
  boxer gc [--all] [--dry-run]     delete sandboxes whose worktree is gone and stale packs; stop idle
                                   sandboxes (idle_action = "delete" deletes them)
  boxer doctor                     explain the resolved configuration and state
  boxer trust [--show | --repo]    approve this worktree's boxer.toml and devcontainer.json keys that
                                   reach the host; --show lists them without approving
  boxer brief [--json]             the agent brief for this checkout: mount, mode, intercept, tasks
  boxer tasks [--json]             the command lines this repository declares in [tasks]
  boxer run --task <name>          run one of them in the sandbox
  boxer verify [--with <branch>] [commit]   run the verify (or test) task on the commit alone, in a new
                                   worktree and sandbox, and keep a receipt; --json, --markdown
  boxer restore [--all] | restore <id>  list the copies boxer kept of uncommitted work, or put one back
  boxer run --junit a.xml[,b.xml]  summarise the JUnit reports the command wrote
  boxer fork [--prepare] [--count N]  branch this sandbox into copy-on-write children that
                                   share this worktree, warm, without booting
  boxer fork ls|rm <name>|--all    list them, reclaim them
  boxer pack save|ls|use|rm <name>  keep a prepared sandbox as a named artifact and start from it
  boxer capsule new [-o PATH]      write a replayable manifest of the last run in this scope
  boxer capsule inspect|replay <path>  read one, or run it again and say whether it reproduced
  boxer logs [--scope NAME] [-n N] [--json]  read the event log ([telemetry] sink = "file")
  boxer watch [-A] [--json]        stream sandbox state changes as they happen (-A: every backend)
  boxer shim install [dir]         write PATH shims for the intercept list
  boxer hook <harness>             harness hook entry point (reads JSON on stdin); harnesses are the
                                   install names: claude-code, codex, copilot, dsh, gemini-cli, grok, kimi, opencode, pi
  boxer mcp [--harness NAME]       MCP server exposing boxer_run and boxer_status ([harness.NAME] overrides)
  boxer package plugin|skills|<harness>|all  render the Agent Plugins package (dist/boxer), the
                                   published skill and its .well-known index (under the current
                                   directory, not --out), one client's view, or all
  boxer install <harness>|all      write project-level hooks/tool/instruction into this repo
  boxer uninstall <harness>|all|git|conductor|paradev|codex-app [--user]   remove what install wrote, and only that
                                   (the layer orchestrators like T3 Code and Paperclip also load)
  boxer install git                post-checkout hook: boxer up --detach in every new worktree (not in all)
  boxer install conductor          .conductor/settings.toml: harness shims + a setup script that warms the sandbox
  boxer install paradev|codex-app  the file that has it run boxer up in a new worktree and boxer down before deleting it
  boxer install copilot --user     ~/.copilot hooks, skill and MCP entry (Copilot has no project layer)
  boxer install <harness> --user   write ~/.claude/settings.json or ~/.codex/config.toml hooks
                                   (the files Paperclip seeds its managed harness homes from)
  boxer shell <harness> [-e K=V] [-- args]   run the harness itself inside the sandbox (integration = inside)
                                   harnesses: claude, codex, copilot, fx, gemini, grok, kimi, opencode, pi
                                   bundles/installs: claude-code, codex, gemini-cli, opencode, grok, pi, kimi, dsh
  boxer acp <harness> [-e K=V]               run the harness's ACP server inside the sandbox, stdio piped
  boxer shim install --harness a,b [dir]     PATH shims named after harness binaries → boxer shell
  boxer shim install --shell [dir]           boxer-bash: a shell that runs in the sandbox (OpenHands shell_path)
  boxer version

Identity flags accepted by up/run/down/status/restart/doctor/brief/tasks/fork/pack: --harness NAME --session ID --agent ID
  boxer completion bash|zsh|fish      shell completion

--json prints one JSON document on ls, status, down, gc, doctor, brief, tasks, logs, backends,
integrations, stop, rm, restore, pack ls, fork and capsule inspect; watch --json prints one per line.
Output adapts to who is reading: colour and prompts at a terminal, plain text for an agent or a pipe.
BOXER_OUTPUT=json|text|human overrides it; NO_COLOR turns colour off; BOXER_AGENT=1 marks an agent.
Install targets: claude-code codex copilot gemini-cli grok kimi dsh opencode pi
`

func main() {
	// Never resolve a program through boxer's own shims: a shim runs `boxer run`, so a boxer that
	// resolved one would call into itself, and the inner call waits for the sandbox the outer one
	// is already holding. This has to happen before anything is spawned, which means here.
	launchedPATH = os.Getenv("PATH")
	hook.LaunchedPATH = launchedPATH
	if p := shim.SanitizePath(launchedPATH); p != launchedPATH {
		_ = os.Setenv("PATH", p)
	}
	// Only the command sweeps: the library never re-executes its host program.
	box.ReclaimAllowed = true
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	// BOXER_TRACE turns the file sink on before any configuration is resolved; box.Resolve
	// reconfigures from the repository's [telemetry] table as soon as it has one.
	obs.Configure(obs.Config{})
	// Most commands read BOXER_OUTPUT only through emit, which knows "json" and nothing else, so a
	// misspelt value is named here, once, for every command.
	cli.Detect(stdout, os.Getenv)
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "boxer", version())
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "hook":
		if len(rest) != 1 {
			fmt.Fprintln(stderr, "usage: boxer hook <harness>")
			return 2
		}
		return hook.Run(rest[0], stdin, stdout, stderr, box.Resolve)
	case "githook":
		return githookCmd(rest, stdin, stdout, stderr)
	case "mcp":
		fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
		harness := fs.String("harness", "", "harness name for [harness.<name>] overrides")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		s := &mcp.Server{Harness: *harness, Resolve: box.Resolve, Version: version()}
		if err := s.Serve(stdin, stdout); err != nil {
			fmt.Fprintln(stderr, "boxer mcp:", err)
			return 1
		}
		return 0
	case "shim":
		return shimCmd(rest, stdout, stderr)
	case "package":
		return packageCmd(rest, stdout, stderr)
	case "init":
		return initCmd(rest, stdout, stderr)
	case "install":
		return installCmd(rest, stdout, stderr)
	case "uninstall":
		return uninstallCmd(rest, stdout, stderr)
	case "stop", "rm":
		return stopRmCmd(args[0], args[1:], stdin, stdout, stderr)
	case "backends":
		return backendsCmd(args[1:], stdout, stderr)
	case "integrations", "harnesses":
		return integrationsCmd(args[1:], stdin, stdout, stderr)
	case "completion":
		return completionCmd(args[1:], stdout, stderr)
	case "url", "open":
		if len(args) > 1 && args[1] == "--all" {
			return urlAllCmd(args[0] == "open", args[2:], stdout, stderr)
		}
		e, err := box.Resolve("", "", scope.Identity{})
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return urlCmd(args[0] == "open", e, args[1:], stdout, stderr)
	case "ls":
		return lsCmd(rest, stdout, stderr)
	case "gc":
		return gcCmd(rest, stdout, stderr)
	case "fork":
		return forkCmd(rest, stdout, stderr)
	case "trust":
		return trustCmd(rest, stdout, stderr)
	case "verify":
		return verifyCmd(rest, stdout, stderr)
	case "restore":
		return restoreCmd(rest, stdout, stderr)
	case "pack":
		return packCmd(rest, stdout, stderr)
	case "capsule":
		return capsuleCmd(rest, stdin, stdout, stderr)
	case "logs":
		return logsCmd(rest, stdout, stderr)
	case "watch":
		return watchCmd(rest, stdout, stderr)
	case "up", "run", "down", "status", "doctor", "brief", "tasks", "restart":
		return scoped(cmd, rest, stdin, stdout, stderr)
	case "shell", "acp":
		return insideCmd(cmd, rest, stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "boxer: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
}

// shimMayRunOnHost reports whether a shim's call may follow the repository's "do not sandbox"
// setting. A shim does not know which harness ran it, so the setting must hold for every harness:
// a `[harness.kimi] enforcement = "shim"` under a top-level `enforcement = "hook"` means Kimi's
// hook lets commands through to the shim, and the shim running them on the host would be a hole.
func shimMayRunOnHost(cfg config.Config) bool {
	for name := range cfg.Harness {
		h := cfg.ForHarness(name)
		if h.Mode != "off" && (h.Enforcement == "shim" || h.Enforcement == "both") {
			return false
		}
	}
	return true
}

// identity parses the flags shared by scope-bound commands.
func identity(name string, args []string) (*flag.FlagSet, *string, *scope.Identity) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	harness := fs.String("harness", os.Getenv("BOXER_HARNESS"), "harness name")
	id := &scope.Identity{}
	fs.StringVar(&id.SessionID, "session", os.Getenv("BOXER_SESSION_ID"), "session id")
	fs.StringVar(&id.AgentID, "agent", os.Getenv("BOXER_AGENT_ID"), "agent id")
	return fs, harness, id
}

// scopedFlags are the flags each scope-bound command reads, beyond the identity flags.
var scopedFlags = map[string][]string{
	"up":      {"recreate", "rebuild", "detach", "json"},
	"run":     {"scope", "c", "tty", "task", "junit", "fail-on-test-failures", "json"},
	"down":    {"all", "scope", "volumes", "json"},
	"status":  {"scope", "json"},
	"doctor":  {"json"},
	"brief":   {"json"},
	"tasks":   {"json"},
	"restart": {},
}

func scoped(cmd string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs, harness, id := identity(cmd, args)
	recreate := fs.Bool("recreate", false, "delete and recreate the sandbox (up)")
	rebuild := fs.Bool("rebuild", false, "recreate the sandbox and rebuild its environment, ignoring the cached pack (up)")
	detach := fs.Bool("detach", false, "start the sandbox in a background boxer and return at once (up)")
	all := fs.Bool("all", false, "every boxer sandbox (down)")
	volumes := fs.Bool("volumes", false, "also delete this scope's named volumes, even when its sandbox is already gone (down)")
	scopeName := fs.String("scope", "", "sandbox name, from boxer ls (run, down, status): act on it without resolving a worktree")
	shellLine := fs.String("c", "", "shell command line to run with sh -c (run)")
	// A harness that replaces its terminal's shell with boxer-bash drives it over pipes, not a
	// terminal, so the automatic detection below says "no TTY" and bash starts non-interactive: it
	// prints no prompt, and a harness that delimits command output by the prompt (OpenHands does)
	// sees nothing and waits forever. Such a caller asks for a terminal explicitly.
	forceTTY := fs.Bool("tty", false, "allocate a terminal in the guest even when stdin is not one (run)")
	taskName := fs.String("task", "", "name of a [tasks] entry in boxer.toml to run (run)")
	junitPaths := fs.String("junit", "", "comma-separated JUnit XML paths, relative to the worktree, to summarise after the command (run)")
	failOnTests := fs.Bool("fail-on-test-failures", false, "exit 1 when the command passed but a test in the JUnit report did not (run)")
	asJSON := fs.Bool("json", false, "print JSON (up, run, down, status, doctor, brief, tasks)")
	fs.SetOutput(stderr)
	// Every scope-bound command shares this flag set, so the default usage listed every flag of
	// every one of them after a `run -c` with nothing to run. Only this command's are shown.
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage of boxer %s:\n", cmd)
		for _, name := range append(slices.Clone(scopedFlags[cmd]), "harness", "session", "agent") {
			if f := fs.Lookup(name); f != nil {
				fmt.Fprintf(stderr, "  -%s\t%s\n", f.Name, f.Usage)
			}
		}
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// The flags are registered once for every scope-bound command, so a flag one command does not
	// use would otherwise parse and be ignored: `restart --scope <child>` exited 0 having
	// restarted this worktree's services instead.
	var stray []string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "harness", "session", "agent":
		default:
			if !slices.Contains(scopedFlags[cmd], f.Name) {
				stray = append(stray, "--"+f.Name)
			}
		}
	})
	if len(stray) > 0 {
		fmt.Fprintf(stderr, "boxer: boxer %s does not take %s\nboxer: fix: boxer %s -h\n", cmd, strings.Join(stray, ", "), cmd)
		return 2
	}
	// Only run takes words after its flags. `boxer down swift-crab` deleted this worktree's
	// sandbox, not swift-crab, and exited 0.
	if cmd != "run" && fs.NArg() > 0 {
		fix := "boxer " + cmd + " -h"
		if slices.Contains(scopedFlags[cmd], "scope") {
			fix = "boxer " + cmd + " --scope " + fs.Arg(0)
		}
		fmt.Fprintf(stderr, "boxer: boxer %s takes no arguments (got %q); it acts on this worktree's sandbox\nboxer: fix: %s\n", cmd, fs.Arg(0), fix)
		return 2
	}
	if cmd == "down" && *volumes && (*all || *scopeName != "") {
		fmt.Fprintln(stderr, "boxer: down --volumes is for this worktree's sandbox; other sandboxes' volumes go with `boxer rm --volumes NAME`")
		fmt.Fprintln(stderr, "boxer: fix: boxer down --volumes")
		return 2
	}
	// A sandbox can be taken down by name, from anywhere: a dashboard built on `ls --json` has
	// machine names, not worktrees, and the worktree may be gone.
	if cmd == "down" && *scopeName != "" {
		hostVM := vm.Host(hostBackend())
		refuse := func(err error) int {
			err = backendRefusal(hostVM, err)
			emit(stdout, errorRow(err), *asJSON)
			fmt.Fprintln(stderr, err)
			return 1
		}
		resolved, err := box.ResolveName(hostVM, *scopeName)
		if err != nil {
			return refuse(err)
		}
		*scopeName = resolved
		if owned, err := vm.OwnsName(hostVM, *scopeName); err != nil {
			return refuse(err)
		} else if !owned {
			return refuse(&box.Error{Reason: vm.NotOwned(hostVM, *scopeName).Error(),
				Cause: "NO_SUCH_SCOPE", Fix: "boxer ls"})
		}
		if err := hostVM.Delete(*scopeName); err != nil {
			return refuse(err)
		}
		// The same as every other way a sandbox is deleted: its run record, stamps, lock,
		// branchable mark and routes go with it.
		vm.ForgetOwned(hostVM, *scopeName)
		box.ForgetScope(*scopeName, hostVM.Name())
		if !emit(stdout, []downJSON{{Scope: *scopeName, Removed: true}}, *asJSON) {
			fmt.Fprintf(stdout, "boxer: %s removed\n", *scopeName)
		}
		return 0
	}
	e, err := box.Resolve("", *harness, *id)
	// A fork child has no worktree of its own to resolve from — it is a branch of this one — so
	// `run` and `status` take it by name, the way `down` already did.
	if *scopeName != "" && (cmd == "run" || cmd == "status") {
		if err != nil {
			emit(stdout, errorRow(err), *asJSON)
			fmt.Fprintln(stderr, err)
			return 1
		}
		if e, err = e.At(*scopeName); err != nil {
			emit(stdout, errorRow(err), *asJSON)
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	if cmd == "doctor" {
		r := collectDoctor(e, err)
		if emit(stdout, r, *asJSON) {
			return r.exit()
		}
		return printDoctor(r, stdout)
	}
	// A PATH shim is on the PATH everywhere, and outside any repository there is no sandbox to
	// send its program to: `npm` in ~ ran into "not inside a git repository" and exit 1. It runs
	// as if there were no shim. Only for that case; a broken configuration still refuses.
	var berr *box.Error
	if err != nil && cmd == "run" && os.Getenv("BOXER_SHIM") == "1" && errors.As(err, &berr) && berr.Cause == "NO_REPOSITORY" && fs.NArg() > 0 {
		_ = os.Unsetenv("BOXER_SHIM")
		return hostRun(fs.Args(), stdin, stdout, stderr)
	}
	if err != nil {
		emit(stdout, errorRow(err), *asJSON)
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch cmd {
	case "brief":
		return briefCmd(e, *asJSON, stdout)
	case "tasks":
		emitTasks(e, *asJSON, stdout)
		return 0
	case "status":
		return statusCmd(e, *asJSON, stdout, stderr)
	case "restart":
		if err := e.RestartServices(); err != nil {
			fmt.Fprintln(stderr, err)
			return failCode(err) // 130 or 143 when interrupted, as up
		}
		fmt.Fprintf(stdout, "boxer: %s restarted %s\n", e.Scope.Names(), plural(len(e.Cfg.Start), "service", "services"))
		return 0
	case "up":
		for _, w := range e.Warnings {
			fmt.Fprintln(stderr, "boxer: warning:", w)
		}
		if *detach {
			if err := e.UpDetached(); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			fmt.Fprintf(stdout, "boxer: %s starting in the background\n", e.Scope.Names())
			return 0
		}
		if *rebuild {
			// The pack is a cache of `setup`, and a cache you cannot drop is a liability: a build
			// that depends on something outside the setup list (a base image tag that moved, a
			// dependency resolved at install time) needs a way to start again.
			if n, err := e.DropEnvPack(); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			} else if n != "" {
				fmt.Fprintf(stdout, "boxer: dropped the cached environment %s\n", filepath.Base(n))
			}
		}
		e.RetryFailedSetup()
		created, err := e.Ensure(true, *recreate || *rebuild)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return failCode(err)
		}
		img, why := e.Image()
		state := "running"
		if created {
			state = "created and running"
		}
		fmt.Fprintf(stdout, "boxer: %s %s (%s) image %s [%s] mounted %s -> %s\n", e.Scope.Names(), state, e.Scope.Isolation, img, why, e.Scope.Root, e.MountAt())
		return 0
	case "down":
		if *all {
			return downAll(e.VM, *asJSON, stdout, stderr)
		}
		_, existed, err := e.Exists()
		// After a change of `backend`, "had no sandbox" on the new one said nothing of the old
		// one, still running; status and up warn of it, and so does down.
		if prev := e.LeftOn(); err == nil && !existed && prev != "" {
			fmt.Fprintf(stderr, "boxer: warning: this worktree's sandbox on %s is still there; remove it with: BOXER_BACKEND=%s boxer down\n", prev, prev)
		}
		if err == nil {
			err = e.Down()
		}
		if err != nil {
			err = e.BackendError(err)
			emit(stdout, errorRow(err), *asJSON)
			fmt.Fprintln(stderr, err)
			return 1
		}
		// Volumes outlive the sandbox on purpose, so they are also reachable once it is gone:
		// `rm --volumes` needs a sandbox to name, and gc waits for the worktree to go.
		vols := 0
		if *volumes {
			// Counted first, so a down with no sandbox left still says it deleted something.
			ents, _ := os.ReadDir(filepath.Join(box.VolumeDir(), e.Scope.Key))
			for _, ent := range ents {
				if ent.IsDir() {
					vols++
				}
			}
			if err := box.RemoveVolumes(e.Scope.Key); err != nil {
				emit(stdout, errorRow(err), *asJSON)
				fmt.Fprintf(stderr, "boxer: down: volumes: %v\n", err)
				return 1
			}
		}
		row := downJSON{Scope: e.Scope.Key, Removed: existed}
		if *volumes {
			row.VolumesRemoved = &vols
		}
		if emit(stdout, row, *asJSON) {
			return 0
		}
		said := "removed"
		if !existed {
			said = "had no sandbox"
		}
		if vols > 0 {
			said += "; deleted " + plural(vols, "volume", "volumes")
		}
		fmt.Fprintf(stdout, "boxer: %s %s\n", e.Scope.Names(), said)
		return 0
	case "run":
		if e.HeldBack != "" {
			fmt.Fprintln(stderr, "boxer: warning:", e.HeldBack)
		}
		argv := fs.Args()
		var chosen config.Task
		if *taskName != "" {
			t, err := task(e, *taskName)
			if err != nil {
				emit(stdout, errorRow(err), *asJSON)
				fmt.Fprintln(stderr, err)
				return 1
			}
			if len(argv) > 0 || *shellLine != "" {
				fmt.Fprintln(stderr, "boxer run: --task names the whole command; do not add -c or arguments")
				return 2
			}
			chosen = t
			argv = taskArgv(t)
		}
		if *shellLine != "" {
			if len(argv) > 0 {
				fmt.Fprintln(stderr, "boxer run: use either -c '<shell>' or -- <prog> [args], not both")
				return 2
			}
			argv = []string{"sh", "-c", *shellLine}
		}
		if len(argv) == 0 {
			fmt.Fprintln(stderr, "usage: boxer run -c '<shell>' | boxer run -- <prog> [args]")
			return 2
		}
		if vm.Inside() {
			return hostRun(argv, stdin, stdout, stderr) // already in the guest; run directly
		}
		// A shim calls `boxer run` for every intercepted program, whatever the repository says.
		// When the repository has sandboxing off, or only watching (audit), or enforced by hooks
		// alone, the shim must not sandbox anything: it runs the program, which the shim has
		// already taken itself off PATH to find.
		if os.Getenv("BOXER_SHIM") == "1" && shimMayRunOnHost(e.Cfg) {
			_ = os.Unsetenv("BOXER_SHIM") // the program it runs must not inherit it
			switch {
			case e.Cfg.Mode == "off" || e.Cfg.Enforcement == "hook":
				return hostRun(argv, stdin, stdout, stderr)
			case e.Cfg.Enforcement == "audit":
				fmt.Fprintf(stderr, "boxer: audit: would run in the sandbox: %s\n", strings.Join(argv, " "))
				return hostRun(argv, stdin, stdout, stderr)
			}
		}
		tty := *forceTTY || (cli.IsTerminal(os.Stdin) && cli.IsTerminal(os.Stdout))
		if *forceTTY {
			// A caller that asked for a terminal explicitly is driving this shell, and it may write
			// to it before the guest exists. Capture that input rather than let the guest terminal
			// discard it when it opens.
			stdin = readEarly(stdin)
		}
		timeout := time.Duration(0)
		if chosen.Timeout != "" {
			timeout, _ = time.ParseDuration(chosen.Timeout) // validated at load
		}
		started := time.Now()
		code, err := e.Run(argv, box.RunOpts{Stdin: stdin, Stdout: stdout, Stderr: stderr, TTY: tty, Timeout: timeout, Task: *taskName})
		if err != nil {
			if fallback := (*box.HostFallback)(nil); errors.As(err, &fallback) { // passthrough policy: run on the host
				fmt.Fprintln(stderr, err)
				return hostRun(argv, stdin, stdout, stderr)
			}
			fmt.Fprintln(stderr, err)
			// The error is the backend's, not the command's, so its status is not the command's
			// either: podman's 125 for a refused exec would read as a command that exited 125.
			// Refused or failed is 1, as the exit-code table says.
			return failCode(err)
		}
		return e.WithTestResults(chosen, *junitPaths, *failOnTests, started, code, stderr)
	}
	return 2
}

// backendRefusal presents an error from a backend acting outside any one worktree as a refusal: a
// boxer refusal stays as it is, and anything else is the backend not answering.
func backendRefusal(b vm.Backend, err error) error {
	var be *box.Error
	if errors.As(err, &be) {
		return err
	}
	return box.Unavailable(b, err)
}

// failCode is the exit status of a command that failed with err: 1, or 128 plus the signal when
// boxer was interrupted, as a shell reports it.
func failCode(err error) int {
	var intr *vm.Interrupted
	if errors.As(err, &intr) {
		return 128 + int(intr.Signal)
	}
	return 1
}

func hostRun(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := exec.Command(argv[0], argv[1:]...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	if err := c.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			// Ended by a signal: the shell convention, 128 plus its number, rather than -1 (255).
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			return ee.ExitCode()
		}
		fmt.Fprintln(stderr, err)
		return 127
	}
	return 0
}

// emit writes v as one indented JSON document when asJSON is set and reports whether it did;
// callers print the human form otherwise. Every --json command goes through here.
func emit(w io.Writer, v any, asJSON bool) bool {
	// BOXER_OUTPUT=json makes every command that has a JSON form use it, for a caller that cannot
	// add --json to each invocation — an agent's shell, a wrapper script.
	if !asJSON && !strings.EqualFold(os.Getenv("BOXER_OUTPUT"), "json") {
		return false
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintln(w, "null")
	}
	return true
}

// machineJSON is one boxer sandbox as `ls`, `gc`, `status` and `doctor` report it.
type machineJSON struct {
	Scope string `json:"scope"`
	// Name is the same sandbox said out loud — "swift-crab" for sb-7e1852e4a3c3. It is derived
	// from the key, so it costs nothing to carry and nothing has to agree on it.
	Name        string  `json:"name"`
	State       string  `json:"state"`
	Isolation   string  `json:"isolation"`
	Worktree    string  `json:"worktree"`
	Integration string  `json:"integration"`
	Image       string  `json:"image"`
	CreatedAt   int64   `json:"created_at"`
	LastUsed    *string `json:"last_used"`
	// Who the sandbox belongs to, when the harness said: a listing that can name the session is
	// the difference between a list of hashes and something a person can act on.
	Harness string `json:"harness,omitempty"`
	Session string `json:"session,omitempty"`
	Agent   string `json:"agent,omitempty"`
	// What it costs, when asked for: allocation, real use, and disk. Measuring means running `ps`
	// and walking a directory per machine, so a plain listing does not pay for it.
	Resources *box.Resources `json:"resources,omitempty"`
	// URLs are the stable names its ports are reachable at, when [urls] is on.
	URLs map[string]string `json:"urls,omitempty"`
}

// withResources measures one machine. Failure to measure is reported in the row rather than as an
// error, because a listing that dies over a resource number is worse than one that is honest
// about what it could not read.
// attachment names who a sandbox belongs to, for the human listing: the harness and the short form
// of the session, or the isolation when nothing said.
func attachment(m machineJSON) string {
	if m.Harness == "" {
		return m.Isolation
	}
	if m.Session == "" {
		return m.Harness
	}
	id := m.Session
	if len(id) > 6 {
		id = id[:6]
	}
	return m.Harness + "/" + id
}

// dataDir locates a machine's disk, or reports that it cannot be located. A backend with no
// notion of a per-machine directory is indistinguishable here from one whose lookup failed, and
// both mean the same thing to every caller: the size is unmeasured, which is not the same as zero.
// hostBackend is the backend this repository selects, for commands that sweep the whole host and
// so have no Env of their own. Outside a repository it returns "", and vm.Host falls back to the
// environment — which is the case `boxer gc` most often runs in.
func hostBackend() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return box.HostBackend(cwd)
}

func dataDir(client vm.Backend, name string) (string, error) {
	r, ok := client.(vm.DiskReporter)
	if !ok {
		return "", vm.Unsupported(client, "measure a machine's disk", "sizes are reported as unmeasured")
	}
	return r.DataDir(name)
}

func withResources(client vm.Backend, m vm.Machine, row machineJSON) machineJSON {
	dir, err := dataDir(client, m.Name)
	if err != nil {
		dir = ""
	}
	r := box.MachineResources(m, dir)
	if err != nil {
		r.MeasuredAll = false
	}
	row.Resources = &r
	return row
}

func machineRow(m vm.Machine) machineJSON {
	return machineJSON{
		Scope: m.Name, Name: scope.Slug(m.Name), State: m.State, Image: m.Image, CreatedAt: m.CreatedAt,
		Isolation: m.Labels["boxer.isolation"], Worktree: m.Labels["boxer.root"], Integration: m.Labels["boxer.integration"],
		Harness: m.Labels["boxer.harness"], Session: m.Labels["boxer.session"], Agent: m.Labels["boxer.agent"],
		LastUsed: lastUsedJSON(m.Name), URLs: box.MachineURLs(m),
	}
}

func lastUsedJSON(name string) *string {
	t := box.LastUsed(name)
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

type downJSON struct {
	Scope   string `json:"scope"`
	Removed bool   `json:"removed"`
	// VolumesRemoved is how many named volumes `down --volumes` deleted, which it does whether or
	// not there was a sandbox. Present whenever --volumes was given, 0 included, so a caller can
	// tell "deleted none" from "was not asked to".
	VolumesRemoved *int   `json:"volumes_removed,omitempty"`
	Error          string `json:"error,omitempty"`
}

type statusJSON struct {
	Scope string `json:"scope"`
	// Name is the scope key said out loud, the same one `ls` prints.
	Name        string            `json:"name"`
	Isolation   string            `json:"isolation"`
	Worktree    string            `json:"worktree"`
	MountAt     string            `json:"mount_at"`
	Exists      bool              `json:"exists"`
	State       string            `json:"state"`
	Image       string            `json:"image"`
	ImageReason string            `json:"image_reason"`
	Labels      map[string]string `json:"labels"`
	LastUsed    *string           `json:"last_used"`
	// Events is the tail of this scope's event log when telemetry writes one; a dashboard reads
	// status and wants the last few things that happened without a second command.
	Events []obs.Event `json:"events,omitempty"`
	// Resources is what this sandbox costs, measured when it exists. One sandbox is cheap to
	// measure, so unlike `ls` this does not need asking for.
	Resources *box.Resources `json:"resources,omitempty"`
	// Ports maps a guest port to the host port it was given, which is the only way to find an
	// automatically allocated one.
	Ports map[string]string `json:"ports,omitempty"`
	// URLs maps a guest port to its stable name, when [urls] is enabled: use this, not the host
	// port, which differs in every worktree.
	URLs map[string]string `json:"urls,omitempty"`
	// LastRun is what the last command in this scope did, when one has been recorded. It is what
	// `boxer capsule new` would capture.
	LastRun *box.RunRecord `json:"last_run,omitempty"`
	// Drift names the create-time settings boxer.toml has changed since the sandbox was made;
	// they take effect only with `boxer up --recreate`.
	Drift []string `json:"drift,omitempty"`
}

// Exit codes of `boxer status`.
const (
	exitStopped = 3
	exitAbsent  = 4
)

// sortedMapKeys keeps printed output stable, because a map is not.
func sortedMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func statusCmd(e *box.Env, asJSON bool, stdout, stderr io.Writer) int {
	m, ok, err := e.Exists()
	if err != nil {
		err = e.BackendError(err)
		emit(stdout, errorRow(err), asJSON)
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, q := range hook.QuietHarnesses(e) {
		name, _, _ := strings.Cut(q, " ")
		fmt.Fprintf(stderr, "boxer: warning: %s\nboxer: fix: %s\n", q, hook.QuietFix(name))
	}
	img, why := e.Image()
	s := statusJSON{
		Scope: e.Scope.Key, Name: e.Scope.Slug(), Isolation: e.Scope.Isolation, Worktree: e.Scope.Root, MountAt: e.MountAt(),
		Exists: ok, State: "absent", Image: img, ImageReason: why, Labels: map[string]string{}, LastUsed: lastUsedJSON(e.Scope.Key),
	}
	s.Events, _ = obs.Read(obs.Current().Path, e.Scope.Key, 5)
	if rec, found := box.ReadRunRecord(e.Scope.Key); found {
		s.LastRun = &rec
	}
	code := exitAbsent
	if prev := e.LeftOn(); !ok && prev != "" {
		// up and run say so; status said only "absent", with the old sandbox still running.
		fmt.Fprintf(stderr, "boxer: warning: this worktree's sandbox on %s is still there; remove it with: BOXER_BACKEND=%s boxer down\n", prev, prev)
	}
	if ok {
		s.State, s.Image, s.ImageReason, s.Labels = m.State, box.BuiltTag(m.Image), "machine", m.Labels
		// One sandbox, so measuring is cheap enough to do unasked: this is the command someone
		// runs when they want to know about *this* worktree, and its cost is part of that.
		dir, derr := dataDir(vm.Host(hostBackend()), m.Name)
		if derr != nil {
			dir = ""
		}
		r := box.MachineResources(m, dir)
		if derr != nil {
			r.MeasuredAll = false
		}
		s.Resources = &r
		s.Ports = box.PortsOf(m)
		s.URLs = e.URLs(m)
		if s.Drift = e.Drift(m); len(s.Drift) > 0 {
			fmt.Fprintln(stderr, box.DriftWarning(s.Drift))
		}
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		code = exitStopped
		if m.Running() {
			code = 0
		}
	}
	if emit(stdout, s, asJSON) {
		return code
	}
	if !ok {
		fmt.Fprintf(stdout, "boxer: %s (%s) absent (image would be %s: %s)\n", s.Name, s.Scope, img, why)
	} else {
		fmt.Fprintf(stdout, "boxer: %s (%s) %s, image %s, mounted %s -> %s\n", s.Name, s.Scope, s.State, s.Image, s.Worktree, s.MountAt)
		// Where the forwarded ports actually landed: with `auto` this is the only way to know.
		for _, guest := range sortedMapKeys(s.Ports) {
			fmt.Fprintf(stdout, "  port:      guest %s -> %s\n", guest, box.PortURL(m, e.Cfg.Network.Ports, guest, s.Ports[guest]))
		}
		for _, guest := range sortedMapKeys(s.URLs) {
			fmt.Fprintf(stdout, "  url:       guest %s -> %s\n", guest, s.URLs[guest])
		}
	}
	return code
}

func isShim(path string) bool {
	b, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(b), "boxer shim")
}

// gcJSON is one `gc` decision: Deleted is false under --dry-run or when Error is set.
type gcJSON struct {
	machineJSON
	Pack    string `json:"pack,omitempty"`    // set for pack rows; machine fields are then empty
	Volumes string `json:"volumes,omitempty"` // set for volume rows: the scope whose volumes these are
	Stopped bool   `json:"stopped"`           // idle_action = "stop" stopped it rather than deleting it; false under --dry-run, as the reference says
	stop    bool   // a stop row, dry or not; not counted as reclaimed
	Bytes   int64  `json:"bytes,omitempty"`
	Reason  string `json:"reason"`
	Deleted bool   `json:"deleted"`
	Error   string `json:"error,omitempty"`

	// Leftover is set for a smolvm pack machine or boot process that outlived its machine.
	Leftover string `json:"leftover,omitempty"`
	// Tag is set for a build tag no sandbox and no worktree is left to use, or a cached image_setup.
	Tag string `json:"tag,omitempty"`
	// Setups is how many kept results of setup went.
	Setups int `json:"setups,omitempty"`
}

func gcCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "print what would be deleted")
	all := fs.Bool("all", false, "ignore idle_timeout: reclaim every sandbox whose worktree is gone, every stopped sandbox, and every unreferenced pack (named packs are kept)")
	asJSON := fs.Bool("json", false, "print a JSON array of decisions")
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	client := vm.Host(hostBackend())
	// Drop marks for machines that are gone before deciding what to reclaim, so a backend that
	// keeps its ownership record on the host does not accumulate one entry per deleted sandbox.
	vm.PruneOwned(client)
	ms, err := vm.Owned(client)
	if err != nil {
		fmt.Fprintln(stderr, backendRefusal(client, err))
		return 1
	}
	// The configuration visible here sets the pack rules and is the fallback for a sandbox whose
	// own repository cannot be read. "never" disables the idle rule. Both are the approved
	// configuration: packs are shared by every repository on the host, and a guest that wrote
	// packs_keep_last = 1 into its boxer.toml deleted theirs.
	wt, repo := cwdRoot()
	cfg, err := trustedForGC(wt, repo)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	idleOf := func(c config.Config) time.Duration {
		d, _ := time.ParseDuration(c.IdleTimeout) // validated at load; "never" and "" parse to 0
		return d
	}
	// For sandboxes, --all turns the idle rule off rather than making everything idle: a running
	// sandbox is in use, and only a stopped one is taken below. Packs are aged separately.
	var idle time.Duration
	if !*all {
		idle = idleOf(cfg)
	}
	// Each sandbox is judged by its own repository's idle_timeout and idle_action. The sweep a
	// command starts runs with that command's configuration, and one repository's
	// idle_action = "delete" used to delete every other repository's sandboxes on the host.
	policies := map[string]config.Config{}
	policyOf := func(m vm.Machine) (time.Duration, string) {
		root := m.Labels["boxer.root"]
		c, seen := policies[root]
		if !seen {
			c = cfg
			if w, r := rootsOf(root); root != "" && w != "" {
				own, err := trustedForGC(w, r)
				if err != nil {
					// Its own rules cannot be read, and this directory's are not its rules:
					// no idle rule at all, rather than another repository's.
					own = cfg
					own.IdleTimeout = "never"
				}
				c = own
			}
			policies[root] = c
		}
		if *all {
			return 0, c.IdleAction
		}
		return idleOf(c), c.IdleAction
	}
	// A fork child in use keeps its parent: deleting or stopping the parent takes its children
	// with it, and a child's own stamp is what says it is in use.
	children := map[string][]string{}
	for _, m := range ms {
		if p := box.ParentOf(m.Name); p != "" {
			children[p] = append(children[p], m.Name)
		}
	}
	unused := func(name string, d time.Duration) bool {
		if !idleSince(name, d) {
			return false
		}
		for _, c := range children[name] {
			if last := box.LastUsed(c); !last.IsZero() && time.Since(last) <= d {
				return false
			}
		}
		return true
	}
	code := 0
	rows := []gcJSON{}
	live := map[string]bool{}
	for _, m := range ms {
		live[m.Name] = true
	}
	for _, m := range ms {
		root := m.Labels["boxer.root"]
		reason, stop := "", false
		idle, action := policyOf(m)
		missing, reclaim := false, false
		if root != "" {
			missing, reclaim = box.WorktreeMissing(m.Name, root)
		}
		if parent := box.ParentOf(m.Name); parent != "" && !live[parent] {
			// A fork child outlives its parent only by accident: nothing addresses it, and it
			// costs what a sandbox costs.
			reason = "fork of " + parent + ", which is gone"
		} else if missing && reclaim {
			reason = fmt.Sprintf("worktree %s is gone", root)
		} else if missing && m.State == "running" {
			reason, stop = fmt.Sprintf("worktree %s is missing, and so may be the drive it is on; deleted after a week", root), true
		} else if unused(m.Name, idle) {
			reason = fmt.Sprintf("idle since %s (idle_timeout %s)", box.LastUsed(m.Name).Format(time.RFC3339), idle)
			// Its worktree still exists, so someone may come back to it. Stopping frees the
			// memory and keeps what the sandbox holds; an already stopped one has nothing left
			// to give back but its disk, which --all and min_free_gb deal with.
			if action == "stop" {
				if m.State != "running" {
					continue
				}
				reason, stop = reason+", idle_action stop", true
			}
		} else if *all && m.State != "running" {
			reason = "not running (--all)"
		}
		if reason == "" {
			continue
		}
		row := gcJSON{machineJSON: machineRow(m), Reason: reason, stop: stop}
		verb := map[bool]string{false: "delete", true: "stop"}[stop]
		if *dry {
			rows = append(rows, row)
			if !*asJSON {
				fmt.Fprintf(stdout, "would %s %s (%s)\n", verb, m.Name, reason)
			}
			continue
		}
		// A command provisioning this sandbox holds its lock, and one that got there first has
		// marked it used. Either way it is not gc's to take.
		unlock, ok := box.TryLockScope(m.Name)
		if !ok {
			continue
		}
		if strings.HasPrefix(reason, "idle") && !unused(m.Name, idle) {
			unlock()
			continue
		}
		var err error
		if stop {
			err = client.Stop(m.Name)
		} else {
			err = client.Delete(m.Name)
		}
		unlock()
		if err != nil {
			row.Error = err.Error()
			rows = append(rows, row)
			fmt.Fprintln(stderr, err)
			code = 1
			continue
		}
		if stop {
			box.Stopped(m.Name)
			row.Stopped = true
		} else {
			// Everything boxer kept about the sandbox goes with it: its run record, its
			// last-used stamp, its lock, and any URL that pointed at it.
			box.ForgetScope(m.Name, client.Name())
			row.Deleted = true
		}
		rows = append(rows, row)
		if !*asJSON {
			fmt.Fprintf(stdout, "%s %s (%s)\n", map[bool]string{false: "deleted", true: "stopped"}[stop], m.Name, reason)
		}
	}
	leftovers := 0
	// State for sandboxes that went away without boxer deleting them — `docker rm`, a wiped
	// store — which no row above could see.
	if !*dry {
		for _, r := range rows {
			if r.Deleted {
				delete(live, r.Scope)
			}
		}
		box.PruneURLs(live, box.PruneURLsAfter)
		box.SweepState(live, time.Now())
	}
	// A build tag whose scope has no sandbox and whose worktree is gone: an interrupted build or a
	// failed create left it, and nothing else ever removes it.
	builder, tags := box.StaleBuildTags(client.Name(), live)
	for _, tag := range tags {
		row := gcJSON{Tag: tag, Reason: "build tag of a scope with no sandbox and no worktree", Deleted: !*dry}
		if !*dry {
			unlock, ok := box.TryLockScope("sb-" + tag[len(tag)-12:])
			if !ok {
				continue // a create is building it right now
			}
			box.RemoveBuildTag(builder, tag)
			unlock()
		}
		rows = append(rows, row)
		if !*asJSON {
			fmt.Fprintf(stdout, "%s image %s (%s)\n", map[bool]string{false: "deleted", true: "would delete"}[*dry], tag, row.Reason)
		}
	}
	envIdle := idle
	if *all {
		envIdle = time.Nanosecond
	}
	for _, tag := range box.SweepEnvImages(envIdle, *dry) {
		rows = append(rows, gcJSON{Tag: tag, Reason: "cached image_setup, unused", Deleted: !*dry})
		if !*asJSON {
			fmt.Fprintf(stdout, "%s image %s (cached image_setup, unused)\n", map[bool]string{false: "deleted", true: "would delete"}[*dry], tag)
		}
	}
	if n := box.SweepSetups(*all, *dry); n > 0 {
		rows = append(rows, gcJSON{Setups: n, Reason: "kept results of setup, unused", Deleted: !*dry})
		if !*asJSON {
			fmt.Fprintf(stdout, "%s %d kept result(s) of setup\n", map[bool]string{false: "deleted", true: "would delete"}[*dry], n)
		}
	}
	// The throwaway machine of a `pack create` that was killed, and a boot process smolvm left
	// running for a deleted machine: neither shows in any listing, so this is the only place a
	// person or a script can see them go.
	if c, ok := client.(vm.Client); ok {
		for _, name := range c.ReclaimPackMachines(*dry) {
			row := gcJSON{Leftover: name, Reason: "left by smolvm, and in no listing", Deleted: !*dry}
			rows = append(rows, row)
			leftovers++
			if !*asJSON {
				fmt.Fprintf(stdout, "%s %s (%s)\n", map[bool]string{false: "deleted", true: "would delete"}[*dry], name, row.Reason)
			}
		}
	}
	// Volumes go with their worktree, and only then, whatever happened to the sandbox.
	for _, key := range box.OrphanVolumes() {
		row := gcJSON{Volumes: key, Reason: "its worktree is gone"}
		if *dry {
			rows = append(rows, row)
			if !*asJSON {
				fmt.Fprintf(stdout, "would delete the volumes of %s (%s)\n", key, row.Reason)
			}
			continue
		}
		if err := box.RemoveVolumes(key); err != nil {
			row.Error = err.Error()
			fmt.Fprintln(stderr, err)
			code = 1
		} else {
			row.Deleted = true
			if !*asJSON {
				fmt.Fprintf(stdout, "deleted the volumes of %s (%s)\n", key, row.Reason)
			}
		}
		rows = append(rows, row)
	}
	reason := fmt.Sprintf("pack unused for %s", cfg.IdleTimeout)
	if *all {
		reason = "pack unreferenced (--all)"
	}
	keepLast, packAge := cfg.PacksKeepLast, idle
	if *all {
		keepLast = 1 // --all means the cache goes, not that it is trimmed
		packAge = time.Nanosecond
	}
	for _, p := range box.StalePacks(ms, packAge, keepLast) {
		size := int64(0)
		if st, err := os.Stat(p); err == nil {
			size = st.Size()
		}
		row := gcJSON{Pack: p, Bytes: size, Reason: reason}
		if *dry {
			rows = append(rows, row)
			if !*asJSON {
				fmt.Fprintf(stdout, "would delete pack %s (%s)\n", p, row.Reason)
			}
			continue
		}
		removed, err := box.RemovePack(p)
		if err != nil {
			row.Error = err.Error()
			rows = append(rows, row)
			fmt.Fprintln(stderr, err)
			code = 1
			continue
		}
		if !removed { // a create or a pack is using it right now
			continue
		}
		row.Deleted = true
		rows = append(rows, row)
		if !*asJSON {
			fmt.Fprintf(stdout, "deleted pack %s (%s)\n", p, row.Reason)
		}
	}
	machines, packs, freed := 0, 0, int64(0)
	for _, r := range rows {
		if r.Pack != "" {
			packs++
			freed += r.Bytes
		} else if r.Volumes == "" && r.Leftover == "" && r.Tag == "" && r.Setups == 0 && !r.stop {
			machines++
		}
	}
	if !*asJSON && (machines > 0 || packs > 0) {
		verb := "reclaimed"
		if *dry {
			verb = "would reclaim"
		}
		fmt.Fprintf(stdout, "%s %d sandbox(es) and %d pack(s), %s of cache\n", verb, machines, packs, box.HumanBytes(freed))
	}
	if !*asJSON && len(rows) == 0 && leftovers == 0 {
		fmt.Fprintln(stdout, "nothing to reclaim") // silence read as a gc that did not run
	}
	obs.Emit(obs.Event{Name: obs.GC, Outcome: obs.OK, Payload: map[string]any{"machines": machines, "packs": packs, "dry_run": *dry}})
	emit(stdout, rows, *asJSON)
	return code
}

// logsCmd reads the file sink back. There is no other reader: the stream is JSON on disk, and a
// command that pretty-prints it is the difference between telemetry and a file nobody opens.
func logsCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	scopeName := fs.String("scope", "", "only events for this sandbox (boxer status prints the key)")
	n := fs.Int("n", 0, "print only the last n events")
	asJSON := fs.Bool("json", false, "print a JSON array of events")
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// The trusted configuration: an unapproved telemetry.path must not decide which host file is read.
	cfg, _, err := box.LoadTrusted(cwdRoot())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	obs.ConfigureFrom(cfg.Telemetry)
	path := obs.Current().Path
	if path == "" {
		path = obs.DefaultPath()
	}
	events, err := obs.Read(path, *scopeName, *n)
	if err != nil {
		fmt.Fprintf(stderr, "boxer: no event log at %s\n  fix:       set [telemetry] enabled = true in boxer.toml, or BOXER_TRACE=<path>\n", path)
		return 1
	}
	if events == nil {
		events = []obs.Event{}
	}
	if emit(stdout, events, *asJSON) {
		return 0
	}
	for _, e := range events {
		fmt.Fprintln(stdout, e.Line())
	}
	return 0
}

func downAll(client vm.Backend, asJSON bool, stdout, stderr io.Writer) int {
	ms, err := vm.Owned(client)
	if err != nil {
		err = backendRefusal(client, err)
		emit(stdout, errorRow(err), asJSON)
		fmt.Fprintln(stderr, err)
		return 1
	}
	rows := []downJSON{}
	code := 0
	for _, m := range ms {
		// One sandbox that will not go must not hide the ones that did, or stop the rest.
		if err := client.Delete(m.Name); err != nil {
			fmt.Fprintln(stderr, err)
			rows = append(rows, downJSON{Scope: m.Name, Error: err.Error()})
			code = 1
			continue
		}
		vm.ForgetOwned(client, m.Name)
		box.ForgetScope(m.Name, client.Name())
		rows = append(rows, downJSON{Scope: m.Name, Removed: true})
		if !asJSON {
			fmt.Fprintf(stdout, "boxer: %s removed\n", m.Name)
		}
	}
	// "Everything" includes routes whose sandbox went away by another path: a `down` run with a
	// different state directory removes the route but cannot see this directory's record of it.
	box.PruneURLs(map[string]bool{}, 0)
	emit(stdout, rows, asJSON)
	return code
}

// envList collects repeatable -e KEY=VALUE flags.
type envList []string

func (e *envList) String() string     { return strings.Join(*e, ",") }
func (e *envList) Set(v string) error { *e = append(*e, v); return nil }

// insideCmd runs `boxer shell` and `boxer acp`: the harness inside the worktree's VM.
func insideCmd(kind string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(kind, flag.ContinueOnError)
	var extra envList
	fs.Var(&extra, "e", "extra KEY=VALUE for the guest process (repeatable)")
	fs.SetOutput(stderr)
	if len(args) == 0 {
		fmt.Fprintf(stderr, "usage: boxer %s <harness> [-e K=V]... [-- args]\nharnesses: %s\n", kind, strings.Join(inside.Names(), ", "))
		return 2
	}
	name := args[0]
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	// This command is the inside placement by definition, and the setting has to be in place before
	// Resolve, which tags the scope by it. It is put back on the way out: left set, every later
	// command in the same process (the tests are one process) resolved as inside, and a fork test
	// that followed a shell test hung on services it should never have started.
	prev, had := os.LookupEnv("BOXER_INTEGRATION")
	_ = os.Setenv("BOXER_INTEGRATION", "inside")
	defer func() {
		if had {
			_ = os.Setenv("BOXER_INTEGRATION", prev)
		} else {
			_ = os.Unsetenv("BOXER_INTEGRATION")
		}
	}()
	e, err := box.Resolve("", name, scope.Identity{})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	tty := kind == "shell" && cli.IsTerminal(os.Stdin) && cli.IsTerminal(os.Stdout)
	code, err := inside.Run(e, name, fs.Args(), kind == "acp", inside.Options{TTY: tty, Env: extra, Stdin: stdin, Stdout: stdout, Stderr: stderr})
	if err != nil {
		fmt.Fprintln(stderr, err)
		// An unknown harness or a missing ACP server is a usage error (2); boxer's own failure is
		// 1. Neither is the harness's exit status, which 127 would read as "command not found".
		if code == 2 {
			return 2
		}
		return 1
	}
	return code
}

func shimCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "install" {
		fmt.Fprintln(stderr, "usage: boxer shim install [--harness a,b | --shell] [dir]")
		return 2
	}
	fs := flag.NewFlagSet("shim", flag.ContinueOnError)
	harnesses := fs.String("harness", "", "comma-separated harness names: write shims named after their binaries that exec boxer shell")
	shell := fs.Bool("shell", false, "write boxer-bash: a bash whose every command runs in the sandbox, for harnesses with a configurable shell path")
	fs.SetOutput(stderr)
	pos, err := parseAnywhere(fs, args[1:])
	if err != nil {
		return 2
	}
	dir := shim.DefaultDir()
	if len(pos) > 0 {
		dir = pos[0]
	}
	// Each writes its own file, and --shell used to win without a word about the harness shims.
	if *shell && *harnesses != "" {
		fmt.Fprintln(stderr, "boxer shim install: --shell and --harness write different files; run them as two commands\nfix: boxer shim install --shell, then boxer shim install --harness "+*harnesses)
		return 2
	}
	if *shell {
		path, err := shim.InstallShell(dir)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "boxer: wrote %s\nPoint the harness's shell at it (OpenHands: TerminalTool shell_path).\n", path)
		return 0
	}
	if *harnesses != "" {
		var bins []string
		for _, h := range strings.Split(*harnesses, ",") {
			h = strings.TrimSpace(h)
			def, ok := inside.Harnesses[h]
			if !ok { // the install name, as every other command spells it: claude-code, gemini-cli
				def, ok = inside.Harnesses[harnessCLIs[h]]
			}
			if !ok {
				known := inside.Names()
				for _, name := range sortedKeys(harnessCLIs) {
					if _, ok := inside.Harnesses[harnessCLIs[name]]; ok && !slices.Contains(known, name) {
						known = append(known, name)
					}
				}
				fmt.Fprintf(stderr, "unknown harness %q; known: %s\n", h, strings.Join(known, ", "))
				return 2
			}
			bins = append(bins, def.Bin)
		}
		paths, err := shim.InstallHarness(dir, bins)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "boxer: wrote %d harness shims to %s\nPrepend it to PATH where the orchestrator starts:\n  export PATH=\"%s:$PATH\"\n", len(paths), dir, dir)
		return 0
	}
	// The approved configuration, as the hook reads it: a passthrough the guest added must not
	// remove a shim before a person has approved it.
	cfg, warn, err := box.LoadTrusted(cwdRoot())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if warn != "" {
		fmt.Fprintln(stderr, "boxer: warning:", warn)
	}
	// A program the hook keeps on the host is not shimmed into the sandbox either.
	var programs []string
	for _, p := range cfg.Intercepted() {
		if !slices.Contains(cfg.Passthrough, p) {
			programs = append(programs, p)
		}
	}
	if slices.Contains(programs, "*") {
		fmt.Fprintln(stderr, `boxer: warning: intercept "*" is a policy for the hook, not a program, so it cannot be shimmed by name and no program shims are written; to shim programs, list them by name in intercept instead of "*"`)
	}
	paths, err := shim.Install(dir, programs)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "boxer: wrote %d shims to %s\nPrepend it to PATH:\n  export PATH=\"%s:$PATH\"\n", len(paths), dir, dir)
	return 0
}

func packageCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("package", flag.ContinueOnError)
	out := fs.String("out", "dist", "output directory; skills/ and site/public/.well-known/ always go under the current directory")
	// Accept flags before or after the positional: `boxer package all --out dist`.
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flags = append(flags, args[i])
			if !strings.Contains(args[i], "=") && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, args[i])
	}
	if err := fs.Parse(flags); err != nil || len(pos) != 1 {
		fmt.Fprintln(stderr, "usage: boxer package plugin|skills|<harness>|all [--out dir]   (skills and all also write skills/ and site/public/.well-known/ under the current directory, whatever --out says)")
		return 2
	}
	target := pos[0]
	// The skill is published twice more: at the non-hidden installer path a skill manager reads,
	// and in the site's .well-known index a domain-discovery client reads. Both come from the
	// same template as the plugin, so there is one document and two projections of it.
	if target == "skills" || target == "all" {
		files, err := bundle.RenderSkills(Version, "skills", filepath.Join("site", "public", ".well-known"))
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "skills: %d files in skills/ and site/public/.well-known/\n", len(files))
		if target == "skills" {
			return 0
		}
	}
	names := []string{target}
	if target == "all" {
		names = append([]string{bundle.Package}, bundle.Harnesses()...)
	}
	for _, h := range names {
		dir := filepath.Join(*out, "boxer") // the whole package, named after the plugin
		if h != bundle.Package {
			dir = filepath.Join(*out, h)
		}
		files, err := bundle.Render(h, Version, dir)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "%s: %d files in %s\n", h, len(files), dir)
	}
	return 0
}

// repositoryOnly reports an integration that is configured in a repository and has no user layer.
func repositoryOnly(name string) bool {
	_, lifecycle := install.Lifecycles[name]
	return lifecycle || name == "git" || name == "conductor"
}

// installNames are the integrations a command line names, with the harnesses `all` stands for.
func installNames(pos []string, user bool) (names []string) {
	for _, p := range pos {
		add := []string{p}
		if p == "all" {
			add = []string{"claude-code", "codex", "gemini-cli", "opencode", "grok", "kimi", "dsh", "pi"}
			if user {
				add = []string{"claude-code", "codex", "copilot"}
			}
		}
		for _, n := range add {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	return names
}

func installCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	user := fs.Bool("user", false, "write the user-level layer (~/.claude/settings.json, ~/.codex/config.toml, ~/.copilot hooks, skill and MCP entry) instead of the project layer")
	fs.SetOutput(stderr)
	var flags, pos []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			pos = append(pos, a)
		}
	}
	if err := fs.Parse(flags); err != nil || len(pos) == 0 {
		fmt.Fprintln(stderr, "usage: boxer install <harness>|all [--user]   (project layer by default; --user for the files orchestrators seed from)")
		return 2
	}
	// git and the orchestrators are configured per repository and have no user layer; with --user and no
	// repository, they acted on paths relative to wherever the command ran.
	if i := slices.IndexFunc(pos, repositoryOnly); *user && i >= 0 {
		fmt.Fprintf(stderr, "boxer install %s has no user layer: run it inside the repository, without --user\n", pos[i])
		return 2
	}
	wt, repo := cwdRoot()
	if wt == "" && !*user {
		fmt.Fprintln(stderr, "boxer install: run inside the git repository to configure")
		return 1
	}
	cfg, err := config.Load(wt, repo)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	names := installNames(pos, *user)
	// Every harness or none: a refusal for one puts back the files the ones before it wrote, so
	// `install all` with one malformed settings file does not leave seven harnesses installed and
	// an error that reads as if nothing was.
	var done []install.Result
	for _, h := range names {
		var r install.Result
		switch _, lifecycle := install.Lifecycles[h]; {
		case *user:
			r, err = install.User(h, cfg.ForHarness(h), version())
		case h == "git":
			r, err = install.Git(repo)
		case h == "conductor":
			r, err = install.Conductor(wt, shim.DefaultDir())
		case lifecycle:
			r, err = install.Lifecycle(wt, h)
		default:
			r, err = install.Install(h, cfg.ForHarness(h), Version, wt)
		}
		if err != nil {
			for i := len(done) - 1; i >= 0; i-- {
				done[i].Rollback()
			}
			if len(names) > 1 {
				err = wholeCommand(err, "install", h, pos, *user)
			}
			fmt.Fprintf(stderr, "boxer install %s: %v\n", h, err)
			if len(names) > 1 {
				fmt.Fprintf(stderr, "boxer: nothing was installed for %s either; every file is as it was\n", strings.Join(names, ", "))
			}
			return 1
		}
		done = append(done, r)
	}
	for i, h := range names {
		r := done[i]
		fmt.Fprintf(stdout, "%s:\n", h)
		if len(r.Written) == 0 && repositoryOnly(h) {
			fmt.Fprintln(stdout, "  already installed")
		}
		for _, w := range r.Written {
			shown := w
			if rel, err := filepath.Rel(wt, w); err == nil && !strings.HasPrefix(rel, "..") && wt != "" {
				shown = rel
			}
			fmt.Fprintf(stdout, "  wrote %s\n", shown)
		}
		for _, n := range r.Notes {
			fmt.Fprintf(stdout, "  note: %s\n", strings.ReplaceAll(n, "\n", "\n        "))
		}
	}
	return 0
}

// uninstallCmd removes what `boxer install` wrote, and only that: the targets and flags mirror
// install's, so `boxer uninstall X` undoes `boxer install X`.
func uninstallCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	user := fs.Bool("user", false, "remove the user-level layer instead of the project layer")
	fs.SetOutput(stderr)
	var flags, pos []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			pos = append(pos, a)
		}
	}
	if err := fs.Parse(flags); err != nil || len(pos) == 0 {
		fmt.Fprintln(stderr, "usage: boxer uninstall <harness>|all|git|conductor|paradev|codex-app [--user]")
		return 2
	}
	// git and the orchestrators are configured per repository and have no user layer; with --user and no
	// repository, they acted on paths relative to wherever the command ran.
	if i := slices.IndexFunc(pos, repositoryOnly); *user && i >= 0 {
		fmt.Fprintf(stderr, "boxer uninstall %s has no user layer: run it inside the repository, without --user\n", pos[i])
		return 2
	}
	wt, repo := cwdRoot()
	if wt == "" && !*user {
		fmt.Fprintln(stderr, "boxer uninstall: run inside the git repository it was installed in")
		return 1
	}
	report := func(name string, r install.Result, err error) int {
		if err != nil {
			fmt.Fprintf(stderr, "boxer uninstall %s: %v\n", name, err)
			return 1
		}
		fmt.Fprintf(stdout, "%s:\n", name)
		if len(r.Written) == 0 {
			fmt.Fprintln(stdout, "  nothing to remove")
		}
		for _, w := range r.Written {
			shown := w
			if rel, err := filepath.Rel(wt, w); err == nil && !strings.HasPrefix(rel, "..") && wt != "" {
				shown = rel
			}
			fmt.Fprintf(stdout, "  removed boxer from %s\n", shown)
		}
		for _, n := range r.Notes {
			fmt.Fprintf(stdout, "  note: %s\n", n)
		}
		return 0
	}
	names := installNames(pos, *user)
	// Every harness or none, as install does.
	var done []install.Result
	for _, h := range names {
		var r install.Result
		var err error
		switch _, lifecycle := install.Lifecycles[h]; {
		case *user:
			r, err = install.UninstallUser(h)
		case h == "git":
			r, err = install.UninstallGit(repo)
		case h == "conductor":
			r, err = install.UninstallConductor(wt)
		case lifecycle:
			r, err = install.UninstallLifecycle(wt, h)
		default:
			r, err = install.Uninstall(h, wt)
		}
		if err != nil {
			for i := len(done) - 1; i >= 0; i-- {
				done[i].Rollback()
			}
			if len(names) > 1 {
				err = wholeCommand(err, "uninstall", h, pos, *user)
			}
			report(h, r, err)
			if len(names) > 1 {
				fmt.Fprintf(stderr, "boxer: nothing was removed for %s either; every file is as it was\n", strings.Join(names, ", "))
			}
			return 1
		}
		done = append(done, r)
	}
	for i, h := range names {
		report(h, done[i], nil)
	}
	return 0
}

// wholeCommand puts the command that was run in place of the refused harness's own in err's fix
// line. Every harness was put back, so running only the refused one again, as the line said,
// installed that one alone. Only the fix line changes: text after it can be a block to paste that
// carries boxer's own marker, and rewriting the command in that marker made a pasted block one
// that integrations and uninstall did not recognise.
func wholeCommand(err error, verb, h string, pos []string, user bool) error {
	flag := ""
	if user {
		flag = " --user"
	}
	one := "`boxer " + verb + " " + h + flag + "`"
	all := "`boxer " + verb + " " + strings.Join(pos, " ") + flag + "`"
	lines := strings.Split(err.Error(), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "fix:") {
			lines[i] = strings.ReplaceAll(l, one, all)
		}
	}
	return errors.New(strings.Join(lines, "\n"))
}

// cwdRoot returns (worktreeRoot, repoRoot) for config loading outside a resolved Env.
func cwdRoot() (string, string) {
	cwd, _ := os.Getwd()
	return rootsOf(cwd)
}

// rootsOf returns (worktreeRoot, repoRoot) for a directory, or empty strings outside a repository.
func rootsOf(dir string) (string, string) {
	if dir == "" {
		return "", ""
	}
	g, err := scope.Detect(dir)
	if err != nil || g.Toplevel == "" {
		return "", ""
	}
	return g.Toplevel, g.RepoRoot()
}

// briefJSON is `boxer brief --json`: the facts the brief states, so a harness or a dashboard can
// present them instead of parsing prose.
type briefJSON struct {
	Brief       string            `json:"brief"`
	Scope       *scopeJSON        `json:"scope"`
	Isolation   string            `json:"isolation"`
	MountAt     string            `json:"mount_at"`
	Mode        string            `json:"mode"`
	Enforcement string            `json:"enforcement"`
	Intercept   []string          `json:"intercept"`
	Passthrough []string          `json:"passthrough"`
	Tasks       map[string]string `json:"tasks"`
	// TaskDetails carries what a table-form task declares beside its command line. Tasks stays a
	// name→command map so a reader written against an older boxer keeps working.
	TaskDetails map[string]taskJSON `json:"task_details,omitempty"`
	// Ports is the forwarding the configuration asks for; URLs says whether they get stable names.
	// Where they actually landed is `status`, because that depends on the running sandbox.
	Ports []string `json:"ports"`
	URLs  bool     `json:"urls"`
}

// briefCmd is the run-time half of static published content: the skill and the hooks say to run
// this, so no rendered file has to carry anyone's configuration.
func briefCmd(e *box.Env, asJSON bool, stdout io.Writer) int {
	if emit(stdout, briefJSON{
		Brief: e.Instructions(), Scope: scopeRow(e.Scope), Isolation: e.Cfg.Isolation, MountAt: e.MountAt(),
		Mode: e.Cfg.Mode, Enforcement: e.Cfg.Enforcement, Intercept: append([]string{}, e.Cfg.Intercepted()...),
		Passthrough: append([]string{}, e.Cfg.Passthrough...), Tasks: tasksOrEmpty(e.Cfg.Tasks), TaskDetails: taskDetails(e.Cfg),
		Ports: append([]string{}, e.Cfg.Network.Ports...), URLs: e.Cfg.URLs.Enabled,
	}, asJSON) {
		return 0
	}
	// No task footer: the brief itself now lists each task with what it is for, and printing the
	// names twice made the useful line the one nobody read.
	fmt.Fprintln(stdout, e.Instructions())
	return 0
}

type taskJSON struct {
	Name        string   `json:"name"`
	Command     string   `json:"command"`
	Description string   `json:"description,omitempty"`
	JUnit       []string `json:"junit,omitempty"`
	Timeout     string   `json:"timeout,omitempty"`
}

func taskRow(name string, t config.Task) taskJSON {
	return taskJSON{Name: name, Command: t.Cmd, Description: t.Description, JUnit: t.JUnit, Timeout: t.Timeout}
}

// taskDetails is the table-form half of a task, keyed by name, and nil when no task declares any:
// a repository that only writes `test = "make test"` sees no new JSON at all.
func taskDetails(cfg config.Config) map[string]taskJSON {
	out := map[string]taskJSON{}
	for _, n := range cfg.TaskNames() {
		t := cfg.Tasks[n]
		if t.Description == "" && len(t.JUnit) == 0 && t.Timeout == "" && len(t.Env) == 0 {
			continue
		}
		out[n] = taskRow(n, t)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func emitTasks(e *box.Env, asJSON bool, stdout io.Writer) {
	rows := []taskJSON{}
	for _, n := range e.Cfg.TaskNames() {
		rows = append(rows, taskRow(n, e.Cfg.Tasks[n]))
	}
	if emit(stdout, rows, asJSON) {
		return
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "boxer: this repository declares no tasks; add a [tasks] table to boxer.toml")
		return
	}
	for _, t := range rows {
		what := t.Command
		if t.Description != "" {
			what = t.Description
		}
		fmt.Fprintf(stdout, "%-16s %s\n", t.Name, what)
	}
}

// task resolves a task name, refusing an unknown one in the shape an agent can act on.
func task(e *box.Env, name string) (config.Task, error) {
	if t, ok := e.Cfg.Tasks[name]; ok {
		return t, nil
	}
	// One command to type: the names joined with "|" read as a shell pipeline.
	known := "none declared; add a [tasks] table to boxer.toml"
	reason := fmt.Sprintf("no task named %q in boxer.toml", name)
	if names := e.Cfg.TaskNames(); len(names) > 0 {
		known = "boxer tasks"
		reason += "; it declares " + strings.Join(names, ", ")
	}
	return config.Task{}, &box.Error{
		Reason: reason,
		Cause:  "NO_SUCH_TASK", Scope: e.Scope, Fix: known,
	}
}

// taskArgv is a task's command. env(1) sets its variables in the guest without quoting them into the line.
func taskArgv(t config.Task) []string {
	var argv []string
	if len(t.Env) > 0 {
		argv = append(argv, "env")
		for _, k := range slices.Sorted(maps.Keys(t.Env)) {
			argv = append(argv, k+"="+t.Env[k])
		}
	}
	return append(argv, "sh", "-c", t.Cmd)
}

func tasksOrEmpty(m map[string]config.Task) map[string]string {
	out := map[string]string{}
	for n, t := range m {
		out[n] = t.Cmd
	}
	return out
}

// watchCmd streams what is happening, so an interface tails one process instead of polling. Two
// sources, one line-delimited stream: state changes it notices by comparing successive listings,
// and events from the file sink when telemetry is on. Line-delimited JSON rather than an array,
// because a stream has no end and a consumer must be able to read it as it arrives.
func watchCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "one JSON document per line")
	interval := fs.Duration("interval", time.Second, "how often to look for state changes")
	all := fs.Bool("all-backends", false, "watch every installed backend, not only the configured one")
	fs.BoolVar(all, "A", false, "shorthand for --all-backends")
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *interval <= 0 { // a zero interval asked the backend for a listing as fast as it could answer
		fmt.Fprintf(stderr, "boxer watch: --interval %s; want a positive duration such as 1s\n", *interval)
		return 2
	}
	client := vm.Host(hostBackend())
	seen := map[string]string{}
	first := true
	enc := json.NewEncoder(stdout)
	// The event log, when telemetry writes one: a state change says a VM started, an event says
	// what it was asked to do. An interface wants both in one stream.
	cfg, _, _ := box.LoadTrusted(cwdRoot())
	obs.ConfigureFrom(cfg.Telemetry)
	events := obs.Current().Path
	if events == "" {
		events = obs.DefaultPath()
	}
	sentEvents := 0
	if seenNow, err := obs.Read(events, "", 0); err == nil {
		sentEvents = len(seenNow) // only what happens from now on
	}
	for {
		var ms []vm.Machine
		if *all {
			// Every installed backend, as `ls -A` sees them. A backend that fails to answer is
			// reported and skipped for this round rather than ending the watch.
			hs, _ := listMachines(true, stderr)
			for _, h := range hs {
				ms = append(ms, h.m)
			}
		} else {
			var err error
			if ms, err = vm.Owned(client); err != nil {
				fmt.Fprintln(stderr, backendRefusal(client, err))
				return 1
			}
		}
		now := map[string]string{}
		for _, m := range ms {
			now[m.Name] = m.State
			row := machineRow(m)
			var werr error
			switch was, had := seen[m.Name]; {
			case !had && first:
				werr = emitWatch(enc, stdout, *asJSON, "present", row)
			case !had:
				werr = emitWatch(enc, stdout, *asJSON, "created", row)
			case was != m.State:
				werr = emitWatch(enc, stdout, *asJSON, m.State, row)
			}
			if werr != nil {
				return 0 // the reader went away; nothing is left to watch for
			}
		}
		for name := range seen {
			if _, still := now[name]; !still {
				if emitWatch(enc, stdout, *asJSON, "gone", machineJSON{Scope: name, State: "gone"}) != nil {
					return 0
				}
			}
		}
		if all, err := obs.Read(events, "", 0); err == nil && len(all) > sentEvents {
			for _, e := range all[sentEvents:] {
				if emitEvent(enc, stdout, *asJSON, e) != nil {
					return 0
				}
			}
			sentEvents = len(all)
		}
		seen, first = now, false
		time.Sleep(*interval)
	}
}

// watchEvent is one line of the stream: what happened, to which sandbox, when.
type watchEvent struct {
	Time    string      `json:"time"`
	Change  string      `json:"change"`
	Sandbox machineJSON `json:"sandbox"`
}

// emitEvent puts one event from the log into the same stream as the state changes, so a consumer
// reads one thing rather than correlating two.
func emitEvent(enc *json.Encoder, w io.Writer, asJSON bool, e obs.Event) error {
	if asJSON {
		return enc.Encode(struct {
			Time   string    `json:"time"`
			Change string    `json:"change"`
			Event  obs.Event `json:"event"`
		}{Time: e.Time.UTC().Format(time.RFC3339), Change: "event", Event: e})
	}
	outcome := e.Outcome
	if outcome == "" {
		outcome = "-"
	}
	_, err := fmt.Fprintf(w, "%s  %-9s %-16s %-14s %s\n", e.Time.Format("15:04:05"), e.Name, e.Scope, e.Harness, outcome)
	return err
}

func emitWatch(enc *json.Encoder, w io.Writer, asJSON bool, change string, row machineJSON) error {
	if asJSON {
		return enc.Encode(watchEvent{Time: time.Now().UTC().Format(time.RFC3339), Change: change, Sandbox: row})
	}
	who := attachment(row)
	_, err := fmt.Fprintf(w, "%s  %-9s %-16s %-14s %s\n", time.Now().Format("15:04:05"), change, row.Scope, who, row.Worktree)
	return err
}

// trustedForGC is the approved configuration for gc's rules. A held-back backend that is not
// installed refuses a command, but gc runs no command and only needs the rest, which LoadTrusted
// returns with that refusal.
func trustedForGC(wt, repo string) (config.Config, error) {
	cfg, _, err := box.LoadTrusted(wt, repo)
	var berr *box.Error
	if errors.As(err, &berr) && berr.Cause == "UNTRUSTED_CONFIG" {
		err = nil
	}
	return cfg, err
}

// idleSince reports whether the scope has gone unused for longer than idle; 0 disables the rule.
func idleSince(name string, idle time.Duration) bool {
	last := box.LastUsed(name)
	return idle > 0 && !last.IsZero() && time.Since(last) > idle
}

// trustCmd approves this worktree's host-affecting configuration, so keys like prep, mounts and a
// weaker enforcement take effect. It exists because code in the guest can rewrite boxer.toml, and
// those keys reach the host; boxer holds them back until a person who has seen the configuration
// approves it.
func trustCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("trust", flag.ContinueOnError)
	show := fs.Bool("show", false, "print the host-affecting keys and exit without approving")
	all := fs.Bool("repo", false, "approve for this repository's other worktrees too, where they start from merged code")
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// Trust is per worktree and needs no sandbox, so it works where Resolve would refuse (the main
	// checkout under require_worktree, a scope that cannot resolve): that is often where a person
	// first meets a held-back key.
	wt, repo := cwdRoot()
	if wt == "" {
		fmt.Fprintln(stderr, &box.Error{Reason: "not inside a git repository", Cause: "NO_REPOSITORY",
			Fix: "cd into the worktree whose configuration you want to approve, then run `boxer trust`"})
		return 1
	}
	st, err := box.CheckTrust(wt, repo)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !*show {
		box.AcceptGit(wt)
	}
	if len(st.Held) == 0 {
		fmt.Fprintln(stdout, "boxer: this configuration sets nothing that reaches the host beyond your own settings; nothing to trust")
		return 0
	}
	fmt.Fprintf(stdout, "boxer: host-affecting keys here: %s\n", strings.Join(st.Held, ", "))
	// What is being approved, not only its name. Host variables are named, never their values.
	for _, k := range st.Held {
		switch {
		case k == "localEnv":
			fmt.Fprintf(stdout, "  localEnv: devcontainer.json copies these host variables into the guest: %s\n", strings.Join(st.Config.LocalEnv, ", "))
		case st.Proposed[k] != "":
			fmt.Fprintf(stdout, "  %s = %s\n", k, st.Proposed[k])
		}
	}
	if *show {
		if st.Approved {
			fmt.Fprintln(stdout, "boxer: this configuration is approved; these keys take effect")
			return 0
		}
		// Exit 1 while approval is pending, so a script can tell without reading the text.
		fmt.Fprintln(stdout, "boxer: not approved; these keys are held back until you run `boxer trust`")
		return 1
	}
	if err := errors.Join(box.Trust(wt, st.Config.HostDigest()), box.AcceptFloor(wt, st.Config)); err != nil {
		fmt.Fprintln(stderr, "boxer trust:", err)
		return 1
	}
	if !*all {
		fmt.Fprintln(stdout, "boxer: trusted; these keys now take effect for this worktree (`boxer trust --repo` covers new ones too)")
		sandboxLacks(stdout)
		return 0
	}
	g, err := scope.Detect(wt)
	if err == nil {
		err = box.TrustRepo(g.CommonDir, st.Config.HostDigest())
	}
	if err != nil {
		fmt.Fprintln(stderr, "boxer trust --repo:", err)
		return 1
	}
	fmt.Fprintln(stdout, "boxer: trusted; these keys now take effect here, and in every worktree of this repository with the same ones that starts from its default branch")
	sandboxLacks(stdout)
	return 0
}

// sandboxLacks says so when this worktree's sandbox was made before the keys just approved.
func sandboxLacks(w io.Writer) {
	e, err := box.Resolve("", "", scope.Identity{})
	if err != nil {
		return
	}
	if m, ok, err := e.Exists(); err == nil && ok {
		if d := e.Drift(m); len(d) > 0 {
			fmt.Fprintln(w, box.DriftWarning(d))
		}
	}
}
