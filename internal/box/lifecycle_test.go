package box

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func lifecycleEnv(t *testing.T, toml string) (*Env, string) {
	t.Helper()
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+toml)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	return e, log
}

// A recreate whose new image cannot be had keeps the sandbox it has. It used to delete it first,
// and the create after the delete failed with nothing in its place.
func TestARecreateKeepsTheSandboxWhenTheImageCannotBeHad(t *testing.T) {
	e, log := lifecycleEnv(t, "image = \"alpine\"\n")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	e.Cfg.Image = "fail-image" // the fake cannot pull or pack this one
	_, err := e.Ensure(true, true)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "CREATE_FAILED" || !strings.Contains(be.Reason, "fail-image") || !strings.Contains(be.Fix, "--recreate") {
		t.Fatalf("want a refusal naming the image, got %v", err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "machine delete") {
		t.Fatalf("the working sandbox was deleted for an image that cannot be had:\n%s", b)
	}
	if _, ok, _ := e.Exists(); !ok {
		t.Fatal("the sandbox is gone")
	}
}

// Interrupting setup stops it in the guest and is an interruption, not SETUP_FAILED, and nothing
// records the setup as done or failed, so the next command runs it again.
func TestAnInterruptedSetupRunsAgainOnTheNextCommand(t *testing.T) {
	flags := t.TempDir()
	first, again := filepath.Join(flags, "first"), filepath.Join(flags, "again")
	// The fake runs the line in place of smolvm, so its parent is this process: the TERM it sends
	// is the one a person would. The second time it just records that it ran.
	line := "if [ -f " + first + " ]; then touch " + again + "; else touch " + first + "; kill -TERM $PPID; exec sleep 5; fi"
	e, log := lifecycleEnv(t, "setup = [\""+strings.ReplaceAll(line, `"`, `\"`)+"\"]\n")
	_, err := e.Ensure(true, false)
	var be *Error
	var intr *vm.Interrupted
	if !errors.As(err, &be) || be.Cause != "INTERRUPTED" || !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM {
		t.Fatalf("want an interruption, got %v", err)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "boxer-stop BOXER_RUN=") {
		t.Fatalf("the setup was not stopped in the guest:\n%s", b)
	}
	if _, err := e.Ensure(true, false); err != nil { // what the next `run` does
		t.Fatal(err)
	}
	if _, err := os.Stat(again); err != nil {
		t.Fatal("the interrupted setup did not run again on the next command")
	}
}

// up does not report a sandbox up whose last `ready` failed: it waits for ready again. run does
// not, so a service that never comes up does not hold every command for ready_timeout.
func TestUpWaitsForReadyAgainAfterNotReady(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "ready")
	e, log := lifecycleEnv(t, "ready = \"test -f "+flag+"\"\nready_timeout = \"200ms\"\n")
	var be *Error
	if _, err := e.Ensure(true, false); !errors.As(err, &be) || be.Cause != "NOT_READY" {
		t.Fatalf("want NOT_READY, got %v", err)
	}
	before, _ := os.ReadFile(log)
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatalf("run must not wait for ready again: %v", err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b[len(before):]), "test -f "+flag) {
		t.Fatal("run probed ready again")
	}
	e.RetryFailedSetup() // what `up` does
	if _, err := e.Ensure(true, false); !errors.As(err, &be) || be.Cause != "NOT_READY" {
		t.Fatalf("up reported a sandbox up whose ready still fails: %v", err)
	}
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if provisioned(e.Scope.Key) != "ok" {
		t.Fatalf("provisioned %q once ready passed", provisioned(e.Scope.Key))
	}
}

// A `start` list changed under a running sandbox launches nothing until a restart, and says so
// until one has.
func TestAChangedStartListNamesRestart(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e.Stderr = &out
	e.Cfg.Start = []string{"echo serving"}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "`start` list changed") || !strings.Contains(out.String(), "fix: boxer restart") {
		t.Fatalf("no hint that start changed: %q", out.String())
	}
	if err := e.RestartServices(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("still warning after the restart: %q", out.String())
	}
}

// The egress fix on a failed run includes the recreate the allowlist needs, as setup's does.
func TestTheRunEgressFixNamesTheRecreate(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	refused := `sleep 0.5; echo '[{"timestamp":"2099-01-01T00:00:00Z","operation":"resolve","dest":"registry.npmjs.org"}]' > "$FAKE_STATE.egress"; exit 1`
	var errb bytes.Buffer
	if _, err := e.Run([]string{"sh", "-c", refused}, RunOpts{Stdin: strings.NewReader(""), Stderr: &errb}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errb.String(), `fix: add "registry.npmjs.org" to network.allow_hosts in boxer.toml, ask the person running boxer to approve it with `+"`boxer trust`"+`, then: boxer up --recreate`) {
		t.Fatalf("stderr: %s", errb.String())
	}
}

