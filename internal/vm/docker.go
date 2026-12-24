package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Docker drives an OCI daemon — `docker`, or anything that speaks its CLI. It is boxer's second
// backend and the one that makes the first one honest: everything smolvm-shaped that leaked into
// the rest of boxer had to become a capability before this file could exist.
//
// It is a weaker boundary than smolvm and says so. Containers share one kernel — the host's on
// Linux, the daemon's single Linux VM on macOS — so an escape reaches every other sandbox rather
// than one. boxer's whole claim is that the agent cannot get out, so `boxer doctor` prints which
// of the two you got rather than leaving it to be inferred from the backend's name.
//
// Bin is the binary: "docker", or "podman", which is argv-compatible for every verb here.
type Docker struct {
	Bin string
	Log interface{ Write([]byte) (int, error) }
}

// NewDocker returns a driver for the named binary, defaulting to docker.
func NewDocker(bin string) Docker {
	if bin == "" {
		bin = "docker"
	}
	return Docker{Bin: bin}
}

var (
	_ Backend  = Docker{}
	_ Declarer = Docker{}
	_ Puller   = Docker{}
)

func (d Docker) Name() string { return d.Bin }

// Declare states what no method set can. Allowlist is the consequential one: see Create.
func (d Docker) Declare() Caps {
	return Caps{
		Boundary:   "namespace",
		HostMounts: true,
		// The value of a secret never enters the host argument vector — it goes through a 0600
		// file passed as --env-file, which is the property `--secret-env` exists to provide.
		SecretEnv:       true,
		Allowlist:       false,
		ProvesOwnership: true, // docker carries and reports labels
		// shortcut: podman words a stopped container its own way, measure it before adding it here
		ExecRefuses: filepath.Base(d.Bin) == "docker",
		Stale:       sharedStale(),
	}
}

// sharedStale is Caps.Stale for containers. On macOS they are in a VM that sees the worktree through
// virtiofs, and OrbStack's read a file the host had just made longer cut off at its old length, for less
// than 50 ms. On Linux a bind mount is the same file.
func sharedStale() time.Duration {
	if runtime.GOOS == "darwin" {
		return 60 * time.Millisecond
	}
	return 0
}

func (d Docker) Version() (string, error) {
	out, err := d.output("version", "--format", "{{.Server.Version}}")
	if err != nil {
		return "", err
	}
	return d.Bin + " " + strings.TrimSpace(out), nil
}

