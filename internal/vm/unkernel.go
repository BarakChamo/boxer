package vm

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Unkernel drives unkernel (https://unkernel.dev), Linux compiled to WebAssembly: a kernel per
// sandbox, with no hypervisor, daemon or root on the host, only Node. Its guest's programs are
// emulated aarch64 ones, so it is slow at anything that computes, and it boots its own Alpine and
// Debian rather than OCI images.
//
// It is a library, so the sandbox is a process of boxer's own (unkernel.mjs) that outlives the
// command which started it. A machine is a directory under boxer's state; it runs while that
// process answers on the socket in it.
//
// The package is the user's to install. Its kernel is GPL-2.0, and boxer does not ship it.
type Unkernel struct{ Bin string }

func NewUnkernel() Unkernel { return Unkernel{Bin: "unkernel"} }

var (
	_ Backend        = Unkernel{}
	_ Declarer       = Unkernel{}
	_ Puller         = Unkernel{}
	_ EgressReporter = Unkernel{}
	_ DiskReporter   = Unkernel{}
)

//go:embed unkernel.mjs
var unkernelSupervisor []byte

const (
	unkernelMaxMiB  = 4096 // a 32-bit WebAssembly memory
	unkernelMaxCPUs = 16
)

func (u Unkernel) Name() string { return "unkernel" }

func (u Unkernel) Declare() Caps {
	return Caps{Boundary: "kernel", HostMounts: true, Allowlist: true, SecretEnv: true,
		ProvesOwnership: true, ExecRefuses: true, Stale: 1100 * time.Millisecond} // its mounts say metatimeout=1000
}

// sdk is the installed package's entry point, found through the program npm links to it.
func (u Unkernel) sdk() (string, error) {
	bin, err := exec.LookPath(u.Bin)
	if err != nil {
		return "", fmt.Errorf("%s not found on PATH", u.Bin)
	}
	cli, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return "", err
	}
	entry := filepath.Join(filepath.Dir(cli), "node.mjs")
	if _, err := os.Stat(entry); err != nil {
		// shortcut: pnpm and a hand-written wrapper put a script on PATH where npm puts a link;
		// read the package's path out of it when someone asks.
		return "", u.err("find", bin+" is not a link into the unkernel package; install it with npm install -g unkernel", nil)
	}
	return filepath.Abs(entry)
}

func (u Unkernel) Version() (string, error) {
	entry, err := u.sdk()
	if err != nil {
		return "", err
	}
	if _, err := exec.LookPath("node"); err != nil {
		return "", errors.New("node not found on PATH; unkernel needs Node 24.20 or newer")
	}
	var p struct{ Version string }
	b, err := os.ReadFile(filepath.Join(filepath.Dir(entry), "..", "package.json"))
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	if err != nil {
		return "", err
	}
	return "unkernel " + p.Version, nil
}

type unkernelMount struct {
	Host     string `json:"host"`
	Guest    string `json:"guest"`
	ReadOnly bool   `json:"read_only"`
}

type unkernelPort struct {
	Address string `json:"address"`
	Host    int    `json:"host"`
	Guest   int    `json:"guest"`
}

// unkernelMachine is machine.json: all there is to know about a machine that is not running.
type unkernelMachine struct {
	Name       string            `json:"name"`
	Image      string            `json:"image"`
	Distro     string            `json:"distro"`
	Labels     map[string]string `json:"labels"`
	CPUs       int               `json:"cpus"`
	MemoryMiB  int               `json:"memory_mib"`
	Network    string            `json:"network"`
	AllowHosts []string          `json:"allow_hosts"`
	AllowCIDRs []string          `json:"allow_cidrs"`
	EnforceSNI bool              `json:"enforce_sni"`
	Mounts     []unkernelMount   `json:"mounts"`
	Ports      []unkernelPort    `json:"ports"`
	CreatedAt  int64             `json:"created_at"`
}

func unkernelDir() string { return filepath.Join(StateHome(), "boxer", "unkernel") }