// A program smolvm cannot find is one line, boxer's, not smolvm's raw one and then boxer's.
// Stderr is held back only while it could be smolvm's line: anything else, a prompt with no
// newline included, passes the moment it arrives.
func TestAMissingProgramIsOneLine(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghostprog"), []byte("#!/bin/sh\necho 'executable file `ghostprog` not found in $PATH: No such file or directory' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e, _ := lifecycleEnv(t, "")
	var out, errb bytes.Buffer
	code, err := e.Run([]string{"ghostprog"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
	if err != nil || code != 127 || !strings.HasPrefix(errb.String(), "boxer: ghostprog: command not found in the sandbox\nboxer: ghostprog is installed on this machine") ||
		strings.Contains(errb.String(), "executable file") {
		t.Fatalf("%d %v %q", code, err, errb.String())
	}
	errb.Reset()
	mine := "echo 'executable file `x` is mine' >&2; echo more >&2; exit 3"
	if code, _ := e.Run([]string{"sh", "-c", mine}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}); code != 3 ||
		errb.String() != "executable file `x` is mine\nmore\n" {
		t.Fatalf("a program's own stderr was changed: %d %q", code, errb.String())
	}
	var w bytes.Buffer
	n := &held{w: &w}
	if _, _ = n.Write([]byte("Password: ")); w.String() != "Password: " {
		t.Fatalf("a prompt was held back: %q", w.String())
	}
}

// waitForLog waits until the fake smolvm has been asked for verb.
func waitForLog(t *testing.T, log, verb string) {
	t.Helper()
	// Generous: under `go test -race ./...` on a loaded host, reaching a verb took seconds.
	for deadline := time.Now().Add(30 * time.Second); ; {
		if b, _ := os.ReadFile(log); strings.Contains(string(b), verb) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("smolvm was never asked to %s", verb)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A signal while a new sandbox started used to end boxer outright, between smolvm's create and
// the end of its start: the machine was left in state `created`, its boot process running and
// holding the forwarded ports, and nothing was printed. The signal is now caught, the sandbox the
// call began is deleted, and the refusal says INTERRUPTED, as an *Error a library caller can read.
func TestAnInterruptDuringTheStartRemovesTheNewSandbox(t *testing.T) {
	e, log := lifecycleEnv(t, "")
	// The test binary is kept alive whatever boxer does with the signal, so a boxer that does not
	// catch it fails this test rather than ending the run.
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	t.Setenv("FAKE_START_SLEEP", "3")
	done := make(chan error, 1)
	go func() {
		_, err := e.Ensure(true, false)
		done <- err
	}()
	waitForLog(t, log, "machine start")
	sent := time.Now()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := <-done
	// A SIGTERM is answered now, not once the start it arrived in has finished: whatever sent it
	// is waiting, and will not wait long.
	if took := time.Since(sent); took > 2*time.Second {
		t.Errorf("the SIGTERM waited %s for the start to finish", took)
	}
	defer func() { time.Sleep(3*time.Second - time.Since(sent)) }() // the abandoned fake start, before cleanup
	var be *Error
	var intr *vm.Interrupted
	if !errors.As(err, &be) || be.Cause != "INTERRUPTED" || !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM {
		t.Fatalf("want an INTERRUPTED refusal carrying SIGTERM, got %v", err)
	}
	if _, ok, _ := e.VM.Status(e.Scope.Key); ok {
		t.Fatal("the sandbox the interrupted call began is still there")
	}
	for _, p := range []string{filepath.Join(stateRoot(), "last-used", e.Scope.Key), filepath.Join(stateRoot(), "locks", e.Scope.Key)} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was left behind", p)
		}
	}
}

// `down` on a sandbox smolvm no longer lists still asks smolvm to delete it, which is what ends a
// boot process a killed create or start left holding the sandbox's ports (vm.Client.Delete).
func TestDownOfAnAbsentSandboxClearsWhatItLeft(t *testing.T) {
	e, log := lifecycleEnv(t, "")
	if err := e.Down(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "machine delete -n "+e.Scope.Key) {
		t.Fatalf("down of an absent sandbox did not clear it:\n%s", b)
	}
}

// After a NOT_READY, only `up` waits for ready again. A setup list changed since made every other
// command provision the sandbox again and then hold for ready_timeout, failing without running.
func TestRunDoesNotWaitForReadyAfterNotReady(t *testing.T) {
	e, _ := lifecycleEnv(t, "start = [\"true\"]\nready = \"false\"\nready_timeout = \"3s\"\nsetup = [\"echo one\"]\n")
	e.RetryFailedSetup() // as `up`
	if _, err := e.Ensure(true, false); err == nil {
		t.Fatal("ready cannot pass")
	}
	e.retry = false // as `run`
	e.Cfg.Setup = []string{"echo two"}
	began := time.Now()
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatalf("run waited on ready: %v", err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("run held for ready_timeout: %s", took)
	}
	if p := provisioned(e.Scope.Key); p != "unready" {
		t.Fatalf("the sandbox is %q, and ready has not passed", p)
	}
}

// A recreate onto a host port another process holds keeps the sandbox: it used to delete it, and
// the new one failed to start with the port in use, which left nothing.
func TestARecreateKeepsTheSandboxWhenAHostPortIsTaken(t *testing.T) {
	e, log := lifecycleEnv(t, "")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // the test's own listener
	_, port, _ := net.SplitHostPort(l.Addr().String())
	e.Cfg.Network.Ports = []string{port + ":8081"}
	_, err = e.Ensure(true, true)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "START_FAILED" || !strings.Contains(be.Reason, port) || !strings.Contains(be.Fix, port) {
		t.Fatalf("want START_FAILED naming port %s, got %v", port, err)
	}
	if _, ok, _ := e.VM.Status(e.Scope.Key); !ok {
		t.Fatal("the sandbox was deleted")
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "machine delete") {
		t.Fatalf("the sandbox was deleted:\n%s", b)
	}
}

// A sandbox whose fixed ports are recorded is not stopped to learn whether a busy port is its own:
// stopping it ended its in-flight commands and restarted its services, to answer a question its
// port.* labels already answer.
func TestARecreateDoesNotStopASandboxWhosePortsAreRecorded(t *testing.T) {
	free, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	e, log := lifecycleEnv(t, "[network]\nports = [\""+free+":8081\"]\n")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // the test's own listener
	_, port, _ := net.SplitHostPort(l.Addr().String())
	e.Cfg.Network.Ports = []string{free + ":8081", port + ":8082"}
	_, err = e.Ensure(true, true)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "START_FAILED" || !strings.Contains(be.Reason, port) {
		t.Fatalf("want START_FAILED naming port %s, got %v", port, err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "machine stop") || strings.Contains(string(b), "machine delete") {
		t.Fatalf("the sandbox was stopped or deleted to check a port:\n%s", b)
	}
}

// A machine this call made and could not start is deleted, rather than left in `created` holding
// its name, and the refusal still says why it would not start.
func TestAMachineThatWouldNotStartIsLeftForTheNextTry(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	vmtest.FailVerb(t, "machine start", "the hypervisor said no")
	_, err := e.Ensure(true, false)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "START_FAILED" || !strings.Contains(be.Reason, "the hypervisor said no") {
		t.Fatalf("want START_FAILED, got %v", err)
	}
	// Deleting it was tried and lost sandboxes: two boxers with different lock directories start
	// the same machine at once, and the one whose start failed deleted the other's booting VM.
	if _, ok, _ := e.VM.Status(e.Scope.Key); !ok {
		t.Fatal("the machine that would not start was deleted; another boxer may be starting it")
	}
}

// Which forwards are checked, and on which address: the sandbox's own ports and `auto:` are not.
func TestBusyHostPorts(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // the test's own listener
	_, p, _ := net.SplitHostPort(l.Addr().String())
	n, _ := strconv.Atoi(p)
	rng := strconv.Itoa(n-1) + "-" + p + ":8000-8001"
	// A wildcard listener: on macOS loopback can be bound over it, so binding alone said free and
	// `up --recreate` deleted the sandbox for a port it could not have.
	wild, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer wild.Close() //nolint:errcheck // the test's own listener
	w := strconv.Itoa(wild.Addr().(*net.TCPAddr).Port)
	for _, c := range []struct {
		spec []string
		own  map[string]string
		want string
	}{
		{[]string{p + ":80"}, nil, "127.0.0.1:" + p},
		{[]string{"127.0.0.1:" + p + ":80/tcp"}, nil, "127.0.0.1:" + p},
		{[]string{p}, nil, "127.0.0.1:" + p},
		{[]string{rng}, nil, "127.0.0.1:" + p},
		{[]string{p + ":80"}, map[string]string{"80": p}, ""}, // the sandbox's own
		{[]string{p + ":80/udp", "auto:80"}, nil, ""},
		{[]string{w + ":80"}, nil, "127.0.0.1:" + w},
		{[]string{"[::1]:" + w + ":83"}, nil, "[::1]:" + w},
	} {
		if got := strings.Join(busyHostPorts(c.spec, c.own), ","); got != c.want {
			t.Errorf("%v (own %v): busy %q, want %q", c.spec, c.own, got, c.want)
		}
	}
}

// closeOnLog closes l a moment after smolvm is first asked for verb, standing for a port that
// whatever held it gives up then.
func closeOnLog(t *testing.T, log, verb string, l net.Listener, after time.Duration) {
	t.Helper()
	go func() {
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if b, _ := os.ReadFile(log); strings.Contains(string(b), verb) {
				time.Sleep(after)
				break
			}
		}
		_ = l.Close()
	}()
}

// A recreate with unchanged ports waits for the deleted sandbox's own ports to be given up before
// it creates the new one. docker under OrbStack keeps listening on a removed container's forwards
// for half a second and more, and the create's port check failed about half the time.
func TestARecreateWaitsForTheOldSandboxsPortsToFree(t *testing.T) {
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	e, log := lifecycleEnv(t, "[network]\nports = [\""+port+":8081\"]\n")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	// The old sandbox's forward, which lingers a moment past its delete.
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	closeOnLog(t, log, "machine delete", l, 700*time.Millisecond)
	if _, err := e.Ensure(true, true); err != nil {
		t.Fatalf("the recreate failed on its own former port: %v", err)
	}
}

// A sandbox from before fixed forwards were labelled (boxer 1.4) labels only its `auto:` ports, so
// a busy fixed port may be its own: it is stopped to find out, as one with no labels at all was.
// Only having no labels at all counted, and such a sandbox was kept with its own port named as
// another process's.
func TestARecreateStopsAnOlderSandboxWhoseLabelsCannotSay(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("asks lsof who holds the port")
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	auto, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	e, log := lifecycleEnv(t, "[network]\nports = [\"auto:3000\", \""+port+":8081\"]\n")
	// Made as boxer 1.4 made it: its scope, and a label for the auto: port only.
	if err := e.VM.Create(vm.CreateSpec{Name: e.Scope.Key, Image: "alpine", Labels: map[string]string{
		vm.LabelPrefix + "scope": e.Scope.Key, vm.LabelPrefix + "root": e.Scope.Root, vm.LabelPrefix + "port.3000": auto}}); err != nil {
		t.Fatal(err)
	}
	if err := e.VM.Start(e.Scope.Key); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+port) // the sandbox's own forward, until it stops
	if err != nil {
		t.Fatal(err)
	}
	closeOnLog(t, log, "machine stop", l, 700*time.Millisecond)
	if _, err := e.Ensure(true, true); err != nil {
		t.Fatalf("the recreate refused the sandbox's own port: %v", err)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "machine stop") {
		t.Fatal("the sandbox was not stopped to learn whether the port was its own")
	}
}

