package box

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// The first worktree of a commit pays for `npm ci`, and so did every one after it. With setup_inputs,
// what `setup` made in one worktree is kept, and the next worktree whose inputs are the same gets a
// copy-on-write clone of it, which takes a fraction of a second and no disk, in place of running setup.
//
// Two rules keep that from going wrong quietly. What is kept comes only from a worktree with no change
// in it, at a commit that is already in the default branch, the first time setup runs there: code in one
// sandbox cannot put a file into another's. And the clone is made only where none of it exists yet.

// setupsDir holds one directory for each kept result: `list` names what setup made, `tree` holds it, and
// `volumes` what it put in the named volumes.
func setupsDir() string { return filepath.Join(stateRoot(), "setups") }

// keptSetups is how many results a repository keeps, and keptFor for how long after their last use.
const (
	keptSetups = 3
	keptFor    = 14 * 24 * time.Hour
)

// setupKey names the result of setup in this worktree, or "" and why it has no name. It goes by the
// configuration alone: it is worked out while the sandbox is being made, and again once it runs.
func (e *Env) setupKey() (key, why string) {
	specs := e.Cfg.SetupInputs
	if len(specs) == 0 || len(e.Cfg.Setup) == 0 || e.Git.CommonDir == "" || !vm.CapsOf(e.VM).HostMounts {
		return "", ""
	}
	for i, s := range specs {
		specs = slices.Clone(specs)
		specs[i] = ":(top,glob)" + s
		if s == "*" {
			specs[i] = ":(top)" // the whole tree
		}
	}
	changed, err := scope.GitCommand(e.Scope.Root, append([]string{"status", "--porcelain", "--untracked-files=normal", "--"}, specs...)...).Output()
	if err != nil {
		return "", "git could not compare setup_inputs"
	}
	if len(changed) > 0 {
		return "", "a file in setup_inputs is changed here"
	}
	tree, err := scope.GitCommand(e.Scope.Root, append([]string{"ls-files", "-s", "-z", "--"}, specs...)...).Output()
	if err != nil || len(tree) == 0 {
		return "", "setup_inputs matches no file git tracks"
	}
	at := e.Cfg.MountAt
	if e.Inside() || at == e.Scope.Root {
		at = "host"
	}
	var image string
	if e.Cfg.Build != "" {
		image = e.buildTag() // the image built from it has a name of this worktree's own
	} else {
		image, _ = e.Image()
	}
	h := sha256.New()
	for _, s := range append([]string{e.VM.Name(), runtime.GOARCH, EnvKey(image, e.Cfg), e.Cfg.User, at, setupHash(e.Cfg), string(tree)},
		append(slices.Clone(specs), e.Cfg.Volumes...)...) {
		fmt.Fprintf(h, "%d:%s", len(s), s)
	}
	repo := sha256.Sum256([]byte(e.Git.CommonDir))
	return hex.EncodeToString(repo[:4]) + "-" + hex.EncodeToString(h.Sum(nil)[:12]), ""
}

// firstSetup reports, once, that setup has not run in this worktree before. Code in the sandbox can take
// away the marker in the worktree's git directory, and leave a file for the next setup to pick up; it
// cannot reach this record. A worktree made again at the same path is another directory, and so new.
func (e *Env) firstSetup() bool {
	sum := sha256.Sum256([]byte(e.Scope.Root))
	p, want := filepath.Join(stateRoot(), firstSetups, hex.EncodeToString(sum[:8])), dirID(e.Scope.Root)
	if had, _ := os.ReadFile(p); want == "" || string(had) == want {
		return false
	}
	return os.MkdirAll(filepath.Dir(p), 0o755) == nil && os.WriteFile(p, []byte(want), 0o644) == nil
}

const firstSetups = "first-setup"

// sweepWorktreeRecords removes the records, of a first setup, an inherited approval, a floor and a session, whose worktree
// is gone.
func sweepWorktreeRecords() (removed int) {
	files, _ := filepath.Glob(filepath.Join(stateRoot(), firstSetups, "*"))
	trust, _ := filepath.Glob(filepath.Join(stateRoot(), "trust", "sb-*"))
	floors, _ := filepath.Glob(filepath.Join(stateRoot(), "floor", "sb-*"))
	sessions, _ := filepath.Glob(filepath.Join(stateRoot(), hookSessions, "*"))
	for _, p := range slices.Concat(files, trust, floors, sessions) {
		b, _ := os.ReadFile(p)
		_, root, _ := strings.Cut(strings.TrimSpace(string(b)), " /")
		if root = "/" + root; root == "/" {
			continue // a person's approval names no directory, and stays
		}
		if _, err := os.Stat(root); os.IsNotExist(err) && os.Remove(p) == nil {
			removed++
		}
	}
	return removed
}

