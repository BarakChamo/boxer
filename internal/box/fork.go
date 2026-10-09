package box

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// A fork is a copy-on-write child of a running sandbox: smolvm branches the RAM and the disks, so
// the child starts with the parent's processes and page cache already warm rather than booting.
// It is for the work that wants many attempts at one state — a sweep, a bisect, several agents
// trying the same fix — and it is cheap in a way a second `boxer up` is not.
//
// Two smolvm constraints shape everything here:
//
//   - A source must have been started --branchable, which is a property of the current boot. A
//     restart is enough, but boxer has to remember, because smolvm reports no such field.
//   - A child inherits the source's volumes and cannot override them, and smolvm refuses to
//     branch a machine whose mount is `:staged` at all ("multiple descendants would synchronize
//     into the same host directory"). So every child shares the parent's live worktree, and
//     there is no per-child copy to offer.
//
// That bounds what a fork is for. Children are warm workers over one set of files: shards that
// write to separate paths, read-mostly checks, a warm start. Two children writing the same file
// race each other exactly as two processes on your machine would, and boxer cannot prevent it.

// forkChild matches the names boxer gives children. It is not how a child is *owned* — smolvm
// copies the source's labels onto a branch, so `ls` and `gc` find one by the ordinary rule — but
// it is how boxer tells a child from a sandbox when deciding what may be synced, what may be
// removed with `fork rm`, and what must never be recreated.
var forkChild = regexp.MustCompile(`^sb-[0-9a-f]{12}-f\d+$`)

// IsForkChild reports whether a machine name is one of boxer's fork children.
func IsForkChild(name string) bool { return forkChild.MatchString(name) }

// ParentOf returns the scope key a fork child was branched from.
func ParentOf(child string) string {
	if i := strings.LastIndex(child, "-f"); IsForkChild(child) && i > 0 {
		return child[:i]
	}
	return ""
}

// branchableMarker records that this scope's current boot is branchable. smolvm exposes no way to
// ask, and guessing wrong means a confusing failure from `machine branch` instead of a refusal
// that says what to do.
func branchableMarker(key string) string {
	return filepath.Join(filepath.Dir(LastUsedDir()), "branchable", key)
}

// Branchable reports whether PrepareFork has run for this scope since it was last stopped.
func Branchable(key string) bool {
	_, err := os.Stat(branchableMarker(key))
	return err == nil
}

func setBranchable(key string, on bool) {
	p := branchableMarker(key)
	if !on {
		_ = os.Remove(p)
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
		_ = os.WriteFile(p, nil, 0o644)
	}
}

// stopVM stops the sandbox and forgets that it was branchable: the memfd and the control socket
// go with the process, so a marker that outlived a stop would promise a fork that cannot happen.
// Stopped records that a sandbox was stopped from outside an Env (gc's idle stop): the boot it was
// branchable in is over, so a fork must not be offered against the next one.
func Stopped(key string) { setBranchable(key, false) }

func (e *Env) stopVM() error {
	e.seen = nil
	setBranchable(e.Scope.Key, false)
	return e.VM.Stop(e.Scope.Key)
}

// deleteVM removes the sandbox, its children, and the marker saying it was branchable.
func (e *Env) deleteVM() error {
	// The ports, read before the machine is gone: a route to one of them is this sandbox's even
	// when this process cannot see the registry entry that recorded it.
	var ports map[string]string
	// The image it was made from too: after the Dockerfile changed, the tag this configuration
	// would build is a different one, and the old tag was left behind by every rebuild.
	image := ""
	var held []string
	if m, ok := e.seenMachine(); ok {
		image = m.Image
		if e.Cfg.URLs.Enabled {
			ports = e.hostPorts(m)
		}
		held = e.heldAddrs(m)
	}
	e.seen = nil
	setBranchable(e.Scope.Key, false)
	err := e.VM.Delete(e.Scope.Key)
	if err == nil && len(ports) > 0 {
		removeRoutesTo(ports)
	}
	if err == nil {
		awaitFreed(held, 5*time.Second)
	}
	// After the delete, and regardless of whether it succeeded: Delete tolerates an already-gone
	// machine, so a failure here means something else, and keeping a mark for a machine that may
	// not exist only delays a prune.
	vm.ForgetOwned(e.VM, e.Scope.Key)
	if err == nil {
		ForgetScope(e.Scope.Key, e.VM.Name())
		e.forgetBuildTag(image)
	}
	return err
}