// A forward with an address, which smolvm cannot publish, is refused as UNSUPPORTED before a
// recreate deletes the sandbox, and at create.
func TestSmolvmRefusesAnAddressedForwardBeforeItDeletes(t *testing.T) {
	e, log := lifecycleEnv(t, "")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	e.Cfg.Network.Ports = []string{"[::1]:18090:8090"}
	for _, recreate := range []bool{true, false} {
		if !recreate {
			if err := e.Down(); err != nil {
				t.Fatal(err)
			}
		}
		_, err := e.Ensure(true, recreate)
		var be *Error
		if !errors.As(err, &be) || be.Cause != "UNSUPPORTED" || !strings.Contains(be.Reason, "[::1]:18090:8090") {
			t.Fatalf("recreate %v: want UNSUPPORTED naming the forward, got %v", recreate, err)
		}
		if b, _ := os.ReadFile(log); recreate && strings.Contains(string(b), "machine delete") {
			t.Fatalf("the sandbox was deleted first:\n%s", b)
		}
	}
}

// Which busy ports a sandbox may hold itself for all its labels say.
func TestMayHold(t *testing.T) {
	labelled := vm.Machine{Labels: map[string]string{settingLabel + "ports": "x", vm.LabelPrefix + "port.8081": "18081"}}
	old := vm.Machine{Labels: map[string]string{vm.LabelPrefix + "port.3000": "40000"}}
	wide := "20000-20099:8000-8099"
	for _, c := range []struct {
		m     vm.Machine
		specs []string
		busy  string
		want  bool
	}{
		{labelled, []string{"18082:8082"}, "127.0.0.1:18082", false}, // a forward it was never given
		{old, []string{"18082:8082"}, "127.0.0.1:18082", true},       // labels from before fixed ones were
		{labelled, []string{wide}, "127.0.0.1:20050", true},          // a range too wide to label
	} {
		if got := mayHold(c.m, c.specs, []string{c.busy}); got != c.want {
			t.Errorf("%v with %v busy: mayHold %v, want %v", c.specs, c.busy, got, c.want)
		}
	}
}

