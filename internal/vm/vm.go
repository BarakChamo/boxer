// Package vm wraps the smolvm CLI. It is the only place that knows smolvm's flags, and it keeps
// no state of its own: labels on the machine are the record.
package vm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// LabelPrefix marks machines boxer owns.
const LabelPrefix = "boxer."

// ImageLabel is the configured image of a machine created from a commit of it.
const ImageLabel = LabelPrefix + "image"

// InsideEnv is set in every guest process boxer starts. When boxer itself, or a harness that an
// orchestrator launched inside the guest, sees it, there is nothing further to sandbox: hooks go
// silent and `boxer run` executes directly. This is what stops two layers of boxer (an
// orchestrator's and the local harness's) from fighting over the same command.
const InsideEnv = "BOXER_INSIDE"

// Inside reports whether this process is already running in a boxer guest.
// Only "1", the value boxer sets: any other value in a harness's environment (an inherited
// BOXER_INSIDE=0) turned every hook off.
func Inside() bool { return os.Getenv(InsideEnv) == "1" }

// Error, the sentinels and the predicates live in errors.go.

// TransportFailure reports whether output carries smolvm's own failure to reach the guest, rather
// than something the guest said. An exec that never reached the guest exits non-zero exactly like
// a command that ran and failed, so the text is the only signal there is: a probe that cannot tell
// the two apart reads "the marker is missing" from "I could not look".
func TransportFailure(output string) bool {
	return strings.Contains(output, "connection closed") || strings.Contains(output, "agent response frame")
}

// smolvmFailure returns smolvm's own error line from an exec's stderr, or "" when the failure was
// the guest command's. Only smolvm's wording counts: a guest that prints "Error: tests failed" has
// failed, and that is its exit code to report. Only the last line: smolvm reports its own failure
// and exits, so nothing follows it, and a guest's "Error: ...: connection closed" in the middle of
// a test run is the guest's.
func smolvmFailure(stderr string) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	line := ""
	// Its narration after the error does not hide it.
	for i := len(lines) - 1; i >= 0 && line == ""; i-- {
		if l := strings.TrimSpace(lines[i]); !progress(l) {
			line = l
		}
	}
	if strings.HasPrefix(line, "Error: vm not found") || strings.HasPrefix(line, "Error: agent operation failed") ||
		strings.HasPrefix(line, "Error: machine") && strings.Contains(line, "is not running") ||
		strings.HasPrefix(line, "Error: ") && TransportFailure(line) {
		return line
	}
	return ""
}

// smolvmMessage is what smolvm said about a failure, out of everything it printed. Its "Error:"
// lines, all of them, when it printed any; otherwise its last line that is not progress. smolvm
// narrates as it goes ("Extracting .smolmachine assets..."), and taking the last line whole once
// recorded a failed create as that narration, with the real error lost above it. stderr is
// preferred to stdout for the last line, as it always was.
func smolvmMessage(stderr, stdout string) string {
	var errs []string
	last := map[string]string{}
	for _, out := range []string{stderr, stdout} {
		for _, l := range strings.Split(out, "\n") {
			l = strings.TrimSpace(l)
			switch {
			case l == "":
			// Its argument parser's errors start with a lowercase "error:", and a refused flag was
			// recorded as the "For more information, try '--help'." that follows it.
			case strings.HasPrefix(l, "Error:"), strings.HasPrefix(l, "error:"):
				errs = append(errs, l)
			case !progress(l):
				last[out] = l
			}
		}
	}
	switch {
	case len(errs) > 0:
		return strings.Join(errs, "; ")
	case last[stderr] != "":
		return last[stderr]
	case last[stdout] != "":
		return last[stdout]
	case strings.TrimSpace(stderr) != "":
		return strings.TrimSpace(stderr) // only progress: better than nothing
	}
	return strings.TrimSpace(stdout)
}