// untracked lists what git does not track in the worktree, a directory with nothing tracked in it as
// one entry, and how many of them no ignore rule covers. ok is false when a tracked file is changed.
func (e *Env) untracked() (paths []string, stray int, ok bool) {
	out, err := scope.GitCommand(e.Scope.Root, "status", "--porcelain", "-z", "--untracked-files=normal", "--ignored=traditional", "--no-renames").Output()
	if err != nil {
		return nil, 0, false
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if line == "" {
			continue
		}
		switch line[:3] {
		case "?? ":
			stray++
		case "!! ":
		default:
			return nil, 0, false
		}
		paths = append(paths, strings.TrimSuffix(line[3:], "/"))
	}
	return paths, stray, true
}

// merged reports whether the commit the worktree at root is on is in the repository's default branch:
// the remote's, or what the main checkout has, which may be ahead of it.
func merged(root string) bool {
	in := func(branch string) bool {
		return scope.GitCommand(root, "merge-base", "--is-ancestor", "HEAD", branch).Run() == nil
	}
	if in("refs/remotes/origin/HEAD") {
		return true
	}
	_, head := mainCheckout(root)
	return head != "" && in(head)
}

// mainCheckout is the branch the main checkout is on, "" when on none, and its commit.
func mainCheckout(root string) (branch, head string) {
	out, err := scope.GitCommand(root, "worktree", "list", "--porcelain").Output()
	main, _, more := strings.Cut(string(out), "\n\n")
	_, rest, found := strings.Cut(main, "\nHEAD ")
	if err != nil || !more || !found {
		return "", ""
	}
	head, rest, _ = strings.Cut(rest, "\n")
	branch, _ = strings.CutPrefix(rest, "branch refs/heads/")
	if branch == rest {
		branch = ""
	}
	return branch, head
}

// DefaultBranch is the repository's default branch and its commit: the remote's, or else what the main
// checkout has.
func DefaultBranch(root string) (name, commit string) {
	const remote = "refs/remotes/origin/HEAD"
	if out, err := scope.GitCommand(root, "rev-parse", "--verify", "--quiet", remote+"^{commit}").Output(); err == nil {
		name, _ := scope.GitCommand(root, "rev-parse", "--abbrev-ref", remote).Output()
		return strings.TrimSpace(string(name)), strings.TrimSpace(string(out))
	}
	branch, head := mainCheckout(root)
	return firstNonEmpty(branch, head), head
}

// fingerprint is a record of what setup finds in place, so that a change to it can be told afterwards.
// It is bounded: a worktree that already holds a tree of dependencies is not a new one.
func fingerprint(root *os.Root, paths []string) (string, bool) {
	var b strings.Builder
	n := 0
	for _, p := range paths {
		err := fs.WalkDir(root.FS(), p, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if n++; n > 2000 {
				return errors.New("too many files")
			}
			if !d.IsDir() {
				fmt.Fprintf(&b, "%s\x00%d\x00%d\x00", p, info.Size(), info.ModTime().UnixNano())
			}
			return nil
		})
		if err != nil {
			return "", false
		}
	}
	return b.String(), true
}

// keepSetup is called before setup runs, and what it returns once setup has succeeded. When the result is
// not kept it says why: the next worktree runs setup again, and a person would wonder.
func (e *Env) keepSetup() (after func()) {
	not := func(why string) {
		// boxer verify's own worktree is gone in a moment, and its commit is seldom a merged one.
		if why != "" && !strings.HasPrefix(e.Scope.Root, filepath.Join(stateRoot(), "verify")) {
			fmt.Fprintf(e.Stderr, "boxer: the next worktree runs setup again: %s\n", why)
		}
	}
	first := e.firstSetup()
	key, why := e.setupKey()
	if key == "" {
		return func() { not(why) }
	}
	if !first {
		return func() {} // the worktree is no longer as git made it
	}
	dir := filepath.Join(setupsDir(), key)
	if exists(filepath.Join(dir, "list")) {
		return func() {}
	}
	if !merged(e.Scope.Root) {
		return func() {
			not("this commit is not in the default branch, and only what setup makes from there is reused")
		}
	}
	root, err := os.OpenRoot(e.Scope.Root)
	if err != nil {
		return func() { not(err.Error()) }
	}
	was, stray, clean := e.untracked()
	before, small := fingerprint(root, was)
	for _, m := range e.namedVolumes() {
		ents, err := os.ReadDir(m)
		small = small && err == nil && len(ents) == 0 // what is in one already is this worktree's
	}
	return func() {
		defer func() { _ = root.Close() }()
		start := time.Now()
		_, _, _ = e.rootOutput("sync") // what the guest wrote last, onto the host
		found, _, still := e.untracked()
		again, same := fingerprint(root, was)
		keyNow, _ := e.setupKey()
		switch {
		case !clean || stray > 0:
			not("there was a file here that is not in the commit before setup ran")
			return
		case !small:
			not("this worktree already held what setup makes, or data in its volumes")
			return
		case !still || !same || again != before || keyNow != key:
			not("setup changed a file that was here before it")
			return
		}
		made := slices.DeleteFunc(found, func(p string) bool { return slices.Contains(was, p) })
		tmp := dir + ".tmp-" + strconv.Itoa(os.Getpid())
		if err := e.keep(root, tmp, made); err != nil {
			_ = os.RemoveAll(tmp)
			not(err.Error())
			return
		}
		if os.Rename(tmp, dir) != nil { // another worktree kept the same result first
			_ = os.RemoveAll(tmp)
			return
		}
		e.event(obs.Provision, obs.OK, time.Since(start), map[string]any{"kind": "keep_setup", "paths": len(made)})
	}
}

