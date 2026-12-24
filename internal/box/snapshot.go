package box

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// The worktree is the sandbox's to write, so a careless command can destroy work that git has no copy
// of. Before a command boxer copies that work, tracked files that changed and untracked ones that are
// not ignored, into its own state, where neither the sandbox nor deleting the worktree reaches it.
//
// git says what changed and boxer copies the files as they are. git runs in a git directory of
// boxer's own, over the worktree's index and objects: the sandbox can write the worktree's git
// configuration, and one that is never read names no filter, hook or fsmonitor to run.
//
// Measured against writing git objects through an index of boxer's own, and a filesystem clone of the
// worktree, on 60 and on 20,000 files. Unchanged, the first two cost the same git process; with 500
// files changed the objects took 2.5 times as long, and hold what a clean filter made of a file. The
// clone took 125 ms every time on 20,000 files, holds what is ignored too, and ext4 has none.

const (
	snapshotFileMax  = 64 << 20           // a larger file is named in the snapshot and not kept
	snapshotStoreMax = 1 << 30            // for each worktree
	snapshotsMax     = 100                // for each worktree
	snapshotKeep     = 7 * 24 * time.Hour // since it was last what the worktree held
	snapshotGitMax   = 10 * time.Second
)

// Snapshot is a worktree's uncommitted work at one time.
type Snapshot struct {
	ID       string         `json:"id"`
	Worktree string         `json:"worktree"`
	Time     time.Time      `json:"time"`
	Commit   string         `json:"commit,omitempty"` // what HEAD was
	Files    []SnapshotFile `json:"files"`

	dirty bool // git saw something, whether or not it could be kept
}

// SnapshotFile is one path of a Snapshot: a file, a link, or a tracked file that was gone.
type SnapshotFile struct {
	Path string      `json:"path"`
	Sum  string      `json:"sum,omitempty"` // names the content under objects/
	Size int64       `json:"size,omitempty"`
	Mode os.FileMode `json:"mode,omitempty"`
	Link string      `json:"link,omitempty"`
	Gone bool        `json:"gone,omitempty"`
	Left string      `json:"left,omitempty"` // why it was not kept
	Seen string      `json:"seen,omitempty"` // changes when the file does
}

func (f SnapshotFile) kept() bool { return f.Sum != "" || f.Link != "" }

func (f SnapshotFile) same(g SnapshotFile) bool {
	return f.Sum == g.Sum && f.Link == g.Link && f.Mode == g.Mode
}

func snapshotsDir() string { return filepath.Join(stateRoot(), "snapshots") }

func snapshotStore(root string) string {
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(snapshotsDir(), hex.EncodeToString(sum[:6]))
}

// Snapshot keeps the worktree's uncommitted work if it changed since the last time. It never fails the
// command it comes before: it says once on stderr, unless that is nil, that it could not. ok is false
// when it did not look, and otherwise g is what gitState would say.
//
// Looking costs a `git status`, so it is not done again within ten times what it took: a tenth of the
// time at most, on any repository.
func (e *Env) Snapshot(stderr io.Writer) (g gitInfo, ok bool) {
	root := e.Scope.Root
	if !e.Cfg.Snapshots || root == "" || vm.Inside() {
		return g, false
	}
	store := snapshotStore(root)
	unlock, err := lockSnapshots(store)
	if err != nil {
		return g, false
	}
	defer unlock()
	last, failed := filepath.Join(store, "last"), filepath.Join(store, "failed")
	if st, err := os.Stat(last); err == nil {
		b, _ := os.ReadFile(last)
		took, _ := time.ParseDuration(string(b))
		if since := time.Since(st.ModTime()); since >= 0 && since < 10*took {
			return g, false
		}
	}
	start := time.Now()
	s, err := takeSnapshot(root, e.minFree(), nil)
	_ = os.WriteFile(last, []byte(time.Since(start).String()), 0o600)
	if err == nil {
		_ = os.Remove(failed)
		return gitInfo{s.Commit, s.dirty}, true
	}
	if stderr != nil && !exists(failed) {
		fmt.Fprintf(stderr, "boxer: warning: the uncommitted work here is not being kept, so a command that destroys it cannot be undone: %v\n", err)
		_ = os.WriteFile(failed, []byte(err.Error()), 0o600)
	}
	return g, false
}

func lockSnapshots(store string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		return nil, err
	}
	return lockFile(store + ".lock")
}