// heldAddrs are the host addresses the sandbox m publishes, by its port labels, on the address its
// forward names, or 127.0.0.1 where no forward in the configuration names one.
func (e *Env) heldAddrs(m vm.Machine) []string {
	var out []string
	for _, host := range PortsOf(m) {
		at := net.JoinHostPort("127.0.0.1", host)
		for _, p := range e.Cfg.Network.Ports {
			for _, a := range vm.HostAddrs(p) {
				if _, port, _ := net.SplitHostPort(a); port == host {
					at = a
				}
			}
		}
		if !slices.Contains(out, at) {
			out = append(out, at)
		}
	}
	return out
}

// awaitFreed waits, up to limit, for the host addresses a deleted sandbox published to be free.
// docker under OrbStack keeps listening on a removed container's forwards for half a second and
// more, so `up --recreate` with the same ports, or `down` followed at once by `up`, found its own
// former ports in use about half the time and failed the create.
func awaitFreed(addrs []string, limit time.Duration) {
	for deadline := time.Now().Add(limit); ; time.Sleep(100 * time.Millisecond) {
		busy := false
		for _, at := range addrs {
			if !vm.HostPortFree(at) {
				busy = true
				break
			}
		}
		if !busy || time.Now().After(deadline) {
			return
		}
	}
}

