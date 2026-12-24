package vm_test

import (
	"errors"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/vm"
)

// Each runtime's report that it could not start the program, as each printed it for
// `run -- nosuchprog`, `run -- /nonexist/x` and `run -- /etc`, is the shell's 127 or 126. Text a
// command printed among other output, or a runtime failure about something else, is not.
func TestARuntimeThatCouldNotStartTheProgramIsAShellStatus(t *testing.T) {
	for _, tc := range []struct {
		prog, text string
		want       int
	}{
		// smolvm
		{"nosuchprog", "executable file `nosuchprog` not found in $PATH: No such file or directory\n", 127},
		// docker, on stdout
		{"nosuchprog", `OCI runtime exec failed: exec failed: unable to start container process: exec: "nosuchprog": executable file not found in $PATH`, 127},
		{"/nonexist/x", `OCI runtime exec failed: exec failed: unable to start container process: exec: "/nonexist/x": stat /nonexist/x: no such file or directory`, 127},
		{"/etc", `OCI runtime exec failed: exec failed: unable to start container process: exec: "/etc": is a directory: permission denied`, 126},
		// podman
		{"nosuchprog", "Error: crun: executable file `nosuchprog` not found in $PATH: No such file or directory: OCI runtime attempted to invoke a command that was not found\nError: read unixpacket @->/proc/self/fd/15/attach: read: connection reset by peer", 127},
		{"/nonexist/x", "Error: crun: executable file `/nonexist/x` not found: No such file or directory: OCI runtime attempted to invoke a command that was not found\n", 127},
		{"/etc", "Error: crun: the path `/etc` is not a regular file: Operation not permitted: OCI permission denied\n", 126},
		// Apple container
		{"nosuchprog", "Error: failed to find target executable nosuchprog\nError: failed to start process 1 in container x\n", 127},
		{"/etc", "Error: failed to exec [/etc] Error Domain=NSPOSIXErrorDomain Code=13 \"Permission denied\"\nError: failed to start process\n", 126},
		// not a report about prog
		{"nosuchprog", "Error: failed to find target executable other\n", 0},
		{"nosuchprog", "lots\nof\ntest\noutput\nnosuchprog not found in $PATH\n", 0},
		{"cat", "cat: can't open 'x': Permission denied\n", 0},
		{"sh", "Error: crun: chdir to `/gone`: No such file or directory: OCI runtime attempted to invoke a command that was not found\n", 0},
		{"nosuchprog", "", 0},
	} {
		if got := vm.StartFailure(tc.prog, tc.text); got != tc.want {
			t.Errorf("%s %q: %d, want %d", tc.prog, tc.text, got, tc.want)
		}
	}
}

// podman exits 127 with its own "Error: " line when the program is missing, and that was read as
// podman failing: `boxer run -- nosuchprog` said podman was not answering and to start it.
func TestAMissingProgramOnPodmanIsTheCommandsStatus(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "podman")
	script := "#!/bin/sh\nfor a; do last=$a; done\ncase \"$last\" in\n" +
		"nosuchprog) echo 'Error: crun: executable file `nosuchprog` not found in $PATH: No such file or directory: OCI runtime attempted to invoke a command that was not found' >&2; exit 127 ;;\n" +
		"*) echo 'Error: crun: chdir to `/gone`: No such file or directory: OCI runtime attempted to invoke a command that was not found' >&2; exit 127 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := vm.Docker{Bin: bin}
	if code, err := d.Exec(vm.ExecOpts{Name: "x", Stdin: strings.NewReader("")}, "nosuchprog"); code != 127 || err != nil {
		t.Errorf("missing program: %d %v", code, err)
	}
	// The runtime failing to start something else is still the runtime's failure.
	if code, err := d.Exec(vm.ExecOpts{Name: "x", Workdir: "/gone", Stdin: strings.NewReader("")}, "sh"); code != 127 || err == nil {
		t.Errorf("missing workdir: %d %v", code, err)
	}
}