// On a container backend, which binds a forward with no address on 127.0.0.1 only, another
// process holding one of the sandbox's own ports on [::] is busy: the new sandbox's check reached
// it on 127.0.0.1 after the old one was deleted. On smolvm, which binds [::1] too, it is not
// looked for, since the holder there is the sandbox.
func TestARecreateSeesAForeignDualStackHolderOfItsOwnPort(t *testing.T) {
	if !ipv6Loopback() {
		t.Skip("no IPv6 loopback")
	}
	wild, err := net.Listen("tcp", "[::]:0")
	if err != nil {
		t.Skip("no dual-stack listener here")
	}
	defer wild.Close() //nolint:errcheck // the test's own listener
	port := strconv.Itoa(wild.Addr().(*net.TCPAddr).Port)
	own := map[string]string{"8081": port}
	cfg := config.Defaults()
	cfg.Network.Ports = []string{port + ":8081"}
	docker := &Env{Cfg: cfg, VM: vm.NewDocker("docker")}
	if got := strings.Join(docker.busyForRecreate(own), ","); got != "[::1]:"+port {
		t.Fatalf("docker: busy %q, want the [::1] holder", got)
	}
	smolvm := &Env{Cfg: cfg, VM: vm.Client{}}
	if got := smolvm.busyForRecreate(own); len(got) != 0 {
		t.Fatalf("smolvm: busy %v, want none", got)
	}
}