// discardCreated deletes the sandbox an interrupted provisioning created, and asks again while the
// backend still lists it: one delete whose error was dropped left a half-made machine behind.
func (e *Env) discardCreated() {
	for i := 0; i < 3; i++ {
		err := e.deleteVM()
		if _, ok, serr := e.VM.Status(e.Scope.Key); err == nil && serr == nil && !ok {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (e *Env) forkPrefix() string { return e.Scope.Key + "-f" }

// PrepareFork restarts this scope's sandbox as a branch source. That is all it does: the worktree
// stays the live mount every child will share, because smolvm cannot branch anything else.
func (e *Env) PrepareFork() error {
	brancher, ok := e.VM.(vm.Brancher)
	if !ok {
		return vm.Unsupported(e.VM, "fork a sandbox",
			"copy-on-write branching needs a hypervisor; set backend = \"smolvm\"")
	}
	if _, err := e.Ensure(true, false); err != nil {
		return err
	}
	if err := e.stopVM(); err != nil {
		return err
	}
	if err := brancher.StartBranchable(e.Scope.Key); err != nil {
		setBranchable(e.Scope.Key, false)
		return err
	}
	setBranchable(e.Scope.Key, true)
	// The restart ended the `start` services, and `up` then reported the sandbox running without
	// them: its provisioned stamp said ready. They are launched again, and the children branched
	// from it start with them.
	e.resumeServices("preparing the fork")
	e.event(obs.Provision, obs.OK, 0, map[string]any{"kind": "fork-prepare"})
	return nil
}

// Fork branches count children off this scope's prepared sandbox and returns their names.
func (e *Env) Fork(count int) ([]string, error) {
	brancher, ok := e.VM.(vm.Brancher)
	if !ok {
		return nil, vm.Unsupported(e.VM, "fork a sandbox",
			"copy-on-write branching needs a hypervisor; set backend = \"smolvm\"")
	}
	if !Branchable(e.Scope.Key) {
		return nil, &Error{
			Reason: "this sandbox was not started as a branch source, so it cannot be forked. Preparing restarts it, which ends whatever is running in it",
			Cause:  "NOT_FORKABLE", Scope: e.Scope, Fix: "boxer fork --prepare",
		}
	}
	start := time.Now()
	names, err := brancher.Branch(vm.BranchSpec{
		From: e.Scope.Key, NamePrefix: e.forkPrefix(), Count: count, SecretEnv: e.HostSecrets(),
	})
	outcome := obs.OK
	if err != nil {
		outcome = obs.Failed
	}
	e.event(obs.Provision, outcome, time.Since(start), map[string]any{"kind": "fork", "count": count})
	// A child is a copy of a provisioned parent, services and all; without the mark its first
	// command provisioned it again and launched the services a second time.
	for _, n := range names {
		setProvisioned(n, "ok")
		// A child whose copy did not carry the services running, a fresh boot, launches them;
		// one that did is left alone (startServices checks the boot).
		if c, cerr := e.At(n); cerr == nil {
			if serr := c.startServices(); serr != nil {
				fmt.Fprintf(e.Stderr, "boxer: starting the services of %s: %v\n", n, serr)
			}
		}
	}
	// The children made before a failure are returned with it: they are running, and a caller
	// that is not told about them cannot remove them.
	return names, err
}

// Forks lists this scope's children.
func (e *Env) Forks() ([]vm.Machine, error) {
	all, err := e.VM.List()
	if err != nil {
		return nil, err
	}
	var out []vm.Machine
	for _, m := range all {
		if ParentOf(m.Name) == e.Scope.Key {
			out = append(out, m)
		}
	}
	return out, nil
}

// ResolveName turns what a person typed — a scope key, a slug, or a fork child's either form —
// into the machine name. A slug is derived from the key, so the only way back is to look at what
// exists; an unknown name is returned unchanged so the caller's own "no such sandbox" is what the
// reader sees.
//
// A two-word name carries 12 bits, so two sandboxes can share one; then the name is refused rather
// than taken to mean whichever was listed first, and the keys are given to choose from.
func ResolveName(client vm.Backend, name string) (string, error) {
	if _, ok, err := client.Status(name); err == nil && ok {
		return name, nil
	}
	all, err := client.List()
	if err != nil {
		return name, nil
	}
	var keys []string
	for _, m := range all {
		if scope.Slug(m.Name) == name {
			keys = append(keys, m.Name)
		}
	}
	switch len(keys) {
	case 0:
		return name, nil
	case 1:
		return keys[0], nil
	}
	return "", &Error{Reason: fmt.Sprintf("%q names %d sandboxes: %s", name, len(keys), strings.Join(keys, ", ")),
		Cause: "AMBIGUOUS_NAME", Fix: "name it by its key: " + keys[0]}
}

// worktreeKey is the scope whose worktree this is. A fork child shares its parent's worktree, so
// the worktree's markers (setup, prep) are the parent's: keyed by the child, every child looked
// like a worktree never set up, and `run --scope <child>` ran `npm ci` into the parent's files.
func (e *Env) worktreeKey() string {
	if p := ParentOf(e.Scope.Key); p != "" {
		return p
	}
	return e.Scope.Key
}

// At returns this Env pointed at another sandbox by name — a fork child, or any sandbox a
// listing named. The configuration and the worktree stay this scope's, because a child is a
// branch of this worktree and has no other one; only the machine changes.
func (e *Env) At(name string) (*Env, error) {
	name, err := ResolveName(e.VM, name)
	if err != nil {
		return nil, err
	}
	// Owned, as for down --scope: on docker, `--scope postgres` would otherwise exec in a
	// container boxer did not make.
	if owned, err := vm.OwnsName(e.VM, name); err != nil {
		return nil, err
	} else if !owned {
		return nil, &Error{Reason: fmt.Sprintf("no sandbox named %q", name), Cause: "NO_SUCH_SCOPE",
			Scope: e.Scope, Fix: "boxer ls"}
	}
	out := *e
	out.seen = nil // a different machine: the memo describes this Env's, not that one's
	out.Scope.Key = name
	return &out, nil
}