// keep clones the paths setup made, and the named volumes, into tmp.
func (e *Env) keep(root *os.Root, tmp string, made []string) error {
	if err := os.MkdirAll(filepath.Join(tmp, "tree"), 0o700); err != nil {
		return err
	}
	tree, err := os.OpenRoot(filepath.Join(tmp, "tree"))
	if err != nil {
		return err
	}
	defer func() { _ = tree.Close() }()
	for _, p := range made {
		if err := cloneInto(root, tree, p); err != nil {
			return err
		}
	}
	if e.MountAt() == e.Scope.Root {
		if p := namesPath(filepath.Join(tmp, "tree"), e.Scope.Root); p != "" {
			return fmt.Errorf("%s holds this worktree's path and would not work in another; without `mount_at = \"host\"` the path is the same in every sandbox", p)
		}
	}
	for name, host := range e.namedVolumes() {
		if err := cloneChildren(host, filepath.Join(tmp, "volumes", name)); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(tmp, "list"), []byte(strings.Join(made, "\x00")), 0o600)
}

// namesPath finds a file in tree that has at written into it where a program would follow it: a script's
// interpreter, a link, or a Python environment.
func namesPath(tree, at string) (found string) {
	_ = filepath.WalkDir(tree, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(tree, p)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			if to, _ := os.Readlink(p); to == at || strings.HasPrefix(to, at+"/") {
				found = rel
			}
		case d.Name() == "pyvenv.cfg":
			found = rel
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil || info.Mode()&0o111 == 0 {
				return nil
			}
			if f, err := os.Open(p); err == nil {
				head := make([]byte, 512)
				n, _ := io.ReadFull(f, head)
				_ = f.Close()
				if line, _, _ := bytes.Cut(head[:n], []byte("\n")); bytes.HasPrefix(line, []byte("#!")) && bytes.Contains(line, []byte(at+"/")) {
					found = rel
				}
			}
		}
		if found != "" {
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// reuseSetup puts the kept result of the same setup into this worktree and records setup as done. It
// reports whether it did; when it did not, nothing is left behind and setup runs.
func (e *Env) reuseSetup() bool {
	if len(e.Cfg.SetupInputs) == 0 || len(e.Cfg.Setup) == 0 {
		return false
	}
	marker := setupMarkerPath(e.Scope.Root, e.worktreeKey(), e.Cfg)
	if exists(marker) {
		return false
	}
	key, _ := e.setupKey()
	if key == "" {
		return false
	}
	start := time.Now()
	dir := filepath.Join(setupsDir(), key)
	b, err := os.ReadFile(filepath.Join(dir, "list"))
	if err != nil {
		return false
	}
	var paths []string
	if len(b) > 0 {
		paths = strings.Split(string(b), "\x00")
	}
	tree, err := os.OpenRoot(filepath.Join(dir, "tree"))
	if err != nil {
		return false
	}
	defer func() { _ = tree.Close() }()
	root, err := os.OpenRoot(e.Scope.Root)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	for _, p := range paths {
		if _, err := root.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	if len(e.Cfg.Volumes) > 0 {
		if _, err := e.volumeMounts(); err != nil {
			return false
		}
	}
	volumes := e.namedVolumes()
	for _, host := range volumes {
		if ents, err := os.ReadDir(host); err != nil || len(ents) > 0 {
			return false
		}
	}
	undo := func() {
		for _, p := range paths {
			_ = root.RemoveAll(p)
		}
		for _, host := range volumes {
			ents, _ := os.ReadDir(host)
			for _, ent := range ents {
				_ = os.RemoveAll(filepath.Join(host, ent.Name()))
			}
		}
	}
	for _, p := range paths {
		if err := cloneInto(tree, root, p); err != nil {
			undo()
			return false
		}
	}
	for name, host := range volumes {
		if err := cloneChildren(filepath.Join(dir, "volumes", name), host); err != nil {
			undo()
			return false
		}
	}
	if os.MkdirAll(filepath.Dir(marker), 0o755) != nil || os.WriteFile(marker, nil, 0o644) != nil {
		undo()
		return false
	}
	t := now()
	_ = os.Chtimes(filepath.Join(dir, "list"), t, t) // its last use
	what := "nothing"
	if len(paths) > 0 {
		what = strings.Join(paths, ", ")
	}
	if len(paths) > 3 {
		what = fmt.Sprintf("%s and %d more", strings.Join(paths[:3], ", "), len(paths)-3)
	}
	fmt.Fprintf(e.Stderr, "boxer: setup: cloned %s from an earlier setup with the same inputs (%.1fs)\n", what, time.Since(start).Seconds())
	e.event(obs.Provision, obs.OK, time.Since(start), map[string]any{"kind": "reuse_setup", "paths": len(paths)})
	return true
}

// namedVolumes are the scope's volumes on this host, by name.
func (e *Env) namedVolumes() map[string]string {
	out := map[string]string{}
	for _, v := range e.Cfg.Volumes {
		name, _, _ := strings.Cut(v, ":")
		out[name] = filepath.Join(VolumeDir(), e.Scope.Key, name)
	}
	return out
}

// cloneChildren clones what is in the directory from into to, which may already be mounted in a sandbox
// and so has to stay the directory it is. Its mode comes along: a database checks it.
func cloneChildren(from, to string) error {
	st, err := os.Stat(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(to, 0o700); err != nil {
		return err
	}
	a, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	b, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	ents, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, ent := range ents {
		if err := cloneInto(a, b, ent.Name()); err != nil {
			return err
		}
	}
	return os.Chmod(to, st.Mode().Perm())
}

// cloneInto makes to/p share its blocks with from/p. The directory around p is opened on each side
// inside its root and the clone is made from there, following no link: a worktree is also the
// sandbox's to write, and a link put in the way would have copied one of the host's files into it.
func cloneInto(from, to *os.Root, p string) error {
	if !filepath.IsLocal(p) {
		return fmt.Errorf("%q is not a path in the worktree", p)
	}
	dir, base := filepath.Split(p)
	dir = filepath.Clean(dir)
	if dir != "." {
		if err := to.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	a, err := from.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	b, err := to.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	return cloneAt(a, b, base)
}

// dropSetup forgets the result kept for this worktree's setup, for `up --rebuild`.
func (e *Env) dropSetup() {
	if key, _ := e.setupKey(); key != "" {
		dropKept(filepath.Join(setupsDir(), key))
	}
}

// dropKept moves a result out of the way first: a worktree cloning from it either has it or does not.
func dropKept(dir string) {
	gone := dir + ".tmp-gone"
	_ = os.Rename(dir, gone)
	_ = os.RemoveAll(gone)
}

// SweepSetups removes the results nobody has used for keptFor, and all but the newest few of each
// repository; all removes every one. It returns how many went, or with dry would.
func SweepSetups(all, dry bool) (removed int) {
	ents, _ := os.ReadDir(setupsDir())
	used := map[string]time.Time{}
	for _, ent := range ents {
		p := filepath.Join(setupsDir(), ent.Name())
		st, err := os.Stat(filepath.Join(p, "list"))
		if strings.Contains(ent.Name(), ".tmp-") || err != nil {
			if info, err := ent.Info(); err == nil && !dry && now().Sub(info.ModTime()) > time.Hour {
				_ = os.RemoveAll(p) // left by a boxer that was killed
			}
			continue
		}
		used[ent.Name()] = st.ModTime()
	}
	names := make([]string, 0, len(used))
	for name := range used {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int { return used[b].Compare(used[a]) })
	seen := map[string]int{}
	for _, name := range names {
		repo, _, _ := strings.Cut(name, "-")
		seen[repo]++
		if all || seen[repo] > keptSetups || now().Sub(used[name]) > keptFor {
			if removed++; !dry {
				dropKept(filepath.Join(setupsDir(), name))
			}
		}
	}
	return removed
}