// takeSnapshot keeps the uncommitted work at root, and for a restore any file at the paths in also,
// whatever git says of it. What it returns has no ID when there was nothing to keep. The caller holds
// the store's lock.
func takeSnapshot(root string, minFree int64, also []string) (s Snapshot, err error) {
	store := snapshotStore(root)
	for _, d := range []string{"objects", "git/objects/info", "git/refs", "git/info"} {
		if err := os.MkdirAll(filepath.Join(store, d), 0o700); err != nil {
			return s, err
		}
	}
	s = Snapshot{Worktree: root, Time: time.Now().UTC()}
	paths, err := changedFiles(root, store, &s)
	if err != nil {
		return s, err
	}
	s.dirty = len(paths) > 0
	tree, err := os.OpenRoot(root)
	if err != nil {
		return s, err
	}
	defer func() { _ = tree.Close() }()

	all := snapshotsIn(store)
	var before Snapshot
	if len(all) > 0 {
		before, _ = readSnapshot(all[0])
	}
	had := map[string]SnapshotFile{}
	for _, f := range before.Files {
		had[f.Path] = f
	}
	var size, fresh int64
	seen := map[string]bool{}
	for i, p := range append(paths, also...) {
		if seen[p] || !inWorktree(p) {
			continue
		}
		seen[p] = true
		f := lookAt(tree, p)
		if f.Gone && i >= len(paths) {
			continue
		}
		if f.Size > snapshotFileMax {
			f = SnapshotFile{Path: p, Left: "larger than " + humanBytes(snapshotFileMax)}
		}
		if was := had[p]; was.Seen == f.Seen && f.Seen != "" {
			f = was
		} else {
			fresh += f.Size
		}
		size += f.Size
		s.Files = append(s.Files, f)
	}
	if size > snapshotStoreMax {
		return s, fmt.Errorf("%s of changed and untracked files, more than the %s kept; is a build directory missing from .gitignore?", humanBytes(size), humanBytes(snapshotStoreMax))
	}
	if free, crowded := packingWouldCrowdTheDisk(minFree); crowded && fresh > 0 {
		return s, fmt.Errorf("%s free, below min_free_gb", humanBytes(free))
	}
	for i, f := range s.Files {
		if f.Sum == "" && f.Link == "" && f.Left == "" && !f.Gone {
			s.Files[i] = keepFile(tree, f, filepath.Join(store, "objects"))
		}
	}
	if !slices.ContainsFunc(s.Files, SnapshotFile.kept) {
		return s, nil
	}
	if s.Commit == before.Commit && slices.Equal(s.Files, before.Files) {
		before.dirty = s.dirty
		now := time.Now()
		return before, os.Chtimes(all[0], now, now)
	}
	b, err := json.Marshal(s)
	if err != nil {
		return s, err
	}
	sum := sha256.Sum256(b)
	s.ID = hex.EncodeToString(sum[:4])
	if b, err = json.Marshal(s); err != nil {
		return s, err
	}
	if err := writeAtomic(filepath.Join(store, s.ID+".json"), b, 0o600); err != nil {
		return s, err
	}
	// A few over the count before it is brought back: reading them all is what costs.
	// Not in a restore, which has yet to read what this could remove.
	if used, _ := dirSize(filepath.Join(store, "objects")); also == nil && (used > snapshotStoreMax || len(all) > snapshotsMax+20) {
		pruneSnapshots(store, time.Now())
	}
	return s, nil
}

// inWorktree refuses a path that leaves the worktree, and one inside a .git: put back in a new clone, a
// hook or a configuration the sandbox wrote there would run on the host.
func inWorktree(p string) bool {
	return filepath.IsLocal(p) && !strings.HasSuffix(p, "/") && // a repository inside this one
		!slices.ContainsFunc(strings.Split(p, "/"), func(c string) bool { return strings.EqualFold(c, ".git") })
}