// A refusal names each busy address with a verb that agrees, and both addresses whole when one
// port is busy on two.
func TestBusyPortsNamesEach(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:18090":                 "host port 18090 in network.ports is",
		"127.0.0.1:18090,127.0.0.1:18091": "host ports 18090 and 18091 in network.ports are",
		"127.0.0.1:18090,[::1]:18090":     "host ports 127.0.0.1:18090 and [::1]:18090 in network.ports are",
		"[::1]:1,127.0.0.1:2,127.0.0.1:3": "host ports [::1]:1, 2 and 3 in network.ports are",
	} {
		if got := busyPorts(strings.Split(in, ",")); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// Forwards and mounts written differently but meaning the same, and a host name in another case,
// are not drift; the resolver is not drift where the backend does not use it. Each of these
// warned on a real sandbox.
func TestDriftIgnoresEquivalentForwardsAndPaths(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	cfg := config.Defaults()
	cfg.Network.Mode = "allowlist"
	cfg.Network.AllowHosts = []string{"api.example.com"}
	cfg.Network.Ports = []string{"18081:8081"}
	cfg.Mounts = []string{"~/cache:/cache"}
	smolvm := vm.Client{}
	m := createdWith(&Env{Cfg: cfg, VM: smolvm})
	now := &Env{Cfg: cfg, VM: smolvm}
	for _, ports := range []string{"127.0.0.1:18081:8081", "18081:8081/tcp"} {
		for _, mount := range []string{"~/cache/:/cache", filepath.Join(home, "cache") + ":/cache", "~/x/../cache:/cache"} {
			now.Cfg.Network.Ports, now.Cfg.Mounts = []string{ports}, []string{mount}
			now.Cfg.Network.AllowHosts = []string{"API.Example.com"}
			if d := now.Drift(m); len(d) != 0 {
				t.Fatalf("ports %q, mount %q: drift %v for the same settings", ports, mount, d)
			}
		}
	}
	now.Cfg.Network.Ports, now.Cfg.Mounts = []string{"0.0.0.0:18081:8081"}, []string{"~/other:/cache"}
	if d := now.Drift(m); strings.Join(d, ",") != "mounts,ports" {
		t.Fatalf("drift %v, want mounts and ports", d)
	}
	docker := vm.NewDocker("docker")
	m = createdWith(&Env{Cfg: cfg, VM: docker})
	now = &Env{Cfg: cfg, VM: docker}
	now.Cfg.Network.DNS = "1.1.1.1"
	if d := now.Drift(m); len(d) != 0 {
		t.Fatalf("docker: drift %v for a resolver it never uses", d)
	}
	now = &Env{Cfg: cfg, VM: smolvm}
	m = createdWith(now)
	now.Cfg.Network.DNS = "1.1.1.1"
	if d := now.Drift(m); strings.Join(d, ",") != "network" {
		t.Fatalf("smolvm: drift %v, want network for a changed resolver", d)
	}
}

// smolvm does not name a program that is there and cannot be executed; it says only "open
// executable: ..." and exits 255. That is 126 with boxer's line, as on every other backend.
func TestANonExecutableProgramExits126(t *testing.T) {
	bin := t.TempDir()
	for name, why := range map[string]string{"noexec": "Permission denied", "adir": "Operation not permitted"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho 'open executable: "+why+"' >&2\nexit 255\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e, _ := lifecycleEnv(t, "")
	for _, prog := range []string{"noexec", "adir"} {
		var out, errb bytes.Buffer
		code, err := e.Run([]string{prog}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
		if err != nil || code != 126 || errb.String() != "boxer: "+prog+": not executable in the sandbox (a directory, or no execute permission)\n" {
			t.Fatalf("%s: %d %v %q", prog, code, err, errb.String())
		}
	}
}

// An image that cannot be pulled leaves no pack lock behind: the pack was never written.
func TestAFailedPullLeavesNoPackLock(t *testing.T) {
	e, _ := lifecycleEnv(t, "image = \"fail-image\"\n")
	if _, err := e.Ensure(true, false); err == nil {
		t.Fatal("the fake cannot pull fail-image")
	}
	if locks, _ := filepath.Glob(filepath.Join(PackDir(), "*.lock")); len(locks) != 0 {
		t.Fatalf("pack locks left: %v", locks)
	}
}

// An interrupted step waits for its stop in the sandbox, but not for ever and not past a second
// signal: a sandbox that no longer answered held boxer until it was killed.
func TestTheStopOfAnInterruptedStepIsBounded(t *testing.T) {
	// The test binary is kept alive whatever boxer does with the second signal.
	keep := make(chan os.Signal, 2)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	for _, c := range []struct {
		name, says string
		second     bool
	}{
		{"timeout", "did not finish", false},
		{"second signal", "second signal", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer func(was time.Duration) { stopRunTimeout = was }(stopRunTimeout)
			if !c.second {
				stopRunTimeout = 500 * time.Millisecond
			}
			e, log := lifecycleEnv(t, "setup = [\"kill -TERM $PPID; exec sleep 5\"]\n")
			t.Setenv("FAKE_STOP_SLEEP", "3")
			done := make(chan error, 1)
			go func() {
				_, err := e.Ensure(true, false)
				done <- err
			}()
			waitForLog(t, log, "boxer-stop")
			stopping := time.Now()
			// The abandoned stop is still the fake's to finish, in this test's directories, which
			// are removed only after it has.
			t.Cleanup(func() { time.Sleep(time.Until(stopping.Add(4 * time.Second))) })
			if c.second {
				if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			err := <-done
			var be *Error
			if !errors.As(err, &be) || be.Cause != "INTERRUPTED" || !strings.Contains(be.Reason, c.says) {
				t.Fatalf("want an INTERRUPTED refusal saying %q, got %v", c.says, err)
			}
			if took := time.Since(stopping); took > 2*time.Second {
				t.Fatalf("boxer waited %s on a stop that does not finish", took)
			}
		})
	}
}

// A second signal a guest step has answered, read by the watch only after the step returned, is
// not a reason to exit: it ended boxer with 143 in the middle of its cleanup, and under load it
// ended the test binary running TestTheStopOfAnInterruptedStepIsBounded.
func TestASecondSignalTheStepAnsweredIsNotActedOnAgain(t *testing.T) {
	s := watchSignals(io.Discard)
	defer s.stop()
	s.ch <- syscall.SIGTERM // the first, which the step stopped on
	<-s.fired
	s.answer() // the step read the second and returned
	s.ch <- syscall.SIGTERM
	for deadline := time.Now().Add(5 * time.Second); s.answered.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the watch never read the second signal")
		}
	}
	// Had it exited, this process would be gone.
}

// interruptReady starts what call does, waits until the `ready` command has been tried, and sends
// sig. The test binary keeps a handler of its own, so a boxer that does not catch the signal
// fails the test rather than ending the run.
func interruptReady(t *testing.T, e *Env, sig syscall.Signal, call func() error) (time.Duration, error) {
	t.Helper()
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, sig)
	defer signal.Stop(keep)
	mark := filepath.Join(t.TempDir(), "probed")
	e.Cfg.Ready = "touch " + mark + "; false"
	e.Cfg.ReadyTimeout = "60s"
	done := make(chan error, 1)
	go func() { done <- call() }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ready was never tried")
		}
	}
	sent := time.Now()
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		return time.Since(sent), err
	case <-time.After(20 * time.Second):
		t.Fatal("the signal was ignored: still waiting for ready")
	}
	return 0, nil
}

