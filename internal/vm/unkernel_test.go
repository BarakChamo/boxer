package vm_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/vm"
)

const ukName = "sb-0123456789ab"

func ukSpec() vm.CreateSpec {
	return vm.CreateSpec{Name: ukName, Image: "alpine", Network: "off", MemoryMiB: 512, CPUs: 1, Labels: map[string]string{vm.LabelPrefix + "scope": ukName}}
}

// ukServe stands in for unkernel.mjs on a machine's socket. The state directory is long enough that
// the socket is only reachable through the short link.
func ukServe(t *testing.T, answer func(req map[string]any, r *bufio.Reader, send func(kind byte, body string))) vm.Unkernel {
	t.Helper()
	state := filepath.Join(t.TempDir(), strings.Repeat("d", 60))
	t.Setenv("XDG_STATE_HOME", state)
	u := vm.NewUnkernel()
	if err := u.Create(ukSpec()); err != nil {
		t.Fatal(err)
	}
	dir, err := u.DataDir(ukName)
	if err != nil {
		t.Fatal(err)
	}
	short, err := os.MkdirTemp("/tmp", "boxer-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	if err := os.Symlink(dir, filepath.Join(short, "m")); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(short, "m", "sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				kind, body, err := ukFrame(r)
				if err != nil || kind != 'R' {
					return // a status check: it connects and leaves
				}
				var req map[string]any
				_ = json.Unmarshal(body, &req)
				answer(req, r, func(kind byte, body string) {
					h := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)))
					_, _ = c.Write(append(h, body...))
				})
			}()
		}
	}()
	return u
}

func ukFrame(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	b := make([]byte, binary.BigEndian.Uint32(h[1:]))
	_, err := io.ReadFull(r, b)
	return h[0], b, err
}

