package box

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// boxer's host state is a handful of small files per scope. Each one is safe to lose, which is
// what lets boxer keep them without a database, but "safe to lose" had quietly become "never
// removed": a host that had run the benchmark suite for a few weeks held 1,078 last-used stamps,
// 2,016 lock files, 528 run records and 222 setup markers for sandboxes that no longer existed.
// None of it is large; all of it is exactly the crap boxer promises not to leave behind.
//
// Two kinds, removed at two different moments:
//
//   - machine state describes a sandbox — when it last ran, what it last ran, whether it can be
//     forked, which URLs point at it. It goes the moment the sandbox is deleted.
//   - worktree state (the setup and prep markers) describes the files on the host, which outlive
//     the sandbox: `boxer down` followed by `boxer up` must not re-run `npm ci` into a worktree
//     that already has node_modules. It now lives in the worktree's git directory and goes with
//     the worktree; what is swept here is the copies left in the old location, once they are old.

// stateRoot is the directory every piece of boxer's host state lives under.
func stateRoot() string { return filepath.Dir(LastUsedDir()) }

// StateDir is stateRoot, for the commands that keep files of their own there.
func StateDir() string { return stateRoot() }

// ForgetScope removes the machine state of a sandbox that has just been deleted on backend.
// Worktree state is kept: see the package comment above. The scope's sandbox on another backend
// stays in the record of where it was created, so the warning about it outlives this one.
func ForgetScope(key, backend string) {
	root := stateRoot()
	_ = os.Remove(filepath.Join(root, "last-used", key))
	_ = os.Remove(filepath.Join(root, "provisioned", key))
	_ = os.Remove(filepath.Join(root, "gone", key))
	_ = os.Remove(warmPath(key))
	RemoveGit(key)
	forgetCreatedOn(key, backend)
	_ = os.Remove(RunRecordPath(key))
	_ = os.Remove(branchableMarker(key))
	unpublishURLs(key)
	removeLocks(key)
}

// removeLocks removes the scope's lock files in the state directory and under the user cache
// directory, each only if nobody holds it, and reports whether the state directory's went: a
// lock someone holds there means another boxer is at work on the scope.
func removeLocks(key string) bool {
	removed := removeUnheldLock(filepath.Join(stateRoot(), "locks", key))
	removeUnheldLock(hostLockPath(key))
	return removed
}

// staleAfter is how long worktree state and orphaned machine state survive their sandbox.
// ponytail: fixed rather than tied to idle_timeout, because the sweep cannot see sandboxes on a
// backend other than the configured one, and a week is long enough that a second backend's live
// sandboxes have touched their last-used stamp in the meantime.
const staleAfter = 7 * 24 * time.Hour