// progress is one of smolvm's narrating lines, which all end in an ellipsis.
func progress(line string) bool {
	return strings.HasSuffix(line, "...") || strings.HasSuffix(line, "…")
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

func writerOrDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// Client shells out to smolvm. Bin is looked up on PATH when it has no slash.
type Client struct {
	Bin string
	// Log receives the smolvm invocations when non-nil (doctor --verbose, tests).
	Log io.Writer
}

// New returns a client for the smolvm on PATH, or the one named by BOXER_SMOLVM.
func New() Client {
	bin := os.Getenv("BOXER_SMOLVM")
	if bin == "" {
		bin = "smolvm"
	}
	return Client{Bin: bin}
}

// Machine is the subset of `smolvm machine ls --json` boxer reads.
type Machine struct {
	Name      string            `json:"name"`
	State     string            `json:"state"`
	Image     string            `json:"image"`
	Labels    map[string]string `json:"labels"`
	CreatedAt int64             `json:"created_at"`
	// What smolvm allocated and where its process is. A sandbox costs real memory and real disk,
	// and "what is this costing me" is the first question anyone watching them asks.
	PID       int `json:"pid"`
	CPUs      int `json:"cpus"`
	MemoryMiB int `json:"memory_mib"`
	// Backend names the backend the machine is on. Only listings that span backends set it.
	Backend string `json:"backend,omitempty"`
}

// DataDir is where smolvm keeps a machine's disks. It is the machine's real cost on disk, and it
// is not derivable from anything else boxer knows, so it is asked for rather than guessed. An
// error means "unknown", which callers report as unmeasured rather than as zero.
func (c Client) DataDir(name string) (string, error) {
	out, err := c.output("machine", "data-dir", "--name", name)
	return strings.TrimSpace(out), err
}

// Running reports whether the machine can accept exec.
func (m Machine) Running() bool { return m.State == "running" }

// Version returns the smolvm version string, or an error when the binary is missing.
func (c Client) Version() (string, error) {
	out, err := c.output("--version")
	return strings.TrimSpace(out), err
}

// The smolvm releases boxer's smoke suite has passed on. smolvm changes its command line between
// minor releases, and one outside this range fails in ways that do not say so.
const (
	OldestSmolvm = "1.16.1"
	NewestSmolvm = "1.45.0"
)

// UntestedSmolvm is a warning when version, as `smolvm --version` prints it, is outside the tested
// range, and "" otherwise or when it cannot be read.
func UntestedSmolvm(version string) string {
	parse := func(s string) (v [3]int, ok bool) {
		n, _ := fmt.Sscanf(strings.TrimPrefix(strings.TrimPrefix(s, "smolvm "), "v"), "%d.%d.%d", &v[0], &v[1], &v[2])
		return v, n == 3
	}
	v, ok := parse(version)
	oldest, _ := parse(OldestSmolvm)
	newest, _ := parse(NewestSmolvm)
	switch {
	case !ok:
		return ""
	case slices.Compare(v[:], oldest[:]) < 0:
		return fmt.Sprintf("%s is older than any release boxer is tested on (%s to %s); update it: curl -sSL https://smolmachines.com/install.sh | bash", version, OldestSmolvm, NewestSmolvm)
	case slices.Compare(v[:], newest[:]) > 0:
		return fmt.Sprintf("%s is newer than any release boxer is tested on (%s to %s); if a sandbox misbehaves, that is the first thing to report", version, OldestSmolvm, NewestSmolvm)
	}
	return ""
}

// List returns every machine, boxer-owned or not.
func (c Client) List() ([]Machine, error) {
	out, err := c.output("machine", "ls", "--json")
	if err != nil {
		return nil, err
	}
	var ms []Machine
	if err := json.Unmarshal([]byte(out), &ms); err != nil {
		return nil, fmt.Errorf("smolvm machine ls --json: %w", err)
	}
	return ms, nil
}

// EgressEvent is one outbound connection the machine's egress policy refused. Every event the
// command returns is a denial — `machine egress-events` reports nothing else — so there is no
// allowed flag to check.
//
// The field names are smolvm 1.16.1's, confirmed against a real guest: a blocked name lookup is
// {"operation":"resolve","dest":"registry.npmjs.org"} and a blocked connection is
// {"operation":"connect","dest":"1.1.1.1:80"}.
type EgressEvent struct {
	Timestamp string `json:"timestamp"`
	Operation string `json:"operation"` // resolve | connect
	Dest      string `json:"dest"`      // a hostname, or host:port for a connection
}

// Host is the destination without its port, which is what a person adds to an allowlist.
func (e EgressEvent) Host() string {
	if i := strings.LastIndex(e.Dest, ":"); i > 0 && !strings.Contains(e.Dest[i+1:], ":") {
		return e.Dest[:i]
	}
	return e.Dest
}

// Egress returns the machine's recent egress denials. An allowlist one host short is invisible
// from inside the guest — the program reports a DNS or connect failure and nothing names the
// cause — so this is the only place the real reason is written down.
func (c Client) Egress(name string, limit int) ([]EgressEvent, error) {
	out, err := c.output("machine", "egress-events", "-n", name, "--limit", strconv.Itoa(limit), "--json")
	if err != nil {
		return nil, err
	}
	var evs []EgressEvent
	if err := json.Unmarshal([]byte(out), &evs); err != nil {
		return nil, fmt.Errorf("smolvm machine egress-events --json: %w", err)
	}
	return evs, nil
}

// Status returns the machine and whether it exists.
func (c Client) Status(name string) (Machine, bool, error) {
	out, err := c.output("machine", "status", "-n", name, "--json")
	if err != nil {
		if IsNotFound(err) {
			return Machine{}, false, nil
		}
		return Machine{}, false, err
	}
	var m Machine
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return Machine{}, false, fmt.Errorf("smolvm machine status --json: %w", err)
	}
	return m, true, nil
}