// A signal during the ready wait was ignored, and `up` waited out ready_timeout and exited 0, or
// ended boxer between two probes with nothing said. It ends the wait now, and a sandbox this call
// created is deleted as an interrupted create's is.
func TestAnInterruptDuringTheReadyWaitRemovesTheNewSandbox(t *testing.T) {
	e, _ := lifecycleEnv(t, "start = [\"true\"]\n")
	e.RetryFailedSetup() // as `up`
	took, err := interruptReady(t, e, syscall.SIGINT, func() error { _, err := e.Ensure(true, false); return err })
	var be *Error
	var intr *vm.Interrupted
	if !errors.As(err, &be) || be.Cause != "INTERRUPTED" || !errors.As(err, &intr) || intr.Signal != syscall.SIGINT ||
		!strings.Contains(be.Reason, "ready") || !strings.Contains(be.Reason, "removed") {
		t.Fatalf("want an INTERRUPTED refusal naming the ready wait, got %v", err)
	}
	if took > 3*time.Second {
		t.Errorf("the interrupt took %s to act on", took)
	}
	if _, ok, _ := e.VM.Status(e.Scope.Key); ok {
		t.Fatal("the sandbox this call created is still there")
	}
}

// A sandbox that was there before is left as it was: `restart` interrupted in its ready wait
// keeps the sandbox, and says it was interrupted rather than waiting out ready_timeout.
func TestAnInterruptDuringRestartKeepsTheSandbox(t *testing.T) {
	e, _ := lifecycleEnv(t, "start = [\"true\"]\n")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	_, err := interruptReady(t, e, syscall.SIGTERM, e.RestartServices)
	var be *Error
	var intr *vm.Interrupted
	if !errors.As(err, &be) || be.Cause != "INTERRUPTED" || !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM || strings.Contains(be.Reason, "removed") {
		t.Fatalf("want an INTERRUPTED refusal that kept the sandbox, got %v", err)
	}
	if _, ok, _ := e.VM.Status(e.Scope.Key); !ok {
		t.Fatal("restart deleted a sandbox it did not create")
	}
}

// A second signal ends boxer. The first was held in a one-slot channel until the next checkpoint,
// so the second was dropped and Ctrl-C did nothing at all. Run in a child, since it exits.
func TestASecondSignalEndsBoxer(t *testing.T) {
	if os.Getenv("BOXER_TEST_SECOND_SIGNAL") == "1" {
		s := watchSignals(os.Stderr)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		for s.caught() == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestASecondSignalEndsBoxer$")
	child.Env = append(os.Environ(), "BOXER_TEST_SECOND_SIGNAL=1")
	out, err := child.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 130 || !strings.Contains(string(out), "interrupted again") {
		t.Fatalf("a second SIGINT did not end boxer with 130: %v\n%s", err, out)
	}
}

// A task's timeout exited 124 on smolvm with no boxer line, and left the command running in the
// guest; the docs said 137. At the deadline boxer now stops everything the run started by its
// marker, says so, and exits 124 on every backend.
func TestATaskTimeoutStopsTheCommandAndSaysSo(t *testing.T) {
	e, log := lifecycleEnv(t, "")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	began := time.Now()
	code, err := e.Run([]string{"sleep", "3"}, RunOpts{Timeout: time.Second, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: &errb})
	if err != nil || code != ExitTimedOut {
		t.Fatalf("exit %d, %v; want %d", code, err, ExitTimedOut)
	}
	if !strings.Contains(errb.String(), "boxer: timed out after 1s (the timeout this run was given)") {
		t.Fatalf("no boxer line names the timeout, or it names a task when there is none:\n%s", errb.String())
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "boxer-stop BOXER_RUN=") || !strings.Contains(string(b), " KILL") {
		t.Fatalf("the command was not stopped in the guest:\n%s", b)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("took %s", took)
	}
	errb.Reset()
	if code, _ := e.Run([]string{"sleep", "3"}, RunOpts{Timeout: time.Second, Task: "slow", Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: &errb}); code != ExitTimedOut ||
		!strings.Contains(errb.String(), "(task slow's timeout)") {
		t.Fatalf("a task's timeout must name the task: exit %d\n%s", code, errb.String())
	}
}

// A command the backend ended at its timeout returns then, plus the kill: the exec that had
// already returned was waited for again, for five seconds, and a three second timeout took eight.
func TestATimedOutCommandReturnsWithinTheKillsGrace(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	// smolvm ends its own CLI at the timeout with 124; the fake stands for it, and marks the moment.
	ended := filepath.Join(t.TempDir(), "ended")
	code, err := e.Run([]string{"sh", "-c", "sleep 1; touch " + ended + "; exit 124"}, RunOpts{Timeout: time.Second, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard})
	if err != nil || code != ExitTimedOut {
		t.Fatalf("exit %d, %v; want %d", code, err, ExitTimedOut)
	}
	st, serr := os.Stat(ended)
	if serr != nil {
		t.Fatal(serr)
	}
	// Measured from the command's end, so a slow host's exec start-up does not count.
	if after := time.Since(st.ModTime()); after > vm.KillAfter+500*time.Millisecond {
		t.Fatalf("returned %s after the command ended, past the kill's %s", after, vm.KillAfter)
	}
}

// A command whose exec does not end at the kill is given up on while it is still writing, and the
// run record reads what it wrote: under the race detector that was a data race on the tail.
func TestAnAbandonedTimedOutCommandIsReadSafely(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	began := time.Now()
	// The fake's stop kills nothing, so this goes on writing after the timeout gives up on it.
	code, _ := e.Run([]string{"sh", "-c", "i=0; while [ $i -lt 300 ]; do echo x; echo y >&2; sleep 0.01; i=$((i+1)); done"},
		RunOpts{Timeout: time.Second, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard})
	if code != ExitTimedOut {
		t.Fatalf("exit %d, want %d", code, ExitTimedOut)
	}
	if took := time.Since(began); took > time.Second+500*time.Millisecond+vm.KillAfter+time.Second {
		t.Fatalf("took %s", took)
	}
	time.Sleep(4 * time.Second) // the abandoned command, before cleanup
}

// A worktree's .git file is the guest's to write. Its gitdir was followed wherever it pointed,
// so boxer wrote its markers there; now only a linked worktree's own git directory, which points
// back at this .git, is taken, and a FIFO in its place does not hang the read.
func TestWorktreeMarkerDirFollowsOnlyARealLink(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	linked := filepath.Join(t.TempDir(), "linked")
	if out, err := scope.GitCommand(root, "worktree", "add", "-q", "--detach", linked).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := worktreeMarkerDir(linked); !strings.Contains(got, string(filepath.Separator)+"worktrees"+string(filepath.Separator)) {
		t.Fatalf("a real linked worktree: %s", got)
	}
	elsewhere := t.TempDir()
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+elsewhere+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := worktreeMarkerDir(linked); strings.HasPrefix(got, elsewhere) {
		t.Fatalf("a forged gitdir was followed: %s", got)
	}
	_ = os.Remove(filepath.Join(linked, ".git"))
	if err := syscall.Mkfifo(filepath.Join(linked, ".git"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- worktreeMarkerDir(linked) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a FIFO .git hung the read")
	}
}

// Two boxers with different state directories (a harness that strips XDG_STATE_HOME from its MCP
// server's environment) provisioned the same sandbox at once; smolvm ended one's boot with SIGTERM.
// The scope's lock under the user cache directory is shared whatever the state directory.
func TestTheScopeLockHoldsAcrossStateDirectories(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	unlock, err := lockScope("sb-0123456789ab")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // the second boxer's own state directory
	if _, ok := TryLockScope("sb-0123456789ab"); ok {
		t.Fatal("a boxer with another state directory took the lock of a scope already being provisioned")
	}
	unlock()
	release, ok := TryLockScope("sb-0123456789ab")
	if !ok {
		t.Fatal("the lock was not given up")
	}
	release()
}

// gc's state sweep removes a scope's lock under the user cache directory once the scope is gone
// some other way: the eval and smoke suites delete their state directories, which left one each.
func TestTheSweepRemovesAnOrphanedHostLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old, live, fresh := hostLockPath("sb-0123456789ab"), hostLockPath("sb-0123456789ac"), hostLockPath("sb-0123456789ad")
	for _, p := range []string{old, live, fresh} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hour := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(old, hour, hour)
	_ = os.Chtimes(live, hour, hour)
	SweepState(map[string]bool{"sb-0123456789ac": true}, time.Now())
	for p, want := range map[string]bool{old: false, live: true, fresh: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s: present=%v, want %v", filepath.Base(p), err == nil, want)
		}
	}
}