func TestUnkernelMachinesAreDirectories(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	u := vm.NewUnkernel()
	if ms, err := u.List(); err != nil || len(ms) != 0 {
		t.Fatalf("before any: %v %v", ms, err)
	}
	// Two boxers provisioning one scope make one machine, and the loser is told so.
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = u.Create(ukSpec()) })
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		if err == nil {
			made++
		} else if !vm.IsAlreadyExists(err) {
			t.Errorf("a lost race: %v", err)
		}
	}
	if made != 1 {
		t.Fatalf("%d creates succeeded", made)
	}
	m, ok, err := u.Status(ukName)
	if err != nil || !ok || m.Running() || m.MemoryMiB != 512 || m.Labels[vm.LabelPrefix+"scope"] != ukName {
		t.Fatalf("status: %+v %v %v", m, ok, err)
	}
	if own, err := vm.Owned(u); err != nil || len(own) != 1 {
		t.Fatalf("owned: %v %v", own, err)
	}
	if _, err := u.Exec(vm.ExecOpts{Name: ukName}, "true"); !vm.IsNotRunning(err) {
		t.Errorf("exec on a stopped machine: %v", err)
	}
	if err := u.Stop(ukName); err != nil {
		t.Errorf("stop on a stopped machine: %v", err)
	}
	for range 2 {
		if err := u.Delete(ukName); err != nil {
			t.Errorf("delete: %v", err)
		}
	}
	if _, err := u.Exec(vm.ExecOpts{Name: ukName}, "true"); !vm.IsNotFound(err) {
		t.Errorf("exec on a missing machine: %v", err)
	}
	if err := u.Start(ukName); !vm.IsNotFound(err) {
		t.Errorf("start of a missing machine: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(vm.StateHome(), "boxer", "unkernel", ".*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// A name reaches the file system, and Delete removes what it names.
func TestUnkernelNamesStayInTheirDirectory(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	keep := filepath.Join(state, "boxer", "keep")
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	u := vm.NewUnkernel()
	for _, name := range []string{"", ".", "..", "../keep", "a/b", ".hidden"} {
		s := ukSpec()
		s.Name = name
		if err := u.Create(s); err == nil {
			t.Errorf("created %q", name)
		}
		_ = u.Delete(name)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
}

func TestUnkernelRefusesWhatItCannotHonour(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	u := vm.NewUnkernel()
	for name, change := range map[string]func(*vm.CreateSpec){
		"another image":     func(s *vm.CreateSpec) { s.Image = "node:24-alpine" },
		"an older alpine":   func(s *vm.CreateSpec) { s.Image = "alpine:3.18" },
		"someone's alpine":  func(s *vm.CreateSpec) { s.Image = "ghcr.io/x/alpine" },
		"a digest":          func(s *vm.CreateSpec) { s.Image = "alpine@sha256:00" },
		"a pack":            func(s *vm.CreateSpec) { s.From = "x.smolmachine" },
		"a Smolfile":        func(s *vm.CreateSpec) { s.Smolfile = "Smolfile" },
		"8 GiB":             func(s *vm.CreateSpec) { s.MemoryMiB = 8192 },
		"32 CPUs":           func(s *vm.CreateSpec) { s.CPUs = 32 },
		"a UDP port":        func(s *vm.CreateSpec) { s.Ports = []string{"5353:53/udp"} },
		"a mount of a file": func(s *vm.CreateSpec) { s.Volumes = []string{file + ":/f"} },
	} {
		s := ukSpec()
		change(&s)
		if err := u.Create(s); !errors.Is(err, vm.ErrUnsupported) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, image := range []string{"alpine", "alpine:3.24", "docker.io/library/alpine:latest", "mirror.gcr.io/library/debian:trixie-slim", "debian"} {
		s := ukSpec()
		s.Image = image
		if err := u.Refuse(s); err != nil {
			t.Errorf("%s: %v", image, err)
		}
	}
}

func TestUnkernelExec(t *testing.T) {
	t.Setenv("UK_TOKEN", "s3cret")
	var env map[string]any
	u := ukServe(t, func(req map[string]any, r *bufio.Reader, send func(byte, string)) {
		argv, _ := req["argv"].([]any)
		switch argv[0] {
		case "missing":
			send('F', `{"stage":"exec","code":"ENOENT","message":"kwtty: exec missing"}`)
		case "/etc":
			send('F', `{"stage":"exec","code":"EACCES","message":"kwtty: exec /etc"}`)
		case "badcwd":
			send('F', `{"stage":"chdir","code":"ENOENT","message":"kwtty: chdir /gone"}`)
		case "dies":
			send('K', "")
			send('O', "half")
		case "cat":
			env, _ = req["env"].(map[string]any)
			send('K', "")
			var in strings.Builder
			for {
				kind, body, err := ukFrame(r)
				if err != nil || kind == 'E' {
					break
				}
				in.Write(body)
			}
			send('O', in.String())
			send('M', "to stderr")
			send('X', `{"code":7}`)
		}
	})
	run := func(stdin io.Reader, argv ...string) (int, string, string, error) {
		var out, errb bytes.Buffer
		code, err := u.Exec(vm.ExecOpts{Name: ukName, Env: []string{"A=b=c"}, SecretEnv: []string{"TOKEN=UK_TOKEN", "UNSET=UK_UNSET"}, Stdin: stdin, Stdout: &out, Stderr: &errb}, argv...)
		return code, out.String(), errb.String(), err
	}
	if m, ok, err := u.Status(ukName); err != nil || !ok || !m.Running() {
		t.Fatalf("status: %+v %v", m, err)
	}
	big := strings.Repeat("line of input\n", 20000)
	if code, out, errs, err := run(strings.NewReader(big), "cat"); err != nil || code != 7 || out != big || errs != "to stderr" {
		t.Fatalf("cat: %d %v, %d bytes, stderr %q", code, err, len(out), errs)
	}
	if env["A"] != "b=c" || env["TOKEN"] != "s3cret" || env[vm.InsideEnv] != "1" {
		t.Errorf("env: %v", env)
	}
	if _, set := env["UNSET"]; set {
		t.Error("a secret the host does not have was passed")
	}
	// A program that is not there, or not one, is the command's own failure.
	for prog, want := range map[string]int{"missing": 127, "/etc": 126} {
		code, _, errs, err := run(nil, prog)
		if err != nil || code != want || vm.StartFailure(prog, errs) != want {
			t.Errorf("%s: %d %v %q", prog, code, err, errs)
		}
	}
	// A command that never ran, or whose status is not known, is not a pass and not a status. It is
	// not ErrNotRunning either, which says nothing ran and that the command may be tried again.
	for _, prog := range []string{"badcwd", "dies"} {
		if code, _, _, err := run(nil, prog); err == nil || code == 0 || vm.IsNotRunning(err) || vm.IsNotFound(err) {
			t.Errorf("%s: %d %v", prog, code, err)
		}
	}
}

func TestUnkernelEgress(t *testing.T) {
	u := ukServe(t, func(req map[string]any, _ *bufio.Reader, send func(byte, string)) {
		if req["op"] == "egress" && req["limit"] == float64(5) {
			send('J', `[{"timestamp":"t","operation":"connect","dest":"example.com:443"}]`)
		}
	})
	evs, err := u.Egress(ukName, 5)
	if err != nil || len(evs) != 1 || evs[0].Host() != "example.com" {
		t.Fatalf("%v %v", evs, err)
	}
}

// The rest needs the real thing: npm install -g unkernel, and Node 24.20.

func realUnkernel(t *testing.T) vm.Unkernel {
	t.Helper()
	u := vm.NewUnkernel()
	if v, err := u.Version(); err != nil {
		t.Skipf("no unkernel: %v", err)
	} else {
		t.Log(v)
	}
	if err := u.Pull("alpine"); err != nil {
		t.Skipf("its Alpine cannot be had: %v", err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return u
}

// The guest's root controls the file requests its kernel makes of the host. A directory it holds
// open and swaps for a link out of the mount must not become a way out of it.
func TestUnkernelMountHoldsTheGuest(t *testing.T) {
	u := realUnkernel(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, outside, ro := filepath.Join(base, "work"), filepath.Join(base, "outside"), filepath.Join(base, "ro")
	for _, d := range []string{work, outside, ro} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "s"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := ukSpec()
	s.CPUs = 2
	s.Volumes = []string{work + ":/workspace", ro + ":/workspace/ro:ro", ro + ":/data"}
	if err := u.Create(s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := u.Delete(ukName); err != nil {
			t.Error(err)
		}
	})
	if err := u.Start(ukName); err != nil {
		t.Fatal(err)
	}
	sh := func(line string) (string, int) {
		t.Helper()
		out, code, err := vm.Output(u, ukName, "/workspace", "sh", "-c", line)
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		return out, code
	}
	swap := `mkdir d; echo inside > d/s
ln -s ` + outside + ` out
(i=0; while [ $i -lt 300 ]; do mv d t; mv out d; mv d out; mv t d; i=$((i+1)); done) &
i=0; while [ $i -lt 800 ]; do cat d/s; echo x > d/planted; i=$((i+1)); done 2>/dev/null | sort -u; wait`
	if out, _ := sh(swap); strings.Contains(out, "SECRET") || !strings.Contains(out, "inside") {
		t.Errorf("read through the swapped directory: %q", out)
	}
	if left, _ := os.ReadDir(outside); len(left) != 1 {
		t.Errorf("written outside the mount: %v", left)
	}
	if _, code := sh("echo x > ro/f"); code == 0 {
		t.Error("wrote to a read-only mount")
	}
	// /data is where unkernel puts its own disk, and what a project calls its volume.
	if _, code := sh("echo x > /data/f"); code != 0 {
		t.Error("cannot write to a mount at /data")
	}
	if b, _ := os.ReadFile(filepath.Join(ro, "f")); string(b) != "x\n" {
		t.Errorf("a mount at /data is not the host's directory: %q", b)
	}
	// What a project does to its tree.
	if out, code := sh(`set -e; printf abc > f; chmod 755 f; ln f hard; ln -s f soft; mv f g; mkdir -p a/b; echo 1 > a/b/c
[ "$(cat soft 2>/dev/null)" = "" ]; [ "$(cat hard)" = abc ]; truncate -s 1 g; touch -d "2001-02-03 04:05:06" g; rm -r a; rmdir nothere 2>/dev/null || stat -c "%s %a %h" g`); code != 0 || strings.TrimSpace(out) != "1 755 2" {
		t.Errorf("file operations: %d %q", code, out)
	}
	if st, err := os.Stat(filepath.Join(work, "g")); err != nil || st.Size() != 1 || st.ModTime().Year() != 2001 {
		t.Errorf("on the host: %v %v", st, err)
	}
	// Its disk outlives a stop, and a stop ends its process.
	sh("echo kept > /root/k")
	m, _, _ := u.Status(ukName)
	if m.PID == 0 {
		t.Error("no pid for a running machine")
	}
	if err := u.Stop(ukName); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := u.Status(ukName); m.Running() || m.PID != 0 {
		t.Errorf("after stop: %+v", m)
	}
	if err := u.Start(ukName); err != nil {
		t.Fatal(err)
	}
	if out, _ := sh("cat /root/k"); out != "kept\n" {
		t.Errorf("after a restart: %q", out)
	}
}

func TestUnkernelNetwork(t *testing.T) {
	u := realUnkernel(t)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, forwarded, _ := net.SplitHostPort(free.Addr().String())
	_ = free.Close()
	s := ukSpec()
	s.Network, s.AllowHosts, s.AllowCIDRs, s.Ports = "allowlist", []string{"dl-cdn.alpinelinux.org"}, nil, []string{forwarded + ":3000"}
	if err := u.Create(s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = u.Delete(ukName) })
	if err := u.Start(ukName); err != nil {
		t.Fatal(err)
	}
	if out, code, err := vm.Output(u, ukName, "/", "nslookup", "example.com"); err != nil || code == 0 {
		t.Fatalf("a name that is not allowed resolved: %v %s", err, out)
	}
	evs, err := u.Egress(ukName, 50)
	if err != nil || len(evs) == 0 || evs[len(evs)-1].Dest != "example.com" {
		t.Errorf("the refused name is not reported: %v %v", evs, err)
	}
	go func() {
		_, _, _ = vm.Output(u, ukName, "/", "sh", "-c", "echo served | nc -l -p 3000 -s 127.0.0.1")
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if c, err := net.Dial("tcp", "127.0.0.1:"+forwarded); err == nil {
			b, _ := io.ReadAll(c)
			_ = c.Close()
			if string(b) == "served\n" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the forwarded port never answered")
		}
	}
}