// changedFiles asks git what differs from HEAD at root, and sets the snapshot's commit. A root without a
// repository has no commit and every file is one git has no copy of.
func changedFiles(root, store string, s *Snapshot) ([]string, error) {
	dir, common, linked := linkedGit(root)
	if !linked {
		dir = filepath.Join(root, ".git")
		if st, err := os.Lstat(dir); err == nil && !st.IsDir() { // a submodule's, or one kept elsewhere
			out, err := scope.GitCommand(root, "rev-parse", "--absolute-git-dir").Output()
			if err != nil {
				return nil, fmt.Errorf("git could not find the repository: %w", err)
			}
			dir = strings.TrimSpace(string(out))
		}
		common = dir
	}
	s.Commit = headOf(root, dir, common)
	head, format := s.Commit, ""
	if head == "" {
		head = "ref: refs/heads/none"
	} else if len(head) == 64 {
		format = "[extensions]\n\tobjectformat = sha256\n"
	}
	exclude, _ := config.ReadGuestFile(filepath.Join(common, "info", "exclude"), "", config.MaxConfigBytes)
	own := filepath.Join(store, "git")
	for name, text := range map[string]string{
		"HEAD":                    head + "\n",
		"config":                  "[core]\n\trepositoryformatversion = 1\n\tbare = false\n" + format,
		"info/exclude":            string(exclude),
		"objects/info/alternates": filepath.Join(common, "objects") + "\n",
	} {
		if err := os.WriteFile(filepath.Join(own, name), []byte(text), 0o600); err != nil {
			return nil, err
		}
	}
	out, err := snapshotGit(store, root, filepath.Join(dir, "index"), nil,
		"status", "--porcelain", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=all")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, line := range strings.Split(out, "\x00") {
		if len(line) > 3 {
			paths = append(paths, line[3:])
		}
	}
	slices.Sort(paths)
	return paths, nil
}

// snapshotGit runs git in the store's own git directory, over the files at tree.
func snapshotGit(store, tree, index string, stdin io.Reader, args ...string) (string, error) {
	own := filepath.Join(store, "git")
	cmd := scope.GitCommand(tree, args...)
	cmd.Env = append(cmd.Env, "GIT_DIR="+own, "GIT_COMMON_DIR="+own, "GIT_WORK_TREE="+tree, "GIT_INDEX_FILE="+index)
	var out, said bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &out, &said
	if err := cmd.Start(); err != nil {
		return "", err
	}
	stop := time.AfterFunc(snapshotGitMax, func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	if !stop.Stop() {
		return "", fmt.Errorf("git %s took more than %s", args[0], snapshotGitMax)
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, firstLineOf(strings.TrimSpace(said.String())))
	}
	return out.String(), nil
}

// headOf is the commit checked out at root, or "". A branch is nearly always a file of its own, and
// reading it saves starting git.
func headOf(root, dir, common string) string {
	b, err := config.ReadGuestFile(filepath.Join(dir, "HEAD"), "", 4096)
	if err != nil {
		return ""
	}
	at := strings.TrimSpace(string(b))
	if ref, ok := strings.CutPrefix(at, "ref: "); ok && refName.MatchString(ref) {
		b, _ = config.ReadGuestFile(filepath.Join(common, ref), "", 4096)
		at = strings.TrimSpace(string(b))
	}
	if !objectID.MatchString(at) {
		out, _ := scope.GitCommand(root, "rev-parse", "--verify", "--quiet", "HEAD").Output()
		at = strings.TrimSpace(string(out))
	}
	return at
}

// lookAt describes the file at p without reading it or following a link there.
func lookAt(tree *os.Root, p string) SnapshotFile {
	f := SnapshotFile{Path: p}
	info, err := tree.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		f.Gone = true
	case err != nil:
		f.Left = errText(err)
	case info.Mode()&os.ModeSymlink != 0:
		if f.Link, err = tree.Readlink(p); err != nil {
			f.Left = errText(err)
		}
	case !info.Mode().IsRegular():
		f.Left = "not a regular file"
	default:
		f.Size, f.Mode = info.Size(), info.Mode().Perm()
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			f.Seen = fmt.Sprintf("%d %d %d %d", st.Ino, info.Size(), info.ModTime().UnixNano(), changedAt(st))
		}
	}
	return f
}

// keepFile copies the file f describes under its content's name.
func keepFile(tree *os.Root, f SnapshotFile, objects string) SnapshotFile {
	left := func(err error) SnapshotFile { return SnapshotFile{Path: f.Path, Left: errText(err)} }
	src, err := openGuest(tree, f.Path)
	if err != nil {
		return left(err)
	}
	defer func() { _ = src.Close() }()
	tmp, err := os.CreateTemp(objects, "tmp-*")
	if err != nil {
		return left(err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, snapshotFileMax+1))
	if err = errors.Join(err, tmp.Close()); err == nil && n > snapshotFileMax {
		err = errors.New("larger than " + humanBytes(snapshotFileMax))
	}
	if err != nil {
		return left(err)
	}
	f.Sum, f.Size = hex.EncodeToString(h.Sum(nil)), n
	if err := os.Rename(tmp.Name(), filepath.Join(objects, f.Sum)); err != nil {
		return left(err)
	}
	return f
}