// dockerInspect is the part of `docker inspect` boxer reads.
type dockerInspect struct {
	Name    string `json:"Name"`
	Created string `json:"Created"`
	State   struct {
		Status string `json:"Status"`
		Pid    int    `json:"Pid"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		NanoCpus int64 `json:"NanoCpus"`
		Memory   int64 `json:"Memory"`
	} `json:"HostConfig"`
}

func (in dockerInspect) machine() Machine {
	m := Machine{
		Name:      strings.TrimPrefix(in.Name, "/"),
		State:     in.State.Status,
		Image:     in.Config.Image,
		Labels:    in.Config.Labels,
		PID:       in.State.Pid,
		MemoryMiB: int(in.HostConfig.Memory / (1 << 20)),
	}
	// A container with no CPU limit reports 0, which is "every core", not "no cores". Reporting
	// the zero through would have `boxer ls` print `cpus: 0` for a sandbox using the whole
	// machine, so it stays unset and reads as unmeasured — which is what it is.
	if in.HostConfig.NanoCpus > 0 {
		m.CPUs = int(in.HostConfig.NanoCpus / 1e9)
	}
	// `exited` and `created` both mean "not running"; boxer only ever asks which.
	if m.State == "exited" || m.State == "created" {
		m.State = "stopped"
	}
	if t, err := time.Parse(time.RFC3339Nano, in.Created); err == nil {
		m.CreatedAt = t.Unix()
	}
	// Commit blanks what the image would hand on from the sandbox it was made of.
	maps.DeleteFunc(m.Labels, func(k, v string) bool { return v == "" && strings.HasPrefix(k, LabelPrefix) })
	if image := m.Labels[ImageLabel]; image != "" {
		m.Image = image
	}
	return m
}

// List returns every container, boxer's or not. Ownership is decided by label, in Owned.
//
// Two calls rather than one: `ps --format` flattens labels into a comma-joined string, and a
// boxer label carries a filesystem path, which may contain a comma. Parsing that back is a bug
// waiting for a worktree with an awkward name, so the names come from `ps` and the real values
// from `inspect`, which emits them as JSON.
func (d Docker) List() ([]Machine, error) {
	out, err := d.output("ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return nil, err
	}
	names := strings.Fields(out)
	if len(names) == 0 {
		return nil, nil
	}
	ms, err := d.inspect(names...)
	if err == nil || !IsNotFound(err) {
		return ms, err
	}
	// A container removed between ps and inspect fails the whole inspect, which made `ls`, `gc`
	// and `down --all` fail while a parallel teardown ran. Inspect one at a time and skip the
	// ones that are gone; they are not there to list.
	ms = ms[:0]
	for _, n := range names {
		one, err := d.inspect(n)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ms = append(ms, one...)
	}
	return ms, nil
}

func (d Docker) inspect(names ...string) ([]Machine, error) {
	out, err := d.output(append([]string{"inspect"}, names...)...)
	if err != nil {
		return nil, err
	}
	var raw []dockerInspect
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, fmt.Errorf("%s inspect: %w", d.Bin, err)
	}
	ms := make([]Machine, 0, len(raw))
	for _, in := range raw {
		ms = append(ms, in.machine())
	}
	return ms, nil
}

func (d Docker) Status(name string) (Machine, bool, error) {
	ms, err := d.inspect(name)
	if err != nil {
		if IsNotFound(err) {
			return Machine{}, false, nil
		}
		return Machine{}, false, err
	}
	if len(ms) == 0 {
		return Machine{}, false, nil
	}
	return ms[0], true, nil
}

// Create makes the container. It does not start it; Start does, exactly as smolvm splits them.
//
// The container needs a process that outlives the create so `exec` has something to enter, and it
// must not be the image's own entrypoint: boxer runs the `start` commands itself, so an image
// whose CMD is a server would start it twice. A sleeping shell is the smallest thing that keeps
// the namespace alive and does nothing else.
func (d Docker) Create(s CreateSpec) error {
	if s.Smolfile != "" {
		return Unsupported(d, "build from a Smolfile", "set `image` to an OCI reference instead")
	}
	if s.From != "" {
		return Unsupported(d, "start from an environment pack", "packs are a smolvm artefact")
	}
	// A fork bomb in a container is the host's, or its one VM's, to run out of processes for. And
	// raw sockets let one sandbox answer for another on the bridge they share.
	args := []string{"create", "--name", s.Name, "--pids-limit", "4096", "--cap-drop", "NET_RAW"}
	if s.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(s.CPUs))
	}
	if s.MemoryMiB > 0 {
		args = append(args, "-m", strconv.Itoa(s.MemoryMiB)+"m")
	}
	relabel := selinuxEnforcing()
	for _, v := range s.Volumes {
		if relabel {
			v = withSELinuxLabel(v)
		}
		args = append(args, "-v", v)
	}
	for k, v := range s.Labels {
		args = append(args, "--label", k+"="+v)
	}
	for _, p := range s.Ports {
		args = append(args, "-p", loopbackPort(p))
	}
	if s.KeepID != "" && d.Bin == "podman" {
		if uid, gid, ok := strings.Cut(s.KeepID, ":"); ok {
			// keep-id also makes the mapped user the default for every process, which would run
			// boxer's own steps — its markers under /var/lib/boxer — as that user and fail them.
			// Root stays the default; only commands given `user` run as it.
			args = append(args, "--userns=keep-id:uid="+uid+",gid="+gid, "--user", "0:0")
		}
	}
	switch s.Network {
	case "off":
		args = append(args, "--network", "none")
	case "allowlist":
		// Refused rather than approximated. An OCI daemon has "no network" and "the whole
		// internet" and nothing between, so honouring this would mean running with egress boxer
		// promised to deny — a sandbox that reads as enforced and is not. That is the exact
		// failure the contract's third rule exists to prevent, and it is worse than not starting.
		return Unsupported(d, `enforce network.mode = "allowlist"`,
			`use "off" or "on", or set backend = "smolvm" to keep the allowlist`)
	}
	args = append(args, "--entrypoint", "sh", s.Image, "-c", "while :; do sleep 3600; done")
	if err := portsInUse(s.Ports); err != nil && !d.remote() {
		return err
	}
	_, err := d.output(args...)
	return err
}

// remote reports whether the daemon is on another machine, where the ports a container publishes
// are that machine's: a local process holding the same number is no reason to refuse. Asked only
// once a port looks busy, so an ordinary create costs no extra call.
func (d Docker) remote() bool {
	if filepath.Base(d.Bin) == "podman" {
		return remoteEndpoint(os.Getenv("CONTAINER_HOST"))
	}
	if h := os.Getenv("DOCKER_HOST"); h != "" {
		return remoteEndpoint(h)
	}
	out, err := d.output("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	return err == nil && remoteEndpoint(strings.TrimSpace(out))
}

// Start starts the container and waits until it really is running.
//
// `docker start` returns once the daemon has accepted the start, not once the container's process
// is up, so an `exec` issued immediately after can be refused with "is not running". boxer's very
// first act after provisioning is an exec, which made this a race it lost regularly: the command
// never ran, `Exec` returned an error rather than an exit code, and the run was recorded as exit 1
// — a command that exits 4 reported as 1. It was invisible from the outside because every attempt
// to observe it added the delay that made it pass.
//
// The wait is bounded and short. Polling `Status` is the same question `exec` is about to ask, so
// there is no cleverness here, only asking first.
func (d Docker) Start(name string) error {
	if _, err := d.output("start", name); err != nil {
		return err
	}
	for i := 0; i < 100; i++ { // ~2s, far longer than the window has ever been observed to be
		m, ok, err := d.Status(name)
		if err != nil {
			return err
		}
		if ok && m.Running() {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Report it rather than pressing on: an exec against a container that never came up fails
	// in a way that reads like the command failing, which is the confusion this exists to end.
	return &Error{Backend: d.Bin, Verb: "start", Code: -1,
		Stderr: name + " did not reach the running state", Kind: ErrNotRunning}
}

// Stop is not an error when the container is already stopped.
func (d Docker) Stop(name string) error {
	_, err := d.output("stop", name)
	if IsNotRunning(err) {
		return nil
	}
	return err
}

// Pull makes image present, asking the registry only when it is not here already.
func (d Docker) Pull(image string) error {
	if _, err := d.output("image", "inspect", image); err == nil {
		return nil
	}
	_, err := d.output("pull", image)
	return err
}

// ImageID is the id of an image that is here already.
func (d Docker) ImageID(ref string) string {
	id, err := d.output("image", "inspect", "--format", "{{.Id}}", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(id)
}

// Commit makes an image of the container's filesystem. An image hands its labels to every container
// made from it, and these say whose sandbox it is and which ports it has, so they are blanked.
func (d Docker) Commit(name, tag string) error {
	m, ok, err := d.Status(name)
	if err != nil || !ok {
		return errors.Join(err, ErrNotFound)
	}
	args := []string{"commit"}
	for k := range m.Labels {
		if strings.HasPrefix(k, LabelPrefix) {
			args = append(args, "--change", "LABEL "+k+"=")
		}
	}
	_, err = d.output(append(args, name, tag)...)
	return err
}

// Delete tolerates an already-deleted container, as the contract requires.
func (d Docker) Delete(name string) error {
	_, err := d.output("rm", "-f", name)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// stdinIsTerminal reports whether the runtime CLI's stdin will be a terminal: os/exec hands it a
// file as it is, and anything else through a pipe. The kernel is asked for terminal attributes, as
// cli.IsTerminal does (the core may not import the CLI): /dev/null is a character device too.
func stdinIsTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), getTermios, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// guestPTY gives argv a terminal inside the guest, for a caller that asked for one over a stdin
// that is not a terminal. docker and podman refuse `exec -t` then ("cannot attach stdin to a
// TTY-enabled container because stdin is not a terminal"), and that is exactly how a harness
// drives boxer-bash: over pipes, wanting a prompt. script(1) opens the terminal in the guest
// instead and keeps the command's exit status (-e). An image without it (Alpine's busybox has
// none) runs the command without a terminal, and says so. So does one whose script(1) cannot
// keep the status: busybox's has no -e and printed its usage in place of running anything. The
// probe reads /dev/null so it cannot swallow input meant for the command.
func guestPTY(argv []string) []string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	line := `if script -qec true /dev/null </dev/null >/dev/null 2>&1; then exec script -qec "$1" /dev/null; fi
echo "boxer: warning: the guest has no script(1) to open a terminal with, so this runs without one" >&2
shift; exec "$@"`
	return append([]string{"sh", "-c", line, "boxer-pty", strings.Join(q, " ")}, argv...)
}

func (d Docker) Exec(o ExecOpts, argv ...string) (int, error) {
	args := []string{"exec", "-i", "-e", InsideEnv + "=1"}
	if o.TTY && stdinIsTerminal(o.Stdin) {
		args = append(args, "-t")
	}
	if o.User != "" {
		args = append(args, "-u", o.User)
	}
	if o.Workdir != "" {
		args = append(args, "-w", o.Workdir)
	}
	for _, e := range o.Env {
		args = append(args, "-e", e)
	}
	// A secret's value must not reach the argument vector, where `ps` would show it to every
	// process on the host. There is no `--secret-env` here, so the values go through a file only
	// this process can read, which is deleted as soon as the command returns.
	secretArgs, secretEnv, f, err := secretFlags(o.SecretEnv)
	if err != nil {
		return 127, err
	}
	if f != "" {
		defer func() { _ = os.Remove(f) }()
	}
	args = append(args, secretArgs...)
	args = append(args, o.Name)
	prog := "" // the program asked for, before a guest PTY wraps it
	if len(argv) > 0 {
		prog = argv[0]
	}
	if o.TTY && !stdinIsTerminal(o.Stdin) {
		argv = guestPTY(argv)
	}
	// Not with a terminal: `timeout` runs the command in a process group of its own, out of the
	// terminal's foreground, and an interactive program stops on its first read.
	if o.Timeout > 0 && !o.TTY {
		argv = guestTimeout(o.Timeout, argv)
	}
	args = append(args, argv...)
	d.log(args)

	ctx := context.Background()
	cancel := context.CancelFunc(func() {})
	if o.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, o.Timeout+hostBackstop)
	}
	defer cancel()
	cmd := exec.CommandContext(ctx, d.Bin, args...)
	if len(secretEnv) > 0 {
		cmd.Env = append(os.Environ(), secretEnv...)
	}
	// A timeout kills the CLI, but a process it left holding stdout would keep Wait blocked until
	// that process exited; WaitDelay bounds the wait so the timeout actually returns.
	cmd.WaitDelay = 2 * time.Second
	// Listening before the CLI starts: a signal in between would otherwise be missed, and Apple's
	// CLI would then wait on the command for good.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	stdout, head := streams(o.Stdout, o.Stderr)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = o.Stdin, stdout, head
	if err := cmd.Start(); err != nil {
		return 127, err
	}
	err = waitCLI(cmd, sigs, o.Interrupt)
	var ee *exec.ExitError
	if asExitError(err, &ee) && ee.ExitCode() < 0 {
		return 1, killedCLI(cmd.Path, ee)
	}
	if asExitError(err, &ee) && StartFailure(prog, string(head.head)) != 0 {
		// The runtime saying the program itself is missing or not executable is the
		// command's failure, as a shell's 127 and 126 are. podman says it on stderr with
		// its own "Error: " prefix, and was reported as podman not answering.
		return ee.ExitCode(), nil
	}
	if asExitError(err, &ee) {
		if rerr := runtimeFailure(d, ee.ExitCode(), head, map[int][]string{
			1:   {"Error response from daemon:"},
			125: {"Error: "},
			// The runtime could not start the process at all — a missing working directory,
			// a mount not yet visible. 126 and 127 are also a shell's "cannot execute" and
			// "not found", which is exactly why the prefix, not the status, decides.
			126: {"OCI runtime exec failed", "Error: "},
			127: {"OCI runtime exec failed", "Error: "},
		}, classifyDocker); rerr != nil {
			return ee.ExitCode(), rerr
		}
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// waitCLI waits for a runtime CLI's exec. SIGINT and SIGTERM go to interrupt when there is one,
// which stops the guest command from inside the guest, and the CLI is killed if it has not ended
// two seconds after that, or at a second signal. Without interrupt the signal goes to the CLI.
func waitCLI(cmd *exec.Cmd, sigs chan os.Signal, interrupt func(os.Signal)) error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var stopping, stopped chan struct{}
	var grace <-chan time.Time
	for {
		select {
		case s := <-sigs:
			switch {
			case interrupt == nil:
				_ = cmd.Process.Signal(s)
			case stopping == nil:
				stopping = make(chan struct{})
				stopped = stopping
				go func() { interrupt(s); close(stopping) }()
			default:
				_ = cmd.Process.Kill()
			}
		case <-stopped:
			stopped, grace = nil, time.After(2*time.Second)
		case <-grace:
			_ = cmd.Process.Kill()
		case err := <-done:
			if stopping != nil {
				<-stopping // the caller reads what interrupt did once this returns
			}
			return err
		}
	}
}

// StartFailure is the shell status for a runtime's own report that prog could not be started: 127
// when it is not there, 126 when it is there and cannot be executed, and 0 when text is not such a
// report. Each runtime words it differently, all of them name the program quoted:
//
//	smolvm:    executable file `x` not found in $PATH
//	docker:    OCI runtime exec failed: ... exec: "x": executable file not found in $PATH (on stdout)
//	           OCI runtime exec failed: ... exec: "/etc": is a directory: permission denied
//	podman:    Error: crun: executable file `x` not found in $PATH: ...
//	           Error: crun: the path `/etc` is not a regular file: Operation not permitted: OCI permission denied
//	container: Error: failed to find target executable x
//	           Error: failed to exec [/etc] Error Domain=NSPOSIXErrorDomain Code=13 "Permission denied"
//
// Only a short text that names prog quoted: a command that ran and printed a line like it among
// others, or a runtime failure about something else (a missing working directory), has its own
// status.
func StartFailure(prog, text string) int {
	s := strings.TrimSpace(text)
	if prog == "" || s == "" || strings.Count(s, "\n") > 2 {
		return 0
	}
	// smolvm alone does not name the program when it is there and cannot be executed (a file
	// without the execute bit, a directory), and exits 255; the whole of its stderr is this line.
	if s == "open executable: Permission denied" || s == "open executable: Operation not permitted" {
		return 126
	}
	named := false
	for _, q := range []string{`"` + prog + `"`, "`" + prog + "`", "executable " + prog, "[" + prog + "]"} {
		named = named || strings.Contains(s, q)
	}
	if !named {
		return 0
	}
	low := strings.ToLower(s)
	switch {
	case strings.Contains(low, "not found in $path"), strings.Contains(low, "failed to find target executable"),
		strings.Contains(low, "executable file") && strings.Contains(low, "not found"),
		strings.Contains(low, "oci runtime exec failed") && strings.Contains(low, "no such file or directory"):
		return 127
	case strings.Contains(low, "permission denied") || strings.Contains(low, "not a regular file"):
		return 126
	}
	return 0
}

// secretFlags passes each GUEST=<host variable> pair by name: `-e GUEST` with the value in the
// CLI's own environment, which docker, podman and Apple container read it from. Nothing reaches
// the argument vector, and a value of several lines (a PEM key) arrives whole: in the --env-file
// this replaced, it was cut at the first newline and the rest refused, quoted in the error. A name
// the CLI reads as its own setting (DOCKER_HOST) is not put in its environment; it goes through a
// file only this user can read, which holds one line per variable.
func secretFlags(pairs []string) (args, env []string, file string, err error) {
	var lines strings.Builder
	for _, p := range pairs {
		guest, host, ok := strings.Cut(p, "=")
		if !ok {
			guest, host = p, p
		}
		v, set := os.LookupEnv(host)
		if !set {
			continue
		}
		if !strings.HasPrefix(guest, "DOCKER_") && !strings.HasPrefix(guest, "PODMAN_") && !strings.HasPrefix(guest, "CONTAINER") {
			args = append(args, "-e", guest)
			env = append(env, guest+"="+v)
			continue
		}
		if strings.ContainsAny(v, "\r\n") {
			return nil, nil, "", fmt.Errorf("secret %s has more than one line, and its name is one the runtime CLI reads as its own setting; give it another name", guest)
		}
		fmt.Fprintf(&lines, "%s=%s\n", guest, v)
	}
	if lines.Len() == 0 {
		return args, env, "", nil
	}
	f, err := os.CreateTemp("", "boxer-secret-*")
	if err != nil {
		return nil, nil, "", err
	}
	defer func() { _ = f.Close() }()
	if err := f.Chmod(0o600); err != nil {
		return nil, nil, f.Name(), err
	}
	if _, err := f.WriteString(lines.String()); err != nil {
		return nil, nil, f.Name(), err
	}
	return append(args, "--env-file", f.Name()), env, f.Name(), nil
}

// classifyDocker maps the daemon's wording onto the sentinels. Docker's own, not smolvm's — which
// is the entire reason the sentinels exist.
func classifyDocker(stderr string) error {
	// Only the CLI's own error lines. A create that pulls first prints "<layer>: Already exists"
	// for every cached layer, and any later failure was read as a lost race and waited out.
	var own []string
	for _, l := range strings.Split(stderr, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(strings.ToLower(l), "error") {
			own = append(own, l)
		}
	}
	if len(own) == 0 {
		own = []string{stderr}
	}
	s := strings.ToLower(strings.Join(own, "\n"))
	switch {
	case strings.Contains(s, "no such container"), strings.Contains(s, "no such object"):
		return ErrNotFound
	case strings.Contains(s, "is already in use"), strings.Contains(s, "already exists"):
		return ErrAlreadyExists
	case strings.Contains(s, "is not running"), strings.Contains(s, "not running"):
		return ErrNotRunning
	}
	return nil
}

func (d Docker) output(args ...string) (string, error) {
	d.log(args)
	cmd := exec.Command(d.Bin, args...)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		code := -1
		var ee *exec.ExitError
		if asExitError(err, &ee) {
			code = ee.ExitCode()
		}
		if msg == "" {
			if code == -1 {
				return "", fmt.Errorf("%s not found on PATH", d.Bin)
			}
			msg = err.Error()
		}
		return "", &Error{Backend: d.Bin, Verb: args[0], Code: code, Stderr: msg, Kind: classifyDocker(msg)}
	}
	return out.String(), nil
}

func (d Docker) log(args []string) {
	if d.Log != nil {
		fmt.Fprintf(d.Log, "%s %s\n", d.Bin, strings.Join(args, " "))
	}
}

// selinuxEnforcing reports whether boxer is running on a Linux host that enforces SELinux, where a
// bind mount without a label is denied to the container outright. Found on Fedora with rootless
// podman: `ls /workspace` in the guest was "Permission denied" and every sandbox failed to start.
// Never on macOS: there the mount crosses into the runtime's VM over virtiofs, which needs no label.
func selinuxEnforcing() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	b, err := os.ReadFile("/sys/fs/selinux/enforce")
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

// withSELinuxLabel adds the shared relabel option to a "host:guest[:opts]" mount. Shared (z) rather
// than private (Z): several sandboxes mount the same host caches, and a private label on one would
// deny it to the rest.
func withSELinuxLabel(v string) string {
	parts := strings.Split(v, ":")
	switch len(parts) {
	case 2:
		return v + ":z"
	case 3:
		for _, o := range strings.Split(parts[2], ",") {
			if o == "z" || o == "Z" {
				return v
			}
		}
		return v + ",z"
	}
	return v
}