// CreateSpec is what boxer needs to say about a new machine.
type CreateSpec struct {
	Name       string
	Image      string
	From       string // a packed .smolmachine of Image; wins over Image when set
	Smolfile   string
	Volumes    []string // host:guest
	Labels     map[string]string
	CPUs       int
	MemoryMiB  int
	Network    string // off | allowlist | on
	AllowHosts []string
	// AllowCIDRs are address blocks the guest may reach on every port, under allowlist.
	AllowCIDRs []string
	Ports      []string
	// DNS is the resolver the guest should use. Empty means boxer picks the host's (see dns.go);
	// "off" leaves smolvm's public-resolver default alone.
	DNS string
	// EnforceSNI also holds each connection to an allowed host name (network.enforce_sni).
	EnforceSNI bool
	// KeepID is "uid:gid": map the host user to that user in the guest. Only rootless podman needs
	// it and only podman honours it (--userns=keep-id); every other backend ignores it.
	KeepID string
}

// Create defines the machine. It does not start it.
// idleWorkload is the machine's persistent workload: it does nothing, forever.
const idleWorkload = "while :; do sleep 3600; done"

func (c Client) Create(s CreateSpec) error {
	if err := RefusePorts(c, s.Ports); err != nil {
		return err
	}
	args := []string{"machine", "create", "-n", s.Name}
	switch {
	case s.Smolfile != "":
		args = append(args, "--smolfile", s.Smolfile)
	case s.From != "":
		args = append(args, "--from", s.From)
	default:
		args = append(args, "-I", s.Image)
	}
	if s.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(s.CPUs))
	}
	if s.MemoryMiB > 0 {
		args = append(args, "--mem", strconv.Itoa(s.MemoryMiB))
	}
	for _, v := range s.Volumes {
		args = append(args, "-v", v)
	}
	for k, v := range s.Labels {
		args = append(args, "--label", k+"="+v)
	}
	for _, p := range s.Ports {
		args = append(args, "-p", p)
	}
	switch s.Network {
	case "on":
		args = append(args, "--net")
	case "allowlist":
		for _, h := range s.AllowHosts {
			args = append(args, "--allow-host", h)
		}
		for _, c := range s.AllowCIDRs {
			args = append(args, "--allow-cidr", c)
		}
		if s.EnforceSNI && len(s.AllowHosts) > 0 {
			args = append(args, "--enforce-sni")
		}
	}
	// Point a networked guest at the host's caching resolver rather than smolvm's public default:
	// ~415ms per lookup becomes ~2ms, and 0ms once the host has it cached. See dns.go.
	if s.Network == "on" || s.Network == "allowlist" {
		if d := s.DNS; d != "off" {
			if d == "" {
				d = HostResolver()
			}
			if d != "" {
				args = append(args, "--dns", d)
			}
		}
	}
	// Wait out smolvm's store lock rather than failing. A create that lost the race did not
	// happen at all, so asking again is safe — there is no half-created machine to clean up. The
	// budget is generous because a real create takes about half a second and several arriving
	// together is the ordinary case for one-sandbox-per-worktree.
	// Without a workload smolvm launches the image's own ENTRYPOINT/CMD as the first container,
	// and execs join it until it exits: `node` or `python3` is a REPL that exits on its closed
	// stdin, a moment after boot, and takes with it everything run in it — the `start` services
	// and /tmp. On Linux that moment is after boxer has started them. A workload that never exits
	// gives every exec one container from the first second, which is what a sandbox is. A
	// Smolfile says for itself what runs.
	if s.Smolfile == "" {
		args = append(args, "--", "sh", "-c", idleWorkload)
	}
	// smolvm makes the machine whatever its ports, and its start then fails with its own words and
	// leaves the machine in `created`. A port another process serves is refused first, as the
	// container backends refuse it.
	if err := portsInUse(s.Ports); err != nil {
		return err
	}
	//
	// An interrupt is caught: smolvm ended mid-create left the machine's directory, hundreds of
	// megabytes, for a machine `machine ls` did not list, and the next create of the same name
	// booted from it. The half-made machine is deleted and the caller gets *Interrupted.
	_, err := c.retryWhileLocked(func() (string, error) {
		out, _, sig, err := c.interruptible(args)
		if sig != 0 {
			_ = c.discard(s.Name)
			return "", &Interrupted{Signal: sig}
		}
		return out, err
	})
	return err
}