// Apple's container CLI does not pass a signal on ("missing signal in xpc message") and keeps
// waiting on the guest command, so boxer run waited with it, forever. The signal now goes to
// Interrupt, which stops the guest command, after which the CLI ends on its own; one that does not
// is killed two seconds later.
func TestAnInterruptStopsTheCommandWhenTheCLICannot(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "container")
	stopped, started := filepath.Join(dir, "stopped"), filepath.Join(dir, "started")
	// Bounded, and ended when the test is: a `go test` killed mid-run left this polling for hours,
	// because the file it waits for lived in a directory that no longer existed.
	script := "#!/bin/sh\ntrap 'echo \"failed to send signal\" >&2' INT TERM\n: > " + started +
		"\nn=0\nwhile [ -d " + dir + " ] && [ ! -f " + stopped + " ] && [ $n -lt 1200 ]; do sleep 0.05; n=$((n+1)); done\nexit 130\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(stopped, nil, 0o644) })
	// A SIGTERM that arrived before the driver listened for it must not end the test binary.
	keep := make(chan os.Signal, 4)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	signalWhenStarted := func() {
		for i := 0; i < 6000; i++ { // a minute: under a loaded -race run the fake can take seconds to start
			if _, err := os.Stat(started); err == nil {
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	var got []os.Signal
	go signalWhenStarted()
	code, err := vm.Apple{Bin: bin}.Exec(vm.ExecOpts{Name: "x", Stdin: strings.NewReader(""), Interrupt: func(s os.Signal) {
		got = append(got, s)
		_ = os.WriteFile(stopped, nil, 0o644)
	}}, "sleep", "300")
	if code != 130 || err != nil || len(got) != 1 || got[0] != syscall.SIGTERM {
		t.Fatalf("stopped through Interrupt: %d %v %v", code, err, got)
	}
	// An Interrupt that could not stop the command does not leave boxer waiting on the CLI.
	_ = os.Remove(stopped)
	_ = os.Remove(started)
	go signalWhenStarted()
	begin := time.Now()
	_, err = vm.Apple{Bin: bin}.Exec(vm.ExecOpts{Name: "x", Stdin: strings.NewReader(""), Interrupt: func(os.Signal) {}}, "sleep", "300")
	if !errors.Is(err, vm.ErrSignalled) || time.Since(begin) > 10*time.Second {
		t.Fatalf("the CLI was not ended: %v after %v", err, time.Since(begin))
	}
}

// OrbStack published a port another process already served on 127.0.0.1, and the sandbox's server
// was never reached. Every container backend now refuses before creating, naming the port.
func TestABusyHostPortIsRefusedBeforeCreate(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := strconv.Itoa(held.Addr().(*net.TCPAddr).Port)
	if vm.HostPortFree("127.0.0.1:" + port) {
		t.Fatal("a held port reads as free")
	}
	// A wildcard listener is reached through loopback too, and Go's SO_REUSEADDR lets loopback be
	// bound over it on macOS, so binding alone said free.
	wild, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer wild.Close()
	if vm.HostPortFree("127.0.0.1:" + strconv.Itoa(wild.Addr().(*net.TCPAddr).Port)) {
		t.Fatal("a port a wildcard listener serves reads as free")
	}
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	created := func() bool {
		b, _ := os.ReadFile(ran)
		_ = os.Remove(ran)
		return strings.Contains(string(b), "create")
	}
	// smolvm too: it made the machine and failed its start, which left it in `created`. A range is
	// read as its ports, not as one port called "38520-38521", which nothing can listen on.
	cases := map[string][]string{"127.0.0.1:" + port: {port + ":80"}, "127.0.0.1:" + port + " ": {port + "-" + port + ":80-80"}}
	if v6, err := net.Listen("tcp", "[::1]:0"); err == nil {
		defer v6.Close()
		p6 := strconv.Itoa(v6.Addr().(*net.TCPAddr).Port)
		cases["[::1]:"+p6] = []string{"[::1]:" + p6 + ":83"}
	}
	for want, ports := range cases {
		want = strings.TrimSpace(want)
		for _, name := range []string{"docker", "podman", "container", "smolvm"} {
			bin := filepath.Join(dir, name)
			if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$*\" >> "+ran+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			spec := vm.CreateSpec{Name: "x", Image: "alpine", Ports: ports}
			var cerr error
			switch name {
			case "container":
				cerr = vm.Apple{Bin: bin}.Create(spec)
			case "smolvm":
				cerr = vm.Client{Bin: bin}.Create(spec)
			default:
				cerr = vm.Docker{Bin: bin}.Create(spec)
			}
			// smolvm takes no address in a forward, and refuses one as unsupported before any port
			// is looked at.
			if name == "smolvm" && strings.HasPrefix(ports[0], "[") {
				if !errors.Is(cerr, vm.ErrUnsupported) {
					t.Errorf("%s %v: %v", name, ports, cerr)
				}
			} else if cerr == nil || !strings.Contains(cerr.Error(), want) || !strings.Contains(cerr.Error(), "address already in use") {
				t.Errorf("%s %v: %v", name, ports, cerr)
			}
			if created() {
				t.Errorf("%s %v: the runtime was asked to create anyway", name, ports)
			}
		}
	}
	// A daemon on another machine publishes there: a local process on the same number is not its
	// business, and the create goes ahead. A local socket is this host.
	docker := vm.Docker{Bin: filepath.Join(dir, "docker")}
	spec := vm.CreateSpec{Name: "x", Image: "alpine", Ports: []string{port + ":80"}}
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2376")
	if err := docker.Create(spec); err != nil || !created() {
		t.Errorf("a remote docker was refused for a local port: %v", err)
	}
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	if err := docker.Create(spec); err == nil || created() {
		t.Errorf("a local docker socket was taken for a remote daemon: %v", err)
	}
	// A free range is free. It was checked as the one address "127.0.0.1:A-B", which nothing can
	// listen on, so every one-to-one range was refused as in use.
	_ = held.Close()
	n, _ := strconv.Atoi(port)
	spec.Ports = []string{port + "-" + strconv.Itoa(n+1) + ":81-82"}
	if !vm.HostPortFree("127.0.0.1:" + strconv.Itoa(n+1)) {
		t.Skip("the port after the test's own is taken")
	}
	if err := docker.Create(spec); err != nil || !created() {
		t.Errorf("a free range was refused: %v", err)
	}
	_ = held.Close()
	if !vm.HostPortFree("127.0.0.1:" + port) {
		t.Fatal("a released port reads as busy")
	}
}

// busybox's script(1) has no -e, so taking it for a terminal ran its usage message instead of the
// command. A script(1) that cannot keep the exit status is passed over like a missing one, and the
// probe must not read the command's input.
func TestAScriptWithoutExitStatusIsPassedOver(t *testing.T) {
	dir := t.TempDir()
	guest := filepath.Join(dir, "guest")
	if err := os.Mkdir(guest, 0o755); err != nil {
		t.Fatal(err)
	}
	busybox := "#!/bin/sh\necho 'BusyBox v1.36 usage: script [-afq] [-t[FILE]] [-c PROG] [OUTFILE]' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(guest, "script"), []byte(busybox), 0o755); err != nil {
		t.Fatal(err)
	}
	// The fake runtime runs the guest command on the host, with the busybox script first on PATH.
	bin := filepath.Join(dir, "docker")
	cli := "#!/bin/sh\nwhile [ $# -gt 0 ] && [ \"$1\" != x ]; do shift; done\nshift\nPATH=" + guest + ":/usr/bin:/bin exec \"$@\"\n"
	if err := os.WriteFile(bin, []byte(cli), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errb strings.Builder
	code, err := vm.Docker{Bin: bin}.Exec(vm.ExecOpts{Name: "x", TTY: true, Stdin: strings.NewReader("kept\n"), Stdout: &out, Stderr: &errb},
		"sh", "-c", "read l; echo \"$l\"; exit 4")
	if err != nil || code != 4 || out.String() != "kept\n" || !strings.Contains(errb.String(), "no script(1)") {
		t.Fatalf("%d %v stdout %q stderr %q", code, err, out.String(), errb.String())
	}
}

// A fork bomb in a sandbox is bounded, and one sandbox cannot forge another's packets on the
// bridge they share.
func TestAContainerIsMadeWithLimits(t *testing.T) {
	dir := t.TempDir()
	log, bin := filepath.Join(dir, "log"), filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (vm.Docker{Bin: bin}).Create(vm.CreateSpec{Name: "sb-x", Image: "alpine", Network: "on"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if s := string(b); !strings.Contains(s, "--pids-limit 4096") || !strings.Contains(s, "--cap-drop NET_RAW") {
		t.Fatalf("no limits:\n%s", s)
	}
}

// An image hands its labels to the containers made from it, and boxer's say whose a sandbox is and which
// port it has. The next sandbox made from a cached image_setup must not start with the first one's.
func TestACommittedImageCarriesNoSandboxsLabels(t *testing.T) {
	dir := t.TempDir()
	bin, log := filepath.Join(dir, "docker"), filepath.Join(dir, "log")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\n" + `[ "$1" = inspect ] && echo '[{"Name":"/sb-1","State":{"Status":"running"},"Config":{"Image":"boxer_env:x","Labels":{"boxer.port.3000":"4001","boxer.session":"","maintainer":"","boxer.image":"node:24"}}}]'` + "\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := vm.NewDocker(bin)
	if err := d.Commit("sb-1", "boxer_env:y"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "--change LABEL boxer.port.3000=") || strings.Contains(string(b), "maintainer=") || !strings.Contains(string(b), "sb-1 boxer_env:y") {
		t.Errorf("%s", b)
	}
	m, _, err := d.Status("sb-1")
	if _, blank := m.Labels["boxer.session"]; err != nil || blank || m.Image != "node:24" {
		t.Errorf("%+v %v", m, err)
	}
}