// snapshotsIn lists a store's snapshot files, the one last seen first.
func snapshotsIn(store string) []string {
	files, _ := filepath.Glob(filepath.Join(store, "*.json"))
	slices.SortStableFunc(files, func(a, b string) int { return mtime(b).Compare(mtime(a)) })
	return files
}

func readSnapshot(path string) (s Snapshot, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// pruneSnapshots removes what is past its age, the count or the size, oldest first, and the content no
// snapshot names any more. The caller holds the store's lock.
func pruneSnapshots(store string, now time.Time) (removed int) {
	var size int64
	named := map[string]bool{}
	full := false
	for i, p := range snapshotsIn(store) {
		s, err := readSnapshot(p)
		for _, f := range s.Files {
			if f.Sum != "" && !named[f.Sum] {
				size += f.Size
			}
		}
		full = full || i >= snapshotsMax || i > 0 && size > snapshotStoreMax
		if err != nil || full || now.Sub(mtime(p)) > snapshotKeep {
			_ = os.Remove(p)
			removed++
			continue
		}
		for _, f := range s.Files {
			named[f.Sum] = true
		}
	}
	objects, _ := os.ReadDir(filepath.Join(store, "objects"))
	for _, o := range objects {
		if !named[o.Name()] {
			_ = os.Remove(filepath.Join(store, "objects", o.Name()))
		}
	}
	return removed
}

// sweepSnapshots prunes every store, and removes one that holds none.
func sweepSnapshots(now time.Time) (removed int) {
	stores, _ := filepath.Glob(filepath.Join(snapshotsDir(), "*.lock"))
	for _, lock := range stores {
		unlock, err := lockFileHow(lock, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			continue
		}
		store := strings.TrimSuffix(lock, ".lock")
		removed += pruneSnapshots(store, now)
		empty := len(snapshotsIn(store)) == 0
		if empty {
			_ = os.RemoveAll(store)
		}
		unlock()
		if empty {
			removeUnheldLock(lock)
		}
	}
	return removed
}

// Snapshots lists what is kept of the worktree at root, or of every worktree when root is empty, newest
// first.
func Snapshots(root string) (out []Snapshot) {
	stores := []string{snapshotStore(root)}
	if root == "" {
		stores, _ = filepath.Glob(filepath.Join(snapshotsDir(), "*"))
	}
	for _, store := range stores {
		for _, p := range snapshotsIn(store) {
			if s, err := readSnapshot(p); err == nil {
				out = append(out, s)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Snapshot) int { return b.Time.Compare(a.Time) })
	return out
}

// Restored is what RestoreSnapshot did.
type Restored struct {
	ID       string            `json:"id"`
	Worktree string            `json:"worktree"`
	Files    []string          `json:"files"`          // written
	Before   string            `json:"before"`         // the snapshot of what was there, or ""
	Left     map[string]string `json:"left,omitempty"` // not written, and why
}

var snapshotID = regexp.MustCompile(`^[0-9a-f]{8}$`)

// RestoreSnapshot puts back the files of the snapshot named id, and those that were as committed then and
// have changed or gone since. It keeps what is there first, and leaves alone a file it could not keep,
// one made since, and everything of git's: the index, HEAD, branches and the stash.
func RestoreSnapshot(id string, minFreeGB float64) (r Restored, err error) {
	found, _ := filepath.Glob(filepath.Join(snapshotsDir(), "*", id+".json"))
	if !snapshotID.MatchString(id) || len(found) == 0 {
		return r, &Error{Reason: fmt.Sprintf("no snapshot %q", id), Cause: "NO_SUCH_SNAPSHOT", Fix: "boxer restore --all"}
	}
	s, err := readSnapshot(found[0])
	if err != nil {
		return r, err
	}
	store := filepath.Dir(found[0])
	unlock, err := lockSnapshots(store)
	if err != nil {
		return r, err
	}
	defer unlock()
	r = Restored{ID: s.ID, Worktree: s.Worktree, Files: []string{}, Left: map[string]string{}}
	if err := os.MkdirAll(s.Worktree, 0o755); err != nil {
		return r, err
	}
	var paths []string
	for _, f := range s.Files {
		paths = append(paths, f.Path)
	}
	now, err := takeSnapshot(s.Worktree, int64(minFreeGB*(1<<30)), paths)
	if err != nil {
		return r, &Error{Reason: "what is there now could not be kept, so nothing was restored: " + err.Error(), Cause: "SNAPSHOT_FAILED",
			Scope: scope.Scope{Root: s.Worktree}, Fix: "make room or remove what is in the way, then: boxer restore " + id}
	}
	r.Before = now.ID
	tree, err := os.OpenRoot(s.Worktree)
	if err != nil {
		return r, err
	}
	defer func() { _ = tree.Close() }()
	there := map[string]SnapshotFile{}
	for _, f := range now.Files {
		there[f.Path] = f
	}
	put := func(f SnapshotFile, open func() (io.ReadCloser, error)) {
		at, is := there[f.Path]
		switch {
		case is && at.Left != "":
			r.Left[f.Path] = "what is there now could not be kept: " + at.Left
		case is && at.kept() && at.same(f):
		default:
			if err := putFile(tree, f, open); err != nil {
				r.Left[f.Path] = errText(err)
			} else {
				r.Files = append(r.Files, f.Path)
			}
		}
	}
	then := map[string]bool{}
	for _, f := range s.Files {
		then[f.Path] = true
		if f.Left != "" {
			r.Left[f.Path] = "it was not kept: " + f.Left
		} else if f.kept() {
			put(f, func() (io.ReadCloser, error) { return os.Open(filepath.Join(store, "objects", f.Sum)) })
		}
	}
	var committed []string
	for _, f := range now.Files {
		if !then[f.Path] {
			committed = append(committed, f.Path)
		}
	}
	if err := putCommitted(store, s.Commit, committed, put); err != nil {
		for _, f := range now.Files {
			if !then[f.Path] && f.Gone {
				r.Left[f.Path] = "it was as committed, and git could not read that: " + err.Error()
			}
		}
	}
	return r, nil
}

// putCommitted puts those of paths that commit has. git writes them somewhere else and boxer copies them
// from there, so that nothing but os.Root writes to a tree the sandbox can put links in.
func putCommitted(store, commit string, paths []string, put func(SnapshotFile, func() (io.ReadCloser, error))) error {
	if commit == "" || len(paths) == 0 {
		return nil
	}
	dir, err := os.MkdirTemp("", "boxer-restore-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	index, out := filepath.Join(dir, "index"), filepath.Join(dir, "files")
	if err := os.Mkdir(out, 0o700); err != nil {
		return err
	}
	if _, err := snapshotGit(store, out, index, nil, "read-tree", commit); err != nil {
		return err
	}
	names, err := snapshotGit(store, out, index, nil, "ls-files", "-z")
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for _, n := range strings.Split(names, "\x00") {
		has[n] = true
	}
	paths = slices.DeleteFunc(paths, func(p string) bool { return !has[p] })
	if len(paths) == 0 {
		return nil
	}
	if _, err := snapshotGit(store, out, index, strings.NewReader(strings.Join(paths, "\x00")+"\x00"), "checkout-index", "-f", "-z", "--stdin"); err != nil {
		return err
	}
	from, err := os.OpenRoot(out)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	for _, p := range paths {
		put(lookAt(from, p), func() (io.ReadCloser, error) { return from.Open(p) })
	}
	return nil
}

// putFile replaces the file at f.Path in one step, following no link out of tree and none at the path.
func putFile(tree *os.Root, f SnapshotFile, open func() (io.ReadCloser, error)) error {
	if err := tree.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.boxer-%d", f.Path, os.Getpid())
	if f.Link != "" {
		if err := tree.Symlink(f.Link, tmp); err != nil {
			return err
		}
	} else {
		src, err := open()
		if err != nil {
			return err
		}
		defer func() { _ = src.Close() }()
		dst, err := tree.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, src)
		if err = errors.Join(err, dst.Chmod(f.Mode), dst.Close()); err != nil {
			_ = tree.Remove(tmp)
			return err
		}
	}
	err := tree.Rename(tmp, f.Path)
	if err != nil {
		_ = tree.Remove(tmp)
	}
	return err
}
