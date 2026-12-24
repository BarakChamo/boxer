package vm_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func TestLifecycleAgainstFake(t *testing.T) {
	c, log := vmtest.Install(t)
	if _, ok, _ := c.Status("sb-x"); ok {
		t.Fatal("should not exist yet")
	}
	err := c.Create(vm.CreateSpec{Name: "sb-x", Image: "alpine", Volumes: []string{"/tmp/wt:/workspace"}, Labels: map[string]string{"boxer.scope": "sb-x"}, CPUs: 2, MemoryMiB: 1024, Network: "allowlist", AllowHosts: []string{"registry-1.docker.io"}})
	if err != nil {
		t.Fatal(err)
	}
	m, ok, _ := c.Status("sb-x")
	if !ok || m.Running() {
		t.Fatalf("created but stopped expected: %+v", m)
	}
	if err := c.Start("sb-x"); err != nil {
		t.Fatal(err)
	}
	m, _, _ = c.Status("sb-x")
	if !m.Running() {
		t.Fatal("running expected")
	}
	out, code, err := vm.Output(c, "sb-x", "/workspace", "sh", "-c", "echo hi; exit 3")
	if err != nil || code != 3 || strings.TrimSpace(out) != "hi" {
		t.Fatalf("exec passthrough: %q %d %v", out, code, err)
	}
	owned, _ := vm.Owned(c)
	if len(owned) != 1 || owned[0].Labels["boxer.scope"] != "sb-x" {
		t.Fatalf("owned: %+v", owned)
	}
	if err := c.Delete("sb-x"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := c.Status("sb-x"); ok {
		t.Fatal("deleted")
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	for _, want := range []string{"-I alpine", "-v /tmp/wt:/workspace", "--label boxer.scope=sb-x", "--allow-host registry-1.docker.io", "--cpus 2", "--mem 1024", "exec --name sb-x -i -e BOXER_INSIDE=1 -w /workspace --", "delete -n sb-x --force --cascade",
		// A workload that never exits, not the image's CMD: see Create.
		"-- sh -c while :; do sleep 3600; done"} {
		if !strings.Contains(s, want) {
			t.Errorf("smolvm never invoked with %q\nlog:\n%s", want, s)
		}
	}
	if strings.Contains(s, "--net") {
		t.Error("allowlist mode must not pass --net")
	}
}

func TestMissingBinaryMessage(t *testing.T) {
	c := vm.Client{Bin: "definitely-not-smolvm-xyz"}
	_, err := c.Version()
	if err == nil || !strings.Contains(err.Error(), "install") {
		t.Fatalf("want install hint, got %v", err)
	}
}

// Callers used to match substrings of a flattened message to tell smolvm's refusals apart. The
// typed error carries the verb, the exit code and what smolvm said, and the predicates are the
// only place those strings are known.
func TestTypedErrorAndPredicates(t *testing.T) {
	c, _ := vmtest.Install(t)
	vmtest.FailVerb(t, "machine create", "create machine: machine 'sb-x' already exists or is being created")
	err := c.Create(vm.CreateSpec{Name: "sb-x", Image: "alpine"})
	var ve *vm.Error
	if !errors.As(err, &ve) || ve.Verb != "machine" || ve.Code != 1 || !strings.Contains(ve.Stderr, "already exists") {
		t.Fatalf("typed error: %#v (%v)", ve, err)
	}
	if !vm.IsAlreadyExists(err) || vm.IsNotFound(err) || vm.IsNotRunning(err) {
		t.Fatalf("predicates disagree about %v", err)
	}
	vmtest.StopFailing(t, "machine create")

	// Stopping a machine that is not running is not an error, however smolvm phrases it.
	vmtest.FailVerb(t, "machine stop", "machine is not running")
	if err := c.Stop("sb-x"); err != nil {
		t.Fatalf("stopping a stopped machine: %v", err)
	}
	vmtest.FailVerb(t, "machine stop", "disk on fire")
	if err := c.Stop("sb-x"); err == nil {
		t.Fatal("a real stop failure must be reported")
	}
	vmtest.StopFailing(t, "machine stop")

	// A status that smolvm cannot answer is an error, not "the machine is absent".
	vmtest.FailVerb(t, "machine status", "daemon not reachable")
	if _, ok, err := c.Status("sb-x"); err == nil || ok {
		t.Fatalf("broken status: %v %v", ok, err)
	}
	vmtest.StopFailing(t, "machine status")

	// A transport failure looks exactly like a guest command that exited non-zero, so the text is
	// the only signal; the probes depend on this.
	if !vm.TransportFailure("Error: connection closed") || vm.TransportFailure("no such file") {
		t.Fatal("TransportFailure")
	}
}

// The fake models more than one machine, and its image and version are what the tests say.
func TestFakeModelsSeveralMachines(t *testing.T) {
	c, _ := vmtest.Install(t)
	vmtest.SetVersion(t, "smolvm 9.9.9")
	vmtest.SetImage(t, "ubuntu:24.04")
	for _, n := range []string{"sb-a", "sb-b"} {
		if err := c.Create(vm.CreateSpec{Name: n, Labels: map[string]string{"boxer.scope": n}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Start("sb-a"); err != nil {
		t.Fatal(err)
	}
	owned, err := vm.Owned(c)
	if err != nil || len(owned) != 2 {
		t.Fatalf("owned: %v %v", owned, err)
	}
	a, _, _ := c.Status("sb-a")
	b, _, _ := c.Status("sb-b")
	if !a.Running() || b.Running() || a.Image != "ubuntu:24.04" {
		t.Fatalf("machines are independent: %+v %+v", a, b)
	}
	if v, _ := c.Version(); v != "smolvm 9.9.9" {
		t.Fatalf("version: %s", v)
	}
	if err := c.Delete("sb-a"); err != nil {
		t.Fatal(err)
	}
	if owned, _ := vm.Owned(c); len(owned) != 1 || owned[0].Name != "sb-b" {
		t.Fatalf("after delete: %v", owned)
	}
}

// DataDir is where a machine's disks live, and it is the only way to measure what a sandbox costs
// on disk. A machine that does not exist has no directory, which is "unknown" to the caller rather
// than an empty path it might then walk.
func TestDataDir(t *testing.T) {
	vmtest.Install(t)
	c := vm.New()
	if err := c.Create(vm.CreateSpec{Name: "sb-data", Labels: map[string]string{"boxer.scope": "sb-data"}}); err != nil {
		t.Fatal(err)
	}
	dir, err := c.DataDir("sb-data")
	if err != nil || dir == "" {
		t.Fatalf("a live machine has a data directory: %q %v", dir, err)
	}
	if _, err := c.DataDir("sb-nosuchmachine"); err == nil {
		t.Fatal("a machine that does not exist has no data directory")
	}
}

// Branching is the one smolvm verb with real preconditions: the source must have been started
// --branchable, and the children's names are read back from the machine list rather than parsed
// out of stdout, whose format is not a contract.
func TestBranchRequiresABranchableSourceAndNamesItsChildren(t *testing.T) {
	c, log := vmtest.Install(t)
	if err := c.Create(vm.CreateSpec{Name: "sb-p", Image: "alpine", Labels: map[string]string{"boxer.scope": "sb-p"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start("sb-p"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Branch(vm.BranchSpec{From: "sb-p", NamePrefix: "sb-p-f", Count: 1}); err == nil {
		t.Fatal("an ordinary start cannot be branched from")
	}
	if err := c.StartBranchable("sb-p"); err != nil {
		t.Fatal(err)
	}
	names, err := c.Branch(vm.BranchSpec{From: "sb-p", NamePrefix: "sb-p-f", Count: 2, SecretEnv: []string{"TOK=TOK"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || names[0] != "sb-p-f1" || names[1] != "sb-p-f2" {
		t.Fatalf("children: %v", names)
	}
	for _, n := range names {
		if m, ok, _ := c.Status(n); !ok || !m.Running() {
			t.Fatalf("a branch child starts from its parent's running state: %+v", m)
		}
	}
	b, _ := os.ReadFile(log)
	// One named branch per child, never a --count/--name-prefix batch: a batch waits for the
	// source workload to run smolvm-branch-ready and gives up after ten minutes when — as in
	// every ordinary sandbox — nothing ever does.
	if !strings.Contains(string(b), "machine branch --from sb-p -n sb-p-f1 --secret-env TOK=TOK") {
		t.Fatalf("branch flags:\n%s", b)
	}
	if strings.Contains(string(b), "--count") || strings.Contains(string(b), "--name-prefix") {
		t.Fatalf("a batch branch would hang against a real source:\n%s", b)
	}
	// A stop takes branchability away, because the memfd and the control socket go with it.
	if err := c.Stop("sb-p"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start("sb-p"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Branch(vm.BranchSpec{From: "sb-p", NamePrefix: "sb-p-g", Count: 1}); err == nil {
		t.Fatal("branchability must not survive a stop")
	}
}

// Egress denials are the only record of why an allowlisted guest could not reach a host.
func TestEgressDenials(t *testing.T) {
	c, _ := vmtest.Install(t)
	if err := c.Create(vm.CreateSpec{Name: "sb-u", Image: "alpine", Volumes: []string{"/wt:/workspace"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start("sb-u"); err != nil {
		t.Fatal(err)
	}
	// No denials recorded: an empty list, not an error.
	evs, err := c.Egress("sb-u", 10)
	if err != nil || len(evs) != 0 {
		t.Fatalf("egress: %v %v", evs, err)
	}
	// The real schema, from smolvm 1.16.1: every event is a denial, a blocked lookup names the
	// host and a blocked connection names host:port.
	vmtest.SetEgress(t, `[{"timestamp":"2026-09-21T11:14:14Z","operation":"resolve","dest":"registry.npmjs.org"},
	                      {"timestamp":"2026-09-21T11:14:23Z","operation":"connect","dest":"1.1.1.1:80"}]`)
	evs, err = c.Egress("sb-u", 10)
	if err != nil || len(evs) != 2 {
		t.Fatalf("egress: %+v %v", evs, err)
	}
	if evs[0].Host() != "registry.npmjs.org" || evs[1].Host() != "1.1.1.1" {
		t.Fatalf("a host is the destination without its port: %q %q", evs[0].Host(), evs[1].Host())
	}
}

// An exec carries a timeout and a secret by name; the value is never in the argv.
func TestExecPassesTimeoutAndSecretsByName(t *testing.T) {
	c, log := vmtest.Install(t)
	if err := c.Create(vm.CreateSpec{Name: "sb-e", Image: "alpine"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start("sb-e"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOK", "hunter2")
	var buf bytes.Buffer
	code, err := c.Exec(vm.ExecOpts{
		Name: "sb-e", SecretEnv: []string{"TOK=TOK"}, Timeout: 90 * time.Second,
		Stdin: strings.NewReader(""), Stdout: &buf, Stderr: &buf,
	}, "sh", "-c", "echo $TOK")
	out := buf.String()
	if err != nil || code != 0 || strings.TrimSpace(out) != "hunter2" {
		t.Fatalf("exec: %q %d %v", out, code, err)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "--timeout 1m30s") {
		t.Fatalf("timeout flag:\n%s", b)
	}
	if strings.Contains(string(b), "hunter2") {
		t.Fatalf("a secret value must never reach the argv:\n%s", b)
	}
}

// The sentinels are the wire between a backend and the rest of boxer, so two things have to hold:
// the predicates answer through errors.Is rather than through a substring the caller knows, and
// smolvm's real wording maps onto the condition it actually means. Every string here is one
// smolvm 1.16.1 produced; if a future version rephrases one, this is what notices, and the fix is
// in classifySmolvm rather than scattered through internal/box.
func TestSmolvmWordingMapsOntoTheConditionItMeans(t *testing.T) {
	c, _ := vmtest.Install(t)
	for _, tc := range []struct {
		said string
		want error
	}{
		{"vm not found: sb-7e1852e4a3c3", vm.ErrNotFound},
		{"create machine: machine 'sb-x' already exists or is being created", vm.ErrAlreadyExists},
		{"database operation failed: reserve vm 'c2': database is locked", vm.ErrBusy},
		{"machine: Error: agent operation failed: prepare packed image storage: No such file or directory (os error 2)", vm.ErrBusy},
		{"agent operation failed: connect: machine 'sb-x' is not running.", vm.ErrNotRunning},
	} {
		vmtest.FailVerb(t, "machine status", tc.said)
		_, _, err := c.Status("sb-x")
		// Status swallows a missing machine by design, so ask Create for that one instead.
		if tc.want == vm.ErrNotFound {
			vmtest.StopFailing(t, "machine status")
			vmtest.FailVerb(t, "machine create", tc.said)
			err = c.Create(vm.CreateSpec{Name: "sb-x", Image: "alpine"})
			vmtest.StopFailing(t, "machine create")
		} else {
			vmtest.StopFailing(t, "machine status")
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%q\n  is   %v\n  want %v", tc.said, err, tc.want)
		}
	}
}

// A failure that is none of the named conditions must stay unclassified rather than being forced
// into the nearest one: "disk on fire" is not a missing machine, and a caller that retried it as
// one would loop.
func TestAnUnrecognisedFailureIsNotGuessedAt(t *testing.T) {
	c, _ := vmtest.Install(t)
	vmtest.FailVerb(t, "machine create", "disk on fire")
	err := c.Create(vm.CreateSpec{Name: "sb-x", Image: "alpine"})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, s := range []error{vm.ErrNotFound, vm.ErrAlreadyExists, vm.ErrBusy, vm.ErrNotRunning} {
		if errors.Is(err, s) {
			t.Errorf("classified %v as %v", err, s)
		}
	}
}

// A pack appears at its path only whole, and nothing else is left in the pack directory: other
// worktrees boot from any pack that exists there, and gc globs it.
func TestPackAppearsOnlyWhole(t *testing.T) {
	c, _ := vmtest.Install(t)
	dir := t.TempDir()
	stub := filepath.Join(dir, "env")
	got, err := c.Pack("alpine", stub)
	if err != nil || got != stub+".smolmachine" {
		t.Fatalf("pack: %q %v", got, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 || ents[0].Name() != "env.smolmachine" {
		t.Fatalf("only the pack may be left: %v", ents)
	}
	vmtest.FailVerb(t, "pack create", "disk full")
	if _, err := c.PackFromVM("sb-x", filepath.Join(dir, "other")); err == nil {
		t.Fatal("a failed pack must say so")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("a failed pack must leave nothing: %v", ents)
	}
}

// State never lands relative to the current directory: gc deletes from it.
func TestStateHomeIsAlwaysAbsolute(t *testing.T) {
	for _, env := range [][2]string{{"relative/state", "/home/x"}, {"", ""}, {"relative", ""}} {
		t.Setenv("XDG_STATE_HOME", env[0])
		t.Setenv("HOME", env[1])
		if got := vm.StateHome(); !filepath.IsAbs(got) {
			t.Fatalf("XDG_STATE_HOME=%q HOME=%q: %q", env[0], env[1], got)
		}
	}
	t.Setenv("XDG_STATE_HOME", "/abs/state")
	if got := vm.StateHome(); got != "/abs/state" {
		t.Fatal(got)
	}
}

// A runtime CLI ended by a signal has not reported the command's status: that is a backend failure,
// never the command exiting -1.
func TestASignalledCLIIsABackendFailure(t *testing.T) {
	c, _ := vmtest.Install(t)
	vmtest.KillExecOnce(t)
	var out bytes.Buffer
	code, err := c.Exec(vm.ExecOpts{Name: "sb-x", Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out}, "true")
	if err == nil || code < 0 {
		t.Fatalf("code %d err %v", code, err)
	}
}

// smolvm reports its own failure last. A guest line in the middle of the output that happens to
// read like one is the guest's, and its exit code is the command's.
func TestOnlySmolvmsLastLineIsItsOwn(t *testing.T) {
	if vm.SmolvmFailureForTest("Error: hyper: connection closed before message completed\n2 tests failed\n") != "" {
		t.Error("a guest's line was taken for smolvm's")
	}
	if vm.SmolvmFailureForTest("output\nError: agent operation failed: connection closed\n") == "" {
		t.Error("smolvm's own last line was missed")
	}
}

// A failed smolvm verb is reported by its "Error:" lines, not by the progress line it printed
// last: a failed create was once recorded as "Extracting .smolmachine assets...".
func TestSmolvmsErrorIsNotItsNarration(t *testing.T) {
	c, _ := vmtest.Install(t)
	vmtest.FailVerb(t, "machine create", "bad volume spec\nExtracting .smolmachine assets...")
	err := c.Create(vm.CreateSpec{Name: "sb-n", Image: "alpine"})
	if err == nil || !strings.Contains(err.Error(), "Error: bad volume spec") || strings.Contains(err.Error(), "Extracting") {
		t.Fatalf("got %v", err)
	}
	if got := vm.SmolvmFailureForTest("out\nError: agent operation failed: connection closed\nCleaning up...\n"); !strings.HasPrefix(got, "Error: agent") {
		t.Fatalf("exec failure behind narration: %q", got)
	}
}

// smolvm's argument parser says "error:" in lowercase and then "For more information, try
// '--help'.", and the failure was recorded as that last line.
func TestSmolvmsArgumentErrorIsKept(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "smolvm")
	script := "#!/bin/sh\nprintf \"error: invalid value '1' for '--cpus <N>': too few\\n\\nFor more information, try '--help'.\\n\" >&2\nexit 2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	err := vm.Client{Bin: bin}.Start("sb-0123456789ab")
	if err == nil || !strings.Contains(err.Error(), "error: invalid value '1'") || strings.Contains(err.Error(), "--help") {
		t.Fatalf("got %v", err)
	}
}

// smolvm takes no address in a forward and refused the whole create in its argument parser. The
// create is refused first, as unsupported, and asks smolvm nothing; a forward with no address is
// taken.
func TestSmolvmRefusesAnAddressInAForward(t *testing.T) {
	c, log := vmtest.Install(t)
	for _, p := range []string{"127.0.0.1:18090:8090", "[::1]:18090:8090", "0.0.0.0:18090:8090/tcp"} {
		err := c.Create(vm.CreateSpec{Name: "sb-0123456789ab", Image: "alpine", Ports: []string{p}})
		if !errors.Is(err, vm.ErrUnsupported) || !strings.Contains(err.Error(), p) {
			t.Fatalf("%s: %v", p, err)
		}
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "machine create") {
		t.Fatalf("smolvm was asked anyway:\n%s", b)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(free.Addr().(*net.TCPAddr).Port)
	_ = free.Close()
	if err := c.Create(vm.CreateSpec{Name: "sb-0123456789ab", Image: "alpine", Ports: []string{port + ":8090", "auto:3000"}}); err != nil {
		t.Fatal(err)
	}
	if vm.RefusePorts(vm.NewDocker("docker"), []string{"[::1]:18090:8090"}) != nil {
		t.Fatal("docker takes an address in a forward")
	}
}

// packMachines points the user cache directory, where smolvm keeps machine disks, at a temporary
// one and returns smolvm's machine directory inside it.
func packMachines(t *testing.T) string {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "Library", "Caches"))
	vms := filepath.Join(home, "Library", "Caches", "smolvm", "vms")
	if err := os.MkdirAll(vms, 0o755); err != nil {
		t.Fatal(err)
	}
	return vms
}

// An interrupted pack stops the throwaway machine smolvm booted for it, which outlives the CLI
// and which no listing shows, and says it was interrupted rather than failing over to a pull.
func TestAnInterruptedPackLeavesNoMachine(t *testing.T) {
	c, log := vmtest.Install(t)
	vms := packMachines(t)
	t.Setenv("FAKE_PACK_VMS", vms)
	t.Setenv("FAKE_PACK_SLEEP", "5")
	done := make(chan error, 1)
	go func() {
		_, err := c.Pack("alpine", filepath.Join(t.TempDir(), "p"))
		done <- err
	}()
	// Generous: under `go test -race -count=3 ./...` the fake once took over two seconds to get
	// here, and the test failed on a host that was only busy.
	for deadline := time.Now().Add(30 * time.Second); ; {
		if m, _ := filepath.Glob(filepath.Join(vms, "*", "name")); len(m) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake never booted its pack machine")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := <-done
	var intr *vm.Interrupted
	if !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM {
		t.Fatalf("want an interruption, got %v", err)
	}
	if left, _ := os.ReadDir(vms); len(left) != 0 {
		t.Fatalf("the pack machine's directory is still there: %v", left)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "machine stop -n pack-") {
		t.Fatalf("the pack machine was not stopped:\n%s", b)
	}
}

// An interrupt that lands while Pack sweeps old pack machines, before smolvm is started, is
// caught too: the caller already holds the pack lock, and a boxer the signal killed outright left
// it behind with the scope's state.
func TestAnInterruptDuringTheSweepIsCaught(t *testing.T) {
	c, log := vmtest.Install(t)
	packMachines(t)
	defer vm.SwapProcessesForTest(func() ([]byte, error) {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(50 * time.Millisecond) // signals are delivered asynchronously
		return nil, nil
	}, func(int) error { return nil })()
	_, err := c.Pack("alpine", filepath.Join(t.TempDir(), "p"))
	var intr *vm.Interrupted
	if !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM {
		t.Fatalf("want an interruption, got %v", err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "pack create") {
		t.Fatalf("the pack went ahead after the interrupt:\n%s", b)
	}
}

// A pack machine whose `pack create` is gone is reclaimed; one whose creator is alive, and any
// other machine, are not.
func TestOrphanedPackMachinesAreReclaimed(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	for dir, name := range map[string]string{
		"a": fmt.Sprintf("pack-%d-1", dead.Process.Pid),
		"b": fmt.Sprintf("pack-%d-1", os.Getpid()),
		"c": "sb-0123456789ab",
	} {
		if err := os.MkdirAll(filepath.Join(vms, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vms, dir, "name"), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A dry run names what it would reclaim and touches nothing: `gc --dry-run` lists it.
	dry := c.ReclaimPackMachines(true)
	if _, err := os.Stat(filepath.Join(vms, "a")); err != nil || len(dry) != 1 {
		t.Fatalf("dry run: %v, and reported %v", err, dry)
	}
	got := c.ReclaimPackMachines(false)
	if len(got) != 1 || got[0] != fmt.Sprintf("pack-%d-1", dead.Process.Pid) || got[0] != dry[0] {
		t.Fatalf("reclaimed %v", got)
	}
	for dir, want := range map[string]bool{"a": false, "b": true, "c": true} {
		if _, err := os.Stat(filepath.Join(vms, dir)); (err == nil) != want {
			t.Errorf("%s: present=%v, want %v", dir, err == nil, want)
		}
	}
}

// A smolvm boot process left running after its machine directory was deleted is ended; one whose
// machine still exists, one with a live parent, and anything else on the host are not.
func TestHeadlessBootProcessesAreEnded(t *testing.T) {
	c, _ := vmtest.Install(t)
	vms := packMachines(t)
	if err := os.MkdirAll(filepath.Join(vms, "alive"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := func(dir string) string { return filepath.Join(vms, dir, "boot-config.json") }
	ps := strings.Join([]string{
		"101 1 /x/smolvm-bin _boot-vm " + cfg("gone"),
		"102 1 /x/smolvm-bin _boot-vm " + cfg("alive"),
		"103 77 /x/smolvm-bin _boot-vm " + cfg("gone2"),
		"104 1 /x/smolvm-bin _boot-vm /elsewhere/gone/boot-config.json",
		"105 1 /usr/bin/something " + cfg("gone"),
	}, "\n")
	var ended []int
	defer vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(pid int) error { ended = append(ended, pid); return nil })()
	if dry := c.ReclaimPackMachines(true); len(ended) != 0 || len(dry) != 1 {
		t.Fatalf("a dry run ended %v and reported %v", ended, dry)
	}
	got := c.ReclaimPackMachines(false)
	if len(ended) != 1 || ended[0] != 101 || len(got) != 1 {
		t.Fatalf("ended %v, reported %v", ended, got)
	}
}

// The boot-config path is everything after `_boot-vm`, so a cache under a home directory with a
// space in it is still swept. Split on whitespace, its last field was half a path and never
// matched.
func TestHeadlessBootProcessesUnderAPathWithASpace(t *testing.T) {
	c, _ := vmtest.Install(t)
	home := filepath.Join(t.TempDir(), "Jane Doe")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "Library", "Caches"))
	vms := filepath.Join(home, "Library", "Caches", "smolvm", "vms")
	if err := os.MkdirAll(filepath.Join(vms, "alive"), 0o755); err != nil {
		t.Fatal(err)
	}
	ps := strings.Join([]string{
		"101 1 /x/smolvm-bin _boot-vm " + filepath.Join(vms, "gone", "boot-config.json"),
		"102 1 /x/smolvm-bin _boot-vm " + filepath.Join(vms, "alive", "boot-config.json"),
	}, "\n")
	var ended []int
	defer vm.SwapProcessesForTest(func() ([]byte, error) { return []byte(ps), nil },
		func(pid int) error { ended = append(ended, pid); return nil })()
	if got := c.ReclaimPackMachines(false); len(ended) != 1 || ended[0] != 101 || len(got) != 1 {
		t.Fatalf("ended %v, reported %v", ended, got)
	}
}

// smolvm's `exec -i` spins forever on a /dev/null stdin, which is what an agent's shell gives
// every command. The guest gets an empty pipe instead; real input still arrives as it was.
func TestExecNeverHandsSmolvmDevNull(t *testing.T) {
	c, _ := vmtest.Install(t)
	if err := errors.Join(c.Create(vm.CreateSpec{Name: "sb-in", Image: "alpine"}), c.Start("sb-in")); err != nil {
		t.Fatal(err)
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	file := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(file, []byte("from a file"), 0o644); err != nil {
		t.Fatal(err)
	}
	regular, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer regular.Close()
	for _, tc := range []struct {
		name  string
		stdin io.Reader
		want  string
	}{
		{"devnull", null, "pipe:"},
		{"nil", nil, "pipe:"},
		{"reader", strings.NewReader("piped"), "pipe:piped"},
		{"file", regular, "file:from a file"},
	} {
		var out bytes.Buffer
		code, err := c.Exec(vm.ExecOpts{Name: "sb-in", Stdin: tc.stdin, Stdout: &out, Stderr: &out},
			"sh", "-c", "if [ -p /dev/stdin ]; then printf pipe:; elif [ -f /dev/stdin ]; then printf file:; else printf other:; fi; cat")
		if err != nil || code != 0 || out.String() != tc.want {
			t.Errorf("%s: %q %d %v, want %q", tc.name, out.String(), code, err, tc.want)
		}
	}
}

func TestUntestedSmolvm(t *testing.T) {
	for v, want := range map[string]string{
		"smolvm " + vm.OldestSmolvm: "", "smolvm " + vm.NewestSmolvm: "", "smolvm 1.20.0": "", "unreadable": "",
		"smolvm 1.9.9": "older", "smolvm 2.0.0": "newer",
	} {
		if got := vm.UntestedSmolvm(v); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", v, got, want)
		}
	}
}

// Without --enforce-sni the allowlist is one of addresses. The flag means nothing without hosts.
func TestEnforceSNIReachesSmolvm(t *testing.T) {
	c, log := vmtest.Install(t)
	for name, hosts := range map[string][]string{"with": {"example.com"}, "without": nil} {
		if err := c.Create(vm.CreateSpec{Name: name, Image: "alpine", Network: "allowlist", AllowHosts: hosts, EnforceSNI: true}); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(log)
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, "machine create") && strings.Contains(line, "--enforce-sni") != strings.Contains(line, "-n with ") {
			t.Errorf("%s", line)
		}
	}
}