// SweepState removes per-scope state whose sandbox is not in live and which has not been touched
// for staleAfter. It is what bounds the state directory when sandboxes are deleted by something
// other than boxer — `docker rm`, a reinstalled runtime, a wiped smolvm store — so ForgetScope
// never ran. It returns how many files it removed.
func SweepState(live map[string]bool, now time.Time) int {
	root := stateRoot()
	removed := 0
	// The scope locks under the user cache directory are shared by every state directory, so no
	// one state directory's records say which are still wanted. One that is unheld, an hour old and
	// names no live sandbox is a scope that was removed some other way: its state directory deleted,
	// as the eval and smoke suites delete theirs.
	if dir, err := hostLockDir(); err == nil {
		entries, _ := os.ReadDir(dir)
		for _, ent := range entries {
			key := scopeKeyOf(ent.Name())
			info, ierr := ent.Info()
			if key == "" || live[key] || ierr != nil || now.Sub(info.ModTime()) < time.Hour {
				continue
			}
			if removeUnheldLock(hostLockPath(key)) {
				removed++
			}
		}
	}
	// Which harness's hooks ran where: by repository, so no scope's removal takes one with it.
	old, _ := filepath.Glob(filepath.Join(root, "heard", "*"))
	receipts, _ := filepath.Glob(filepath.Join(root, "receipts", "*"))
	for _, p := range append(old, receipts...) {
		keep := staleAfter
		if filepath.Base(filepath.Dir(p)) == "receipts" {
			keep = 90 * 24 * time.Hour
		}
		if st, err := os.Stat(p); err == nil && now.Sub(st.ModTime()) > keep {
			_ = os.Remove(p)
			removed++
		}
	}
	removed += sweepWorktreeRecords()
	removed += sweepSnapshots(now)
	stale := func(key string, info os.FileInfo) bool {
		if live[key] {
			return false
		}
		last := info.ModTime()
		if lu := LastUsed(key); lu.After(last) {
			last = lu
		}
		return now.Sub(last) > staleAfter
	}
	for _, dir := range []string{"last-used", "runs", "branchable", "setup", "prep", "locks", "provisioned", "backend", "builds", "gone", "warm"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			continue
		}
		for _, ent := range entries {
			key := scopeKeyOf(ent.Name())
			if key == "" {
				continue // not a per-scope file; leave anything boxer does not recognise alone
			}
			info, err := ent.Info()
			if err != nil || !stale(key, info) {
				continue
			}
			p := filepath.Join(root, dir, ent.Name())
			if dir == "locks" {
				if removeUnheldLock(p) {
					removed++
				}
				removeUnheldLock(hostLockPath(key)) // the same scope's lock under the user cache
				continue
			}
			if os.Remove(p) == nil {
				removed++
			}
		}
	}
	stands, _ := os.ReadDir(filepath.Join(root, "git"))
	for _, d := range stands {
		if info, err := os.Stat(recordPath(gitDirOf(d.Name()))); err == nil && stale(d.Name(), info) {
			RemoveGit(d.Name())
			removed++
		}
	}
	seeds, _ := os.ReadDir(seedsToDrop())
	for _, d := range seeds {
		if vm.RemoveSeed(d.Name()) && os.Remove(filepath.Join(seedsToDrop(), d.Name())) == nil {
			removed++
		}
	}
	// A pack being written lives in a hidden directory until it is whole; one whose writer was
	// killed is left there. A day is far longer than any pack takes.
	dirs, _ := filepath.Glob(filepath.Join(PackDir(), ".packing-*"))
	named, _ := filepath.Glob(filepath.Join(NamedPackDir(), ".packing-*"))
	dirs = append(dirs, named...)
	// Image archives a build saved for smolvm, unused for a week: each is a whole image, and an
	// edited Dockerfile leaves the old one behind under another name. A sandbox already created
	// from one keeps running; smolvm unpacked it at create.
	archives, _ := filepath.Glob(filepath.Join(root, "images", "*.tar*"))
	for _, a := range archives {
		if info, err := os.Stat(a); err == nil && now.Sub(info.ModTime()) > staleAfter && os.Remove(a) == nil {
			removed++
		}
	}
	for _, d := range dirs {
		if info, err := os.Stat(d); err == nil && now.Sub(info.ModTime()) > 24*time.Hour && os.RemoveAll(d) == nil {
			removed++
		}
	}
	return removed
}

// scopeKeyOf extracts "sb-<12 hex>" from a state file name ("sb-…", "sb-….json", "sb-…-a1b2c3d4").
func scopeKeyOf(name string) string {
	if !strings.HasPrefix(name, "sb-") || len(name) < 15 {
		return ""
	}
	key := name[:15]
	for _, c := range key[3:] {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return ""
		}
	}
	return key
}

// removeUnheldLock deletes a lock file only if nobody holds it. Unlinking a held lock would let
// the next boxer create a fresh file and lock that instead, and two processes would each believe
// they held the scope. Taking the lock first, without waiting, makes the removal safe: whoever
// comes next blocks on nothing and creates a new file, which is exactly what they would have done.
func removeUnheldLock(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close() //nolint:errcheck // closing releases the flock
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	return os.Remove(path) == nil
}