// dir is a machine's directory. A name that is not one path element has none.
func (u Unkernel) dir(name string) string {
	return filepath.Join(unkernelDir(), filepath.Base(filepath.Join("/", name)))
}

func (u Unkernel) err(verb, msg string, kind error) error {
	return &Error{Backend: "unkernel", Verb: verb, Code: 1, Stderr: msg, Kind: kind}
}

func (u Unkernel) read(name string) (unkernelMachine, bool, error) {
	var m unkernelMachine
	b, err := os.ReadFile(filepath.Join(u.dir(name), "machine.json"))
	if errors.Is(err, os.ErrNotExist) {
		return m, false, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err == nil, err
}

func (u Unkernel) Status(name string) (Machine, bool, error) {
	m, ok, err := u.read(name)
	if !ok {
		return Machine{}, false, err
	}
	out := Machine{Name: m.Name, State: "stopped", Image: m.Image, Labels: m.Labels, CreatedAt: m.CreatedAt, CPUs: m.CPUs, MemoryMiB: m.MemoryMiB}
	if c, err := u.dial(name); err == nil {
		_ = c.Close()
		out.State, out.PID = "running", u.pid(name)
	}
	return out, true, nil
}

func (u Unkernel) List() ([]Machine, error) {
	entries, err := os.ReadDir(unkernelDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Machine
	for _, d := range entries {
		if !d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			continue
		}
		m, ok, err := u.Status(d.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// unkernelDistro is the distribution unkernel ships that an image reference means, or "". Only
// references that ask for what it ships: an older Alpine is not this one, and is refused.
func unkernelDistro(image string) string {
	for _, registry := range []string{"docker.io/", "mirror.gcr.io/", "public.ecr.aws/docker/"} {
		image = strings.TrimPrefix(image, registry)
	}
	name, tag, _ := strings.Cut(strings.TrimPrefix(image, "library/"), ":")
	tags := map[string][]string{
		"alpine": {"", "latest", "3", "3.24"},
		"debian": {"", "latest", "stable", "stable-slim", "13", "13-slim", "trixie", "trixie-slim"},
	}[name]
	if !slices.Contains(tags, tag) {
		return ""
	}
	return name
}

// Refuse is what Create would refuse, for a caller about to delete a working sandbox first.
func (u Unkernel) Refuse(s CreateSpec) error {
	switch {
	case s.Smolfile != "":
		return Unsupported(u, "build from a Smolfile", `set image = "alpine" or "debian"`)
	case s.From != "":
		return Unsupported(u, "start from an environment pack", "packs are a smolvm artefact")
	case unkernelDistro(s.Image) == "":
		return Unsupported(u, "boot the image "+s.Image, `it boots its own Alpine 3.24 or Debian 13: set image = "alpine" or "debian" and install the toolchain in image_setup, or set another backend`)
	case s.MemoryMiB > unkernelMaxMiB:
		return Unsupported(u, fmt.Sprintf("give a sandbox %d MiB", s.MemoryMiB), "set memory to 4G or less")
	case s.CPUs > unkernelMaxCPUs:
		return Unsupported(u, fmt.Sprintf("give a sandbox %d CPUs", s.CPUs), "set cpus to 16 or less")
	}
	_, err := u.ports(s.Ports)
	return err
}

// ports reads network.ports. A range is one forward per port.
func (u Unkernel) ports(specs []string) ([]unkernelPort, error) {
	out := []unkernelPort{}
	for _, p := range specs {
		hosts := HostAddrs(p)
		if len(hosts) == 0 {
			return nil, Unsupported(u, "publish a UDP port (network.ports "+p+")", "it forwards TCP only")
		}
		spec, _, _ := strings.Cut(p, "/")
		first, _, _ := strings.Cut(spec[strings.LastIndex(spec, ":")+1:], "-")
		guest, err := strconv.Atoi(first)
		if err != nil {
			return nil, fmt.Errorf("network.ports %s: %w", p, err)
		}
		for i, h := range hosts {
			addr, port, _ := net.SplitHostPort(h)
			n, _ := strconv.Atoi(port)
			out = append(out, unkernelPort{addr, n, guest + i})
		}
	}
	return out, nil
}

func (u Unkernel) Create(s CreateSpec) error {
	if err := u.Refuse(s); err != nil {
		return err
	}
	if s.Name == "" || filepath.Base(u.dir(s.Name)) != s.Name || strings.HasPrefix(s.Name, ".") {
		return u.err("create", "bad machine name "+strconv.Quote(s.Name), nil)
	}
	ports, err := u.ports(s.Ports)
	if err != nil {
		return err
	}
	m := unkernelMachine{Name: s.Name, Image: s.Image, Distro: unkernelDistro(s.Image), Labels: s.Labels,
		CPUs: max(s.CPUs, 1), MemoryMiB: s.MemoryMiB, Network: s.Network, AllowHosts: s.AllowHosts, AllowCIDRs: s.AllowCIDRs,
		EnforceSNI: s.EnforceSNI, Mounts: []unkernelMount{}, Ports: ports, CreatedAt: time.Now().Unix()}
	if m.MemoryMiB == 0 {
		m.MemoryMiB = 2048
	}
	for _, v := range s.Volumes {
		p := strings.Split(v, ":")
		if len(p) < 2 {
			return u.err("create", "bad mount "+v, nil)
		}
		if st, err := os.Stat(p[0]); err != nil {
			return u.err("create", "mount "+v+": "+err.Error(), nil)
		} else if !st.IsDir() {
			return Unsupported(u, "mount the single file "+p[0], "mount the directory it is in")
		}
		m.Mounts = append(m.Mounts, unkernelMount{p[0], p[1], len(p) > 2 && slices.Contains(strings.Split(p[2], ","), "ro")})
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if _, ok, _ := u.read(s.Name); ok {
		return u.err("create", s.Name+" already exists", ErrAlreadyExists)
	}
	if err := portsInUse(s.Ports); err != nil {
		return err
	}
	if err := os.MkdirAll(unkernelDir(), 0o700); err != nil {
		return err
	}
	// Made whole beside its place and moved there, which only one of two racing creates can do: a
	// directory does not replace one that has anything in it.
	tmp, err := os.MkdirTemp(unkernelDir(), ".new-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := os.WriteFile(filepath.Join(tmp, "machine.json"), b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, u.dir(s.Name)); err != nil {
		if _, ok, _ := u.read(s.Name); ok {
			return u.err("create", s.Name+" already exists", ErrAlreadyExists)
		}
		return err
	}
	return nil
}

// supervisor is the command line that runs unkernel.mjs, which is written out beside the machines
// under a name that is its content's.
func (u Unkernel) supervisor(args ...string) (*exec.Cmd, error) {
	entry, err := u.sdk()
	if err != nil {
		return nil, err
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, u.err("start", "node not found on PATH; unkernel needs Node 24.20 or newer", nil)
	}
	sum := sha256.Sum256(unkernelSupervisor)
	script := filepath.Join(unkernelDir(), "supervisor-"+hex.EncodeToString(sum[:6])+".mjs")
	if b, err := os.ReadFile(script); err != nil || !bytes.Equal(b, unkernelSupervisor) {
		if err := os.MkdirAll(unkernelDir(), 0o700); err != nil {
			return nil, err
		}
		tmp, err := os.CreateTemp(unkernelDir(), ".supervisor-")
		if err != nil {
			return nil, err
		}
		_, err = tmp.Write(unkernelSupervisor)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), script)
		}
		if err != nil {
			_ = os.Remove(tmp.Name())
			return nil, err
		}
	}
	cmd := exec.Command(node, append([]string{script, entry}, args...)...)
	// This process outlives the command that starts it, so it is given only what it needs: not
	// whatever tokens that command happened to have.
	for _, k := range []string{"PATH", "HOME", "TMPDIR", "XDG_CACHE_HOME", "UNKERNEL_CACHE_DIR", "UNKERNEL_RELEASE_URL",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "NODE_USE_ENV_PROXY", "NODE_EXTRA_CA_CERTS"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return cmd, nil
}

// Pull has unkernel fetch the distribution, about 4 MB for Alpine and 78 MB for Debian, once.
func (u Unkernel) Pull(image string) error {
	distro := unkernelDistro(image)
	if distro == "" {
		return u.Refuse(CreateSpec{Image: image})
	}
	cmd, err := u.supervisor("fetch", distro)
	if err != nil {
		return err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return u.err("fetch", firstNonEmpty(strings.TrimSpace(string(out)), err.Error()), nil)
	}
	return nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// unkernelStartLimit covers a first start on a slow line, which downloads the distribution.
const unkernelStartLimit = 5 * time.Minute

func (u Unkernel) Start(name string) error {
	if _, ok, err := u.read(name); !ok {
		if err == nil {
			err = u.err("start", "no machine "+name, ErrNotFound)
		}
		return err
	}
	dir := u.dir(name)
	// Two starts at once would be two kernels writing one disk.
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if c, err := u.dial(name); err == nil {
		return c.Close()
	}
	u.end(name) // one that was still booting when its boxer was killed
	socket, done, err := unkernelSocket(dir)
	if err != nil {
		return err
	}
	defer done()
	cmd, err := u.supervisor("run", dir, socket)
	if err != nil {
		return err
	}
	logPath := filepath.Join(dir, "log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // a Ctrl-C is for the command, not the sandbox
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for deadline := time.Now().Add(unkernelStartLimit); ; {
		if c, err := u.dial(name); err == nil {
			return c.Close()
		}
		select {
		case err := <-exited:
			b, _ := os.ReadFile(logPath)
			return u.err("start", firstNonEmpty(lastLines(string(b), 3), fmt.Sprint(err)), nil)
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			return u.err("start", name+" did not come up; see "+logPath, ErrNotRunning)
		}
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// pid is the machine's supervisor, or 0. The number is only believed of a process that is running
// this machine: it may have been given to another since.
func (u Unkernel) pid(name string) int {
	b, err := os.ReadFile(filepath.Join(u.dir(name), "pid"))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return 0
	}
	out, _ := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if !strings.Contains(string(out), " run "+u.dir(name)+" ") {
		return 0
	}
	return pid
}

// end stops the machine's process, politely first so that its disk is flushed.
func (u Unkernel) end(name string) {
	if c, err := u.dial(name); err == nil {
		_ = writeFrame(c, 'R', []byte(`{"op":"stop"}`))
		_ = c.SetReadDeadline(time.Now().Add(8 * time.Second))
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
	}
	for sig, tries := syscall.SIGTERM, 0; tries < 100; tries++ {
		pid := u.pid(name)
		if pid == 0 {
			return
		}
		if tries > 20 {
			sig = syscall.SIGKILL
		}
		_ = syscall.Kill(pid, sig)
		time.Sleep(50 * time.Millisecond)
	}
}

func (u Unkernel) Stop(name string) error {
	if _, ok, err := u.read(name); !ok {
		if err == nil {
			err = u.err("stop", "no machine "+name, ErrNotFound)
		}
		return err
	}
	u.end(name)
	return nil
}

func (u Unkernel) Delete(name string) error {
	dir := u.dir(name)
	if _, err := os.Lstat(dir); err != nil || dir == unkernelDir() {
		return nil
	}
	u.end(name)
	// Out of the listing at once, whatever becomes of the rest.
	gone := filepath.Join(unkernelDir(), ".gone-"+filepath.Base(dir)+"-"+strconv.Itoa(os.Getpid()))
	if err := os.Rename(dir, gone); err != nil {
		return err
	}
	return os.RemoveAll(gone)
}

func (u Unkernel) DataDir(name string) (string, error) {
	if _, ok, err := u.read(name); !ok {
		return "", firstError(err, u.err("status", "no machine "+name, ErrNotFound))
	}
	return u.dir(name), nil
}

func firstError(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// maxSocketPath is what fits in a sockaddr_un on macOS, the smaller of the two.
const maxSocketPath = 103

// unkernelSocket is a path to the machine's socket that an address can hold. A directory too long
// for one is reached through a link, made for this use and removed by done.
func unkernelSocket(dir string) (path string, done func(), err error) {
	path = filepath.Join(dir, "sock")
	if len(path) <= maxSocketPath {
		return path, func() {}, nil
	}
	short, err := os.MkdirTemp("/tmp", "boxer-")
	if err != nil {
		return "", nil, err
	}
	link := filepath.Join(short, "m")
	if err := os.Symlink(dir, link); err != nil {
		_ = os.RemoveAll(short)
		return "", nil, err
	}
	return filepath.Join(link, "sock"), func() { _ = os.Remove(link); _ = os.Remove(short) }, nil
}

func (u Unkernel) dial(name string) (net.Conn, error) {
	dir := u.dir(name)
	if _, err := os.Lstat(filepath.Join(dir, "sock")); err != nil {
		return nil, err
	}
	path, done, err := unkernelSocket(dir)
	if err != nil {
		return nil, err
	}
	defer done()
	return net.Dial("unix", path)
}

func writeFrame(w io.Writer, kind byte, body []byte) error {
	b := make([]byte, 5, 5+len(body))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], uint32(len(body)))
	_, err := w.Write(append(b, body...))
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	b := make([]byte, binary.BigEndian.Uint32(h[1:]))
	_, err := io.ReadFull(r, b)
	return h[0], b, err
}

func (u Unkernel) Egress(name string, limit int) ([]EgressEvent, error) {
	c, err := u.dial(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	q, _ := json.Marshal(map[string]any{"op": "egress", "limit": limit})
	if err := writeFrame(c, 'R', q); err != nil {
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, b, err := readFrame(c)
	if err != nil {
		return nil, err
	}
	var evs []EgressEvent
	return evs, json.Unmarshal(b, &evs)
}

func (u Unkernel) Exec(o ExecOpts, argv ...string) (int, error) {
	if len(argv) == 0 {
		return 127, u.err("exec", "no command", nil)
	}
	c, err := u.dial(o.Name)
	if err != nil {
		if _, ok, _ := u.read(o.Name); !ok {
			return 1, u.err("exec", "no machine "+o.Name, ErrNotFound)
		}
		return 1, u.err("exec", o.Name+" is not running", ErrNotRunning)
	}
	defer func() { _ = c.Close() }()

	// Values go over the socket, so a secret is in no argument vector.
	env := map[string]string{InsideEnv: "1"}
	for _, e := range o.Env {
		k, v, _ := strings.Cut(e, "=")
		env[k] = v
	}
	for _, e := range o.SecretEnv {
		guest, host, ok := strings.Cut(e, "=")
		if !ok {
			host = guest
		}
		if v, set := os.LookupEnv(host); set {
			env[guest] = v
		}
	}
	prog := argv[0]
	var backstop <-chan time.Time
	if o.Timeout > 0 {
		backstop = time.After(o.Timeout + hostBackstop)
		if !o.TTY {
			argv = guestTimeout(o.Timeout, argv)
		}
	}
	size, _ := windowSize(o.Stdin)
	q, err := json.Marshal(map[string]any{"op": "exec", "argv": argv, "env": env, "cwd": o.Workdir, "user": o.User,
		"tty": o.TTY, "cols": size.cols, "rows": size.rows, "term": os.Getenv("TERM")})
	if err != nil {
		return 1, err
	}
	// Listening before the command starts, so that a signal in between is not missed.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := writeFrame(c, 'R', q); err != nil {
		return 1, err
	}
	r := bufio.NewReaderSize(c, 64<<10)
	kind, body, err := readFrame(r)
	if err != nil {
		return 1, u.err("exec", "the sandbox ended before the command started: "+err.Error(), nil)
	}
	if kind == 'F' {
		return u.startFailure(prog, body, o.Stderr)
	}

	var sending sync.Mutex
	send := func(kind byte, body []byte) error {
		sending.Lock()
		defer sending.Unlock()
		return writeFrame(c, kind, body)
	}
	if o.TTY && stdinIsTerminal(o.Stdin) {
		f := o.Stdin.(*os.File)
		restore, err := rawTerminal(f)
		if err != nil {
			return 1, err
		}
		defer restore()
		resized := make(chan os.Signal, 1)
		signal.Notify(resized, syscall.SIGWINCH)
		defer func() { signal.Stop(resized); close(resized) }()
		go func() {
			for range resized {
				if s, ok := windowSize(f); ok {
					_ = send('W', binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, s.cols), s.rows))
				}
			}
		}()
	}
	// Read only now: a refused exec must leave its stdin to the one that follows.
	go func() {
		buf := make([]byte, 32<<10)
		for o.Stdin != nil {
			n, err := o.Stdin.Read(buf)
			if n > 0 && send('I', buf[:n]) != nil {
				return
			}
			if err != nil {
				break
			}
		}
		_ = send('E', nil)
	}()

	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		for {
			kind, body, err := readFrame(r)
			switch {
			case err != nil:
				done <- result{1, u.err("exec", "the sandbox ended before the command did", nil)}
				return
			case kind == 'O' && o.Stdout != nil:
				_, _ = o.Stdout.Write(body)
			case kind == 'M' && o.Stderr != nil:
				_, _ = o.Stderr.Write(body)
			case kind == 'X':
				var x struct{ Code int }
				err := json.Unmarshal(body, &x)
				done <- result{x.Code, err}
				return
			}
		}
	}()
	var grace <-chan time.Time
	ended := fmt.Errorf("the command was %w before it ended", ErrSignalled)
	for {
		select {
		case res := <-done:
			return res.code, res.err
		case s := <-sigs:
			if grace != nil { // a second one
				return 1, ended
			}
			grace = time.After(KillAfter)
			if o.Interrupt != nil {
				go o.Interrupt(s)
			} else if s == syscall.SIGINT {
				_ = send('S', []byte("INT"))
			} else {
				_ = send('S', []byte("TERM"))
			}
		case <-grace:
			return 1, ended
		case <-backstop:
			return 1, ended
		}
	}
}

// startFailure is the answer for a program that did not start. A missing or unusable program is
// the command's own failure, worded as smolvm words it so that StartFailure reads it.
func (u Unkernel) startFailure(prog string, body []byte, stderr io.Writer) (int, error) {
	var f struct{ Stage, Code, Message string }
	if err := json.Unmarshal(body, &f); err != nil {
		return 1, err
	}
	if stderr == nil {
		stderr = io.Discard
	}
	switch {
	case f.Stage == "exec" && (f.Code == "ENOENT" || f.Code == "ENOTDIR"):
		_, _ = fmt.Fprintf(stderr, "executable file `%s` not found in $PATH: No such file or directory\n", prog)
		return 127, nil
	case f.Stage == "exec":
		_, _ = fmt.Fprint(stderr, "open executable: Permission denied\n")
		return 126, nil
	}
	return 1, u.err("exec", f.Message, nil)
}

type termSize struct{ cols, rows uint16 }

func windowSize(r io.Reader) (termSize, bool) {
	f, ok := r.(*os.File)
	if !ok {
		return termSize{}, false
	}
	var w struct{ rows, cols, x, y uint16 }
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&w)))
	return termSize{w.cols, w.rows}, errno == 0 && w.cols > 0
}

// rawTerminal hands every key to the guest, whose terminal is the one that gives them meaning, and
// returns what puts the terminal back.
func rawTerminal(f *os.File) (restore func(), err error) {
	var old syscall.Termios
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), getTermios, uintptr(unsafe.Pointer(&old))); e != 0 {
		return nil, e
	}
	raw := old
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag = raw.Cflag&^(syscall.CSIZE|syscall.PARENB) | syscall.CS8
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 1, 0
	set := func(t *syscall.Termios) syscall.Errno {
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), setTermios, uintptr(unsafe.Pointer(t)))
		return e
	}
	if e := set(&raw); e != 0 {
		return nil, e
	}
	return func() { _ = set(&old) }, nil
}