// An unwritable user cache directory sends the scope locks to a directory of this user's own under
// the temporary one; it was ignored, and every lock failed. A shared or foreign directory there is
// refused rather than locked in.
func TestTheHostLockFallsBackToAPerUserDirectory(t *testing.T) {
	home, tmp := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache-is-a-file"))
	t.Setenv("TMPDIR", tmp)
	for _, p := range []string{filepath.Join(home, "Library"), filepath.Join(home, "cache-is-a-file")} {
		if err := os.WriteFile(p, nil, 0o644); err != nil { // a file where the cache directory goes
			t.Fatal(err)
		}
	}
	dir, err := hostLockDir()
	want := filepath.Join(tmp, "boxer-"+strconv.Itoa(os.Getuid()), "locks")
	if err != nil || dir != want {
		t.Fatalf("hostLockDir = %q, %v; want %q", dir, err, want)
	}
	if fi, err := os.Stat(filepath.Dir(dir)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the fallback is not private: %v %v", fi, err)
	}
	// A link someone else put there in place of the directory.
	if err := os.RemoveAll(filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := hostLockDir(); err == nil {
		t.Fatal("a link in place of the per-user directory was used")
	}
}

// A lock that cannot be taken is a LOCK_FAILED refusal with the scope, not a raw error without a
// cause.
func TestALockThatCannotBeTakenIsARefusal(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	state := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(state, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	_, err := e.Ensure(true, false)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "LOCK_FAILED" || be.Scope.Key != e.Scope.Key || be.Fix == "" {
		t.Fatalf("want LOCK_FAILED with the scope, got %v", err)
	}
}

// A refused create, and a `down` with no sandbox, leave no lock file in either directory: the one
// under the user cache directory was kept by both.
func TestNoSandboxLeavesNoLockFiles(t *testing.T) {
	e, _ := lifecycleEnv(t, "")
	locks := []string{filepath.Join(stateRoot(), "locks", e.Scope.Key), hostLockPath(e.Scope.Key)}
	vmtest.FailVerb(t, "machine create", "no space left on device")
	if _, err := e.Ensure(true, false); err == nil {
		t.Fatal("the create should have been refused")
	}
	vmtest.StopFailing(t, "machine create")
	for _, p := range locks {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("a refused create left %s", p)
		}
	}
	if err := e.Down(); err != nil {
		t.Fatal(err)
	}
	for _, p := range locks {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("down with no sandbox left %s", p)
		}
	}
}