// HostBackend is the backend a host-wide command (ls, gc, stop, rm) should look at from cwd: the
// one this checkout's configuration names, or "" for BOXER_BACKEND and then the default. A
// checkout that does not resolve still yields its configured backend when it has one.
func HostBackend(cwd string) string {
	e, err := Resolve(cwd, "", scope.Identity{})
	if e == nil || err != nil && e.Cfg.Backend == "" {
		return ""
	}
	return e.Cfg.Backend
}

// provisioned is how the scope's sandbox's last provisioning ended: "ok", "failed" (setup ran and
// failed), "unready" (its services did not start or pass `ready`), or "" when it never finished, which the next command treats as not provisioned.
func provisioned(key string) string {
	b, err := os.ReadFile(filepath.Join(stateRoot(), "provisioned", key))
	if err != nil {
		return ""
	}
	if f := strings.Fields(string(b)); len(f) > 0 {
		return f[0]
	}
	return "ok" // an empty file is the form before the outcome was recorded
}

// provisionedSetup reports whether the scope's last provisioning ran the setup list whose hash is
// setup. A running sandbox is otherwise taken as ready without looking at setup at all, so a list
// changed under it never ran. A record from before the hash was kept is taken as matching.
func provisionedSetup(key, setup string) bool {
	b, _ := os.ReadFile(filepath.Join(stateRoot(), "provisioned", key))
	f := strings.Fields(string(b))
	return len(f) < 2 || f[1] == setup
}

// provisionedField is field n of the scope's provisioning record — outcome, setup hash, and the
// hash of the `start` list its services run — or "".
func provisionedField(key string, n int) string {
	b, _ := os.ReadFile(filepath.Join(stateRoot(), "provisioned", key))
	if f := strings.Fields(string(b)); len(f) > n {
		return f[n]
	}
	return ""
}

// restamp rewrites a provisioning record that has a setup hash: its outcome, unless outcome is
// empty, and the `start` list its services run, unless start is.
func restamp(key, outcome, start string) {
	b, _ := os.ReadFile(filepath.Join(stateRoot(), "provisioned", key))
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return
	}
	if outcome != "" {
		f[0] = outcome
	}
	if start != "" {
		f = append(f[:2], start)
	}
	setProvisioned(key, strings.Join(f, " "))
}

func setProvisioned(key, outcome string) {
	p := filepath.Join(stateRoot(), "provisioned", key)
	if outcome == "" {
		_ = os.Remove(p)
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
		_ = os.WriteFile(p, []byte(outcome+"\n"), 0o644)
	}
}

// createdOn lists the backends that created the scope's sandbox and have not deleted it, one per
// line of the record. A change of `backend` leaves the old sandbox running where nothing on the new
// one sees it; the record held one name, which the new backend's create overwrote, so once the new
// sandbox was down nothing warned of the old one any more.
func createdOn(key string) []string {
	b, _ := os.ReadFile(filepath.Join(stateRoot(), "backend", key))
	return strings.Fields(string(b))
}

func setCreatedOn(key, backend string) {
	writeCreatedOn(key, append(slices.DeleteFunc(createdOn(key), func(b string) bool { return b == backend }), backend))
}

// forgetCreatedOn takes backend out of the scope's record, after its sandbox was deleted there. An
// empty backend, for a caller that cannot say which, takes the whole record.
func forgetCreatedOn(key, backend string) {
	left := slices.DeleteFunc(createdOn(key), func(b string) bool { return b == backend })
	if backend == "" {
		left = nil
	}
	writeCreatedOn(key, left)
}

func writeCreatedOn(key string, backends []string) {
	p := filepath.Join(stateRoot(), "backend", key)
	if len(backends) == 0 {
		_ = os.Remove(p)
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
		_ = os.WriteFile(p, []byte(strings.Join(backends, "\n")+"\n"), 0o644)
	}
}