// RefusePorts refuses the forwards b cannot publish. smolvm 1.16.1 takes no address in a forward
// and refused the whole create with its argument parser's "invalid host port"; a forward without
// one it binds on 127.0.0.1 and [::1]. Every other backend takes them all.
func RefusePorts(b Backend, ports []string) error {
	if _, ok := b.(Client); !ok {
		return nil
	}
	for _, p := range ports {
		if spec, _, _ := strings.Cut(p, "/"); strings.HasPrefix(spec, "[") || strings.Count(spec, ":") == 2 {
			return Unsupported(b, "publish a port on a chosen host address (network.ports "+p+")",
				"write it as HOST:GUEST, which smolvm binds on 127.0.0.1 and [::1] only")
		}
	}
	return nil
}

// discard removes what an interrupted create made of the machine name: its record, its directory
// and any boot process for it, and says whether something is still there. One delete was not
// enough. Its error was dropped, and a create interrupted half a second in was found afterwards in
// state `created`, sometimes with a boot process holding its forwarded host port, so the next
// start of the scope failed on a port nothing listed.
//
// A delete that succeeds has ended the boot processes and removed the directory itself, so only a
// failing one costs more than it did.
func (c Client) discard(name string) error {
	var err error
	for i := 0; i < 3; i++ {
		if err = c.Delete(name); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	// Its ports at least are given back.
	if base := smolvmMachinesDir(); base != "" && scopeName.MatchString(name) {
		endBootProcesses(machineDir(base, name))
	}
	if _, listed, serr := c.Status(name); serr == nil && !listed {
		return nil
	}
	return fmt.Errorf("smolvm machine %s may still be there after an interrupted create: %w", name, err)
}

// machineDir is the directory smolvm keeps the machine name in under base: the one its name file
// says, or the one smolvm derives from the name when that file is gone.
func machineDir(base, name string) string {
	if dir, ok := machineDirs(base)[name]; ok {
		return dir
	}
	return filepath.Join(base, machineDirName(name))
}

// interruptible runs smolvm with args, and on SIGINT or SIGTERM passes the signal on, waits for
// smolvm to end, and reports the signal and smolvm's pid. The caller decides what an interrupted
// verb leaves behind.
func (c Client) interruptible(args []string) (out string, pid int, sig syscall.Signal, err error) {
	c.log(args)
	cmd := c.command(args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		return "", 0, 0, c.wrap(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		// A Ctrl-C reaches smolvm through the terminal as well, and it can end before the signal
		// is read here; both cases are then ready and select picks either. Reading that as an
		// ordinary failure left the half-made machine behind. The signal is waited for a moment
		// when smolvm failed, since that is the one a signal explains.
		wait := time.Duration(0)
		if err != nil {
			wait = SignalGrace
		}
		select {
		case s := <-sigs:
			return "", cmd.Process.Pid, s.(syscall.Signal), nil
		case <-time.After(wait):
		}
		if err := c.failure(args, err, stdout.String(), stderr.String()); err != nil {
			return "", cmd.Process.Pid, 0, err
		}
		return stdout.String(), cmd.Process.Pid, 0, nil
	case s := <-sigs:
		// smolvm is given the signal and a moment to act on it. One that has not ended by then, or
		// a second signal, ends it: the caller cleans up after it either way, and a boxer that waited
		// for ever on a CLI that ignored the signal could only be killed, which cleans up nothing.
		_ = cmd.Process.Signal(s)
		select {
		case <-done:
		case <-sigs:
			_ = cmd.Process.Kill()
			<-done
		case <-time.After(KillAfter):
			_ = cmd.Process.Kill()
			<-done
		}
		return "", cmd.Process.Pid, s.(syscall.Signal), nil
	}
}

// KillAfter is how long an interrupted CLI, or a command interrupted in the sandbox, is given to
// end on the signal before it is killed.
const KillAfter = 2 * time.Second

// SignalGrace is how long a smolvm that failed is waited on for the signal that would explain it.
// A variable so a test can widen it: the fake signals from a process of its own, and on a loaded
// host that took longer than this to be scheduled.
var SignalGrace = 200 * time.Millisecond

// retryWhileLocked calls f until it stops reporting smolvm's store as locked, backing off between
// attempts. Only for operations that are safe to repeat when they failed to take effect.
func (c Client) retryWhileLocked(f func() (string, error)) (string, error) {
	const attempts = 40 // with the backoff below, a little over 20 seconds
	wait := 25 * time.Millisecond
	var out string
	var err error
	for i := 0; i < attempts; i++ {
		if out, err = f(); !IsLocked(err) {
			return out, err
		}
		time.Sleep(wait)
		if wait < 750*time.Millisecond {
			wait *= 2
		}
	}
	return out, err
}

// Pack pulls image once into a .smolmachine at stub+".smolmachine" and returns that path. Machines
// created --from it boot from pre-extracted layers, so the pull happens once per image instead of
// once per VM. The executable stub smolvm also writes is removed; only the sidecar is kept.
//
// `pack create` boots a throwaway machine of its own, `pack-<its pid>-<time>`, in a process that
// outlives the CLI and that `machine ls` does not list. A CLI ended by a signal left it running
// for good, with its disks. So an interrupt here is caught: the signal goes to the CLI, the
// machine it booted is stopped and its directory removed, and the caller gets *Interrupted to
// stop on. Ones left by a pack create that died some other way are reclaimed first, with the
// interrupt already caught: the caller holds the pack lock by then, and a Ctrl-C that killed
// boxer during the sweep left that lock and the scope's state behind.
func (c Client) Pack(image, stub string) (string, error) {
	// Caught before the sweep and kept until the pack is in place: the caller holds the pack lock,
	// and a Ctrl-C that killed boxer here left that lock and the scope's state behind.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	c.ReclaimPackMachines(false)
	select {
	case s := <-sigs:
		return "", &Interrupted{Signal: s.(syscall.Signal)}
	default:
	}
	staging := packStaging()
	return packAside(stub, func(tmp string) error {
		_, pid, sig, err := c.interruptible([]string{"pack", "create", "-I", image, "-o", tmp, "--no-sign"})
		if sig == 0 && err == nil {
			return nil
		}
		// smolvm stages the image in a directory of its own, and one it was stopped in, or that
		// failed, was left behind empty, one per attempt.
		removeStaging(newEntries(staging, packStaging()), false)
		if sig != 0 {
			c.reclaimPackMachines(false, func(p int) bool { return p == pid })
			return &Interrupted{Signal: sig}
		}
		return err
	})
}

// Interrupted is an operation boxer abandoned because it was sent Signal.
type Interrupted struct{ Signal syscall.Signal }

func (i *Interrupted) Error() string { return "boxer: interrupted (" + i.Signal.String() + ")" }

// ReclaimPackMachines stops and removes the throwaway machines of `pack create`s that are no
// longer running, and returns their names. A pid that is alive may be another process by now,
// and its machine is left alone: a leak is recoverable, and stopping a live pack is not. With dry
// set it only names them, for `gc --dry-run`.
func (c Client) ReclaimPackMachines(dry bool) []string {
	out := c.reclaimPackMachines(dry, func(pid int) bool { return syscall.Kill(pid, 0) == syscall.ESRCH })
	out = append(out, c.reclaimUnlistedMachines(time.Now(), dry)...)
	out = append(out, removeStaging(olderThan(packStaging(), time.Hour), dry)...)
	return append(out, reclaimHeadlessBootVMs(smolvmMachinesDir(), dry)...)
}

// listProcesses, endProcess and killProcess are the process table and the signals, swapped out by
// tests.
var (
	listProcesses = func() ([]byte, error) { return exec.Command("ps", "-axo", "pid=,ppid=,command=").Output() }
	endProcess    = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
	killProcess   = func(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }
)

// reclaimHeadlessBootVMs ends smolvm `_boot-vm` processes whose machine directory is gone. smolvm
// now and then leaves one running after the machine it boots was deleted, reparented to init and
// listed nowhere, holding its guest's memory; a host was found with ten, up to twelve days old.
// What singles one out is that it is the smolvm binary's, its boot-config lies under base, our own
// smolvm cache, and that machine directory no longer exists: nothing can start, stop or reach that
// machine any more. The parent being init narrows nothing on macOS, where every healthy boot
// process is reparented to it too; it only spares one whose launching CLI is still alive and may
// yet clean up after it.
func reclaimHeadlessBootVMs(base string, dry bool) []string {
	if base == "" {
		return nil
	}
	ps, err := listProcesses()
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(ps), "\n") {
		pid, ppid, cfg, ok := bootProcess(line)
		if !ok || ppid != 1 {
			continue
		}
		dir := filepath.Dir(cfg)
		if filepath.Base(cfg) != "boot-config.json" || filepath.Dir(dir) != filepath.Clean(base) {
			continue
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if dry || endProcess(pid) == nil {
			out = append(out, "smolvm boot process "+strconv.Itoa(pid))
		}
	}
	return out
}

func (c Client) reclaimPackMachines(dry bool, gone func(pid int) bool) []string {
	base := smolvmMachinesDir()
	dirs, _ := filepath.Glob(filepath.Join(base, "*", "name"))
	var out []string
	for _, f := range dirs {
		b, err := os.ReadFile(f)
		name := strings.TrimSpace(string(b))
		rest, ok := strings.CutPrefix(name, "pack-")
		if err != nil || !ok {
			continue
		}
		pidText, _, _ := strings.Cut(rest, "-")
		pid, err := strconv.Atoi(pidText)
		if err != nil || pid <= 0 || !gone(pid) {
			continue
		}
		if dry {
			out = append(out, name)
			continue
		}
		// smolvm stops a pack machine by name but has no record to delete it from, so its
		// directory goes by hand once the machine is down.
		_ = c.Stop(name)
		if os.RemoveAll(filepath.Dir(f)) == nil {
			out = append(out, name)
		}
	}
	return out
}

// smolvmMachinesDir is where smolvm keeps each machine's disks, the throwaway ones included: the
// user cache directory, which is ~/Library/Caches on macOS and $XDG_CACHE_HOME on Linux.
func smolvmMachinesDir() string {
	d, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "smolvm", "vms")
}

// packAside has smolvm write a pack in a hidden directory beside stub and moves it into place only
// once whole. smolvm writes in place, and other worktrees boot from any pack that exists: one
// still being written was booted half-made, failed as corrupt, and was deleted under its writer.
func packAside(stub string, pack func(tmp string) error) (string, error) {
	dir, err := os.MkdirTemp(filepath.Dir(stub), ".packing-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir) //nolint:errcheck // best effort; gc sweeps what a killed pack leaves
	tmp := filepath.Join(dir, filepath.Base(stub))
	if err := pack(tmp); err != nil {
		return "", err
	}
	out := stub + ".smolmachine"
	return out, os.Rename(tmp+".smolmachine", out)
}

// PackFromVM snapshots a stopped machine's root filesystem into stub+".smolmachine": whatever
// was installed in it boots pre-installed in machines created --from the pack.
func (c Client) PackFromVM(name, stub string) (string, error) {
	return packAside(stub, func(tmp string) error {
		_, err := c.output("pack", "create", "--from-vm", name, "-o", tmp, "--no-sign")
		return err
	})
}

// Start boots a defined machine.
func (c Client) Start(name string) error { return c.start("machine", "start", "-n", name) }

// start runs a start, and once more after ending the machine's orphaned boot process when that is
// why it failed: a create or start ended partway can leave the machine in `created` with its boot
// process still running and holding the machine's forwarded host ports, and every later start of
// that machine then failed on a port in use until it was deleted. A boot process of a machine
// smolvm does not report running is nobody's, and only boxer's own machines are touched.
//
// An interrupt is passed on to smolvm, as for a create, so the start ends with boxer rather than
// going on to boot a machine boxer is deleting; the caller gets *Interrupted.
func (c Client) start(args ...string) error {
	run := func() error {
		_, _, sig, err := c.interruptible(args)
		if sig != 0 {
			return &Interrupted{Signal: sig}
		}
		return err
	}
	err := run()
	var intr *Interrupted
	if err == nil || errors.As(err, &intr) || !c.endOrphanedBoot(args[3]) {
		return err
	}
	return run()
}

// endOrphanedBoot ends the boot processes of the boxer machine name when smolvm lists it as not
// running, and reports whether there were any.
func (c Client) endOrphanedBoot(name string) bool {
	base := smolvmMachinesDir()
	if base == "" || !scopeName.MatchString(name) {
		return false
	}
	if m, ok, err := c.Status(name); err != nil || !ok || m.Running() {
		return false
	}
	return endBootProcesses(machineDir(base, name)) > 0
}

// StartBranchable boots a machine as a branch source: its RAM is backed by a memfd, so it can be
// copied on write, and it exposes the control socket `machine branch` needs. An ordinary start
// cannot be branched from, and smolvm reports no way to ask whether the current boot was
// branchable, so the caller has to remember.
func (c Client) StartBranchable(name string) error {
	return c.start("machine", "start", "-n", name, "--branchable")
}

// BranchSpec is one fork of a running branchable machine. A child inherits the source's volumes
// and cannot override them, which is why the worktree mount has to be decided on the parent.
type BranchSpec struct {
	From       string
	NamePrefix string
	Count      int
	Env        []string // KEY=VALUE, per child
	SecretEnv  []string // GUEST=HOSTVAR
	Ports      []string
}

// Branch forks the source and returns the children's names.
//
// Each child is taken as its own single `--name` branch, never as a `--count`/`--name-prefix`
// batch, because a batch waits for the source's workload to declare a branch point by running
// `smolvm-branch-ready` and gives up after ten minutes when it never does. An ordinary
// development sandbox has no such workload, so a batch would hang every time; a single named
// branch checkpoints the source wherever it happens to be, which is what boxer wants.
func (c Client) Branch(s BranchSpec) ([]string, error) {
	if s.Count <= 0 {
		s.Count = 1
	}
	var out []string
	for i := 1; i <= s.Count; i++ {
		name := fmt.Sprintf("%s%d", s.NamePrefix, i)
		if _, ok, err := c.Status(name); err == nil && ok {
			continue // a child of that number is already there
		}
		args := []string{"machine", "branch", "--from", s.From, "-n", name}
		for _, e := range s.Env {
			args = append(args, "-e", e)
		}
		for _, e := range s.SecretEnv {
			args = append(args, "--secret-env", e)
		}
		for _, p := range s.Ports {
			args = append(args, "-p", p)
		}
		if _, err := c.output(args...); err != nil {
			// Whatever was made before the failure is real and has to be reported, or the caller
			// cannot reclaim it.
			return out, err
		}
		out = append(out, name)
	}
	return out, nil
}

// Stop halts a machine; stopping a stopped machine is not an error.
func (c Client) Stop(name string) error {
	_, err := c.output("machine", "stop", "-n", name)
	if err != nil && IsNotRunning(err) {
		return nil
	}
	return err
}

// Delete removes a machine and any children branched from it.
func (c Client) Delete(name string) error {
	// A delete that lost a race for smolvm's store did nothing, so it is asked again: the cleanup of
	// an interrupted create runs while that create's own start may still hold the store.
	_, err := c.retryWhileLocked(func() (string, error) { return c.output("machine", "delete", "-n", name, "--force", "--cascade") })
	// Absence is not an error (the Backend contract): a fork child deleted by its parent's
	// cascade is gone by the time a bulk delete reaches it, and that is success.
	if IsNotFound(err) {
		err = nil
	}
	if err == nil {
		removeMachineDir(smolvmMachinesDir(), name)
	}
	return err
}

// ExecOpts controls one command inside the guest.
type ExecOpts struct {
	Name    string
	Workdir string
	Env     []string // KEY=VALUE
	// SecretEnv is GUEST=HOSTVAR: smolvm reads the value out of its own environment, so a
	// forwarded token never appears in the argv that `ps` shows on the host.
	SecretEnv []string
	// Timeout bounds the guest command. Zero leaves it unbounded, which is what a shell does.
	Timeout time.Duration
	TTY     bool
	// User runs the command as this guest user (a name or uid[:gid]); empty is the image's own.
	// Every backend spells it `-u`, which is why it is one field rather than a capability.
	User   string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Interrupt, when set, is how the docker, podman and Apple container drivers stop the command
	// on SIGINT or SIGTERM, in place of passing the signal to the CLI: Apple's CLI cannot pass it
	// on and kept running, and no runtime's CLI ends the guest command with itself. The CLI is
	// killed if it has not ended a moment after Interrupt returns.
	Interrupt func(os.Signal)
}

// Exec runs argv in the guest and returns its exit status. stdin is always kept open so piped
// input works (R-CMD-5); a TTY is requested only when asked (R-CMD-7).
func (c Client) Exec(o ExecOpts, argv ...string) (int, error) {
	// InsideEnv lets a boxer (or a harness) running inside the guest know not to sandbox again.
	args := []string{"machine", "exec", "--name", o.Name, "-i", "-e", InsideEnv + "=1"}
	if o.TTY {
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
	for _, s := range o.SecretEnv {
		args = append(args, "--secret-env", s)
	}
	if o.Timeout > 0 {
		args = append(args, "--timeout", o.Timeout.String())
	}
	args = append(args, "--")
	args = append(args, argv...)
	c.log(args)
	cmd := c.command(args...)
	// smolvm's own failures exit non-zero exactly as a guest command can, and print to the same
	// stderr. The tail is kept so the two can be told apart: a code that came from smolvm is not
	// the command's, and recording it as one fabricated a run that never happened.
	tail := &tailBuffer{max: 4096}
	cmd.Stdin, cmd.Stdout = execStdin(o.Stdin), o.Stdout
	cmd.Stderr = io.MultiWriter(writerOrDiscard(o.Stderr), tail)
	if o.Stdout != nil && o.Stdout == o.Stderr {
		// One combined stream stays one stream: os/exec shares a single pipe only when the two
		// writers are the same value, and that is what keeps their output in order.
		cmd.Stdout = cmd.Stderr
	}
	if err := cmd.Start(); err != nil {
		return 127, c.wrap(err)
	}
	// Forward termination signals to smolvm so the guest process ends with us (R-CMD-6).
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case s := <-sigs:
			_ = cmd.Process.Signal(s)
		case err := <-done:
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() < 0 {
				return 1, killedCLI(cmd.Path, ee)
			}
			if errors.As(err, &ee) {
				if own := smolvmFailure(tail.String()); own != "" {
					return ee.ExitCode(), &Error{Backend: "smolvm", Verb: "machine", Code: ee.ExitCode(), Stderr: own, Kind: classifySmolvm(own)}
				}
				return ee.ExitCode(), nil
			}
			if err != nil {
				return 1, err
			}
			return 0, nil
		}
	}
}

// execStdin is what smolvm's `machine exec -i` is given to read. smolvm 1.16 spins forever at full
// CPU when that is /dev/null, which is exactly what an agent's shell tool hands every command, so
// `boxer run -- wc -c </dev/null` never returned. An empty pipe says the same thing, end of input
// at once, and smolvm handles it; os/exec makes one from any reader that is not a file. A nil
// stdin is /dev/null to os/exec, and a stdin that cannot be examined is a closed descriptor, so
// both get the empty pipe too.
func execStdin(r io.Reader) io.Reader {
	f, ok := r.(*os.File)
	if r != nil && !ok {
		return r
	}
	if f != nil {
		fi, err := f.Stat()
		if err == nil && fi.Mode()&os.ModeCharDevice == 0 {
			return f // a pipe or a regular file, which smolvm reads to its end
		}
		if err == nil {
			null, nerr := os.Stat(os.DevNull)
			if nerr != nil || !os.SameFile(fi, null) {
				return f // a terminal
			}
		}
	}
	return strings.NewReader("")
}

func (c Client) output(args ...string) (string, error) {
	c.log(args)
	cmd := c.command(args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := c.failure(args, cmd.Run(), out.String(), errb.String()); err != nil {
		return "", err
	}
	return out.String(), nil
}

// failure turns a finished smolvm invocation into its error, or nil when it succeeded.
func (c Client) failure(args []string, err error, stdout, stderr string) error {
	if err == nil {
		return nil
	}
	msg := smolvmMessage(stderr, stdout)
	if c.Log != nil {
		fmt.Fprintf(c.Log, "smolvm said:\n%s\n%s\n", strings.TrimSpace(stderr), strings.TrimSpace(stdout))
	}
	code := -1
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	}
	if msg == "" {
		if code == -1 {
			return c.wrap(err) // smolvm never ran: a missing binary, not a refusal
		}
		msg = err.Error()
	}
	return &Error{Verb: args[0], Code: code, Stderr: msg, Kind: classifySmolvm(msg)}
}

func (c Client) wrap(err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("smolvm not found on PATH; install: curl -sSL https://smolmachines.com/install.sh | bash")
	}
	return err
}

func (c Client) log(args []string) {
	if c.Log != nil {
		fmt.Fprintf(c.Log, "smolvm %s\n", strings.Join(args, " "))
	}
}