// A create that found another boxer making the scope's machine waits for it and adopts it. An
// interrupt after that is no reason to delete the machine, which is the other boxer's: it used to
// be deleted, because the create had begun.
func TestAnInterruptAfterAdoptingLeavesTheOtherBoxersSandbox(t *testing.T) {
	e, log := lifecycleEnv(t, "")
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	vmtest.FailVerb(t, "machine create", "config operation failed: create machine: machine '"+e.Scope.Key+"' already exists or is being created")
	t.Setenv("FAKE_START_SLEEP", "3")
	done := make(chan error, 1)
	go func() {
		_, err := e.Ensure(true, false)
		done <- err
	}()
	// Once it is waiting: asking for the machine's status after its create was refused.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b, _ := os.ReadFile(log)
		if _, after, ok := strings.Cut(string(b), "machine create"); ok && strings.Contains(after, "machine status") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("boxer never waited for the other create")
		}
	}
	vmtest.StopFailing(t, "machine create")
	// The other boxer's create, which this one is waiting for.
	if err := e.VM.Create(vm.CreateSpec{Name: e.Scope.Key, Image: "alpine", Labels: map[string]string{vm.LabelPrefix + "scope": e.Scope.Key}}); err != nil {
		t.Fatal(err)
	}
	waitForLog(t, log, "machine start")
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := <-done
	var be *Error
	if !errors.As(err, &be) || be.Cause != "INTERRUPTED" || strings.Contains(be.Reason, "removed") {
		t.Fatalf("want an INTERRUPTED refusal that removed nothing, got %v", err)
	}
	if _, ok, _ := e.VM.Status(e.Scope.Key); !ok {
		t.Fatal("the other boxer's sandbox was deleted")
	}
}

// An interrupted start of a new sandbox reaches smolvm too, so the start ends with boxer and the
// delete that follows is not raced by it. The abandoned start used to carry on, and its boot of
// the machine being deleted could leave the machine behind in `created`.
func TestAnInterruptedStartEndsBeforeTheSandboxIsDeleted(t *testing.T) {
	e, log := lifecycleEnv(t, "")
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	t.Setenv("FAKE_START_SLEEP", "3")
	done := make(chan error, 1)
	go func() {
		_, err := e.Ensure(true, false)
		done <- err
	}()
	waitForLog(t, log, "machine start")
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-done
	// Had the fake start carried on, it would still be running: it sleeps for three seconds.
	out, _ := exec.Command("ps", "-axo", "command=").Output()
	if strings.Contains(string(out), "machine start -n "+e.Scope.Key) {
		t.Fatal("the interrupted smolvm start is still running")
	}
	if _, ok, _ := e.VM.Status(e.Scope.Key); ok {
		t.Fatal("the sandbox the interrupted call began is still there")
	}
}

// A sandbox keeps the directory it mounted. Deleting a worktree and making another at its path left every
// command there failing, while `boxer up` said the sandbox was running.
func TestAWorktreeMadeAgainGetsANewSandbox(t *testing.T) {
	c, _ := vmtest.Install(t)
	main := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	wt, other := filepath.Join(t.TempDir(), "wt"), filepath.Join(t.TempDir(), "other")
	git := func(args ...string) {
		t.Helper()
		if out, err := scope.GitCommand(main, args...).CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	ensure := func(dir string, create bool) (*Env, bool, string, error) {
		t.Helper()
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		var said strings.Builder
		e.Stderr = &said
		created, err := e.Ensure(create, false)
		return e, created, said.String(), err
	}
	git("worktree", "add", "-q", "--detach", wt)
	git("worktree", "add", "-q", "--detach", other)
	e, _, _, err := ensure(wt, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, created, _, err := ensure(wt, true); created || err != nil {
		t.Fatalf("the same worktree: created %v, %v", created, err)
	}
	born := dirID(e.Scope.Root)
	git("worktree", "remove", "--force", wt)
	git("worktree", "add", "-q", "--detach", wt)
	if dirID(e.Scope.Root) == born {
		t.Fatal("the new directory has the old one's identity")
	}
	if m, ok, err := c.Status(e.Scope.Key); err != nil || !ok || !e.replaced(m) {
		t.Fatalf("not noticed: %v %v %+v", ok, err, m.Labels)
	}
	// Seen from another worktree, with --scope, it is not that one's to replace.
	o, err := Resolve(other, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if m, _, _ := c.Status(e.Scope.Key); o.replaced(m) {
		t.Error("a sandbox named with --scope would be deleted")
	}
	if _, _, _, err := ensure(wt, false); err == nil || !strings.Contains(err.Error(), "NO_SANDBOX") {
		t.Errorf("without leave to create: %v", err)
	}
	if _, created, said, err := ensure(wt, true); !created || err != nil || !strings.Contains(said, "made again") {
		t.Errorf("created %v, %v\n%s", created, err, said)
	}
	if _, created, _, err := ensure(wt, true); created || err != nil {
		t.Errorf("made again twice: %v %v", created, err)
	}
}

// oneAtATime is slow, and notices a second write that arrives during the first.
type oneAtATime struct {
	bytes.Buffer
	busy    sync.Mutex
	overlap atomic.Bool
}

func (w *oneAtATime) Write(p []byte) (int, error) {
	if !w.busy.TryLock() {
		w.overlap.Store(true)
		return len(p), nil
	}
	defer w.busy.Unlock()
	time.Sleep(20 * time.Millisecond)
	return w.Buffer.Write(p)
}

// prep runs while the sandbox is created and both report what they do. A caller that keeps the messages
// in a buffer, as the MCP server does, had two goroutines writing to it at once.
func TestPrepAndCreateTakeTurnsWithTheMessages(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	prep := strings.Repeat(`"true",`, 40)
	e, err := Resolve(vmtest.Repo(t, "min_free_gb = 1000000000\n[prep]\ncommands = ["+prep+"]\n"), "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	said := &oneAtATime{}
	e.Stderr = said
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err, said.String())
	}
	if said.overlap.Load() || !strings.Contains(said.String(), "not caching") {
		t.Errorf("two writes at once: %v\n%s", said.overlap.Load(), said.String())
	}
	if e.Stderr != said {
		t.Error("the caller's writer was not given back")
	}
}
