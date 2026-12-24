package box

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/decide"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/sh"
)

// A linked worktree's .git is a file naming a directory inside the main repository's .git, which is
// outside the mount: git in the sandbox said "not a git repository", and so did everything that asks
// it something, lint-staged and a build that stamps its version among them. Mounting the main .git
// would fix that by handing every branch, every other worktree and the hooks the host runs to any
// postinstall script in the sandbox.
//
// So with sandbox_git the sandbox gets a stand-in for the shared directory. It has its own config and
// hooks, a copy of the refs, and an object store of its own backed by the real one, mounted read-only.
// Only the worktree's own git directory (its index and HEAD) is the real one. What git writes to the
// stand-in is brought back while a command runs and when it ends: objects after their content is
// checked against their name, refs through git, and nothing is ever deleted.

// guestObjects is where the real object store appears in the guest, read-only.
const guestObjects = "/boxer-git-objects"

// gitRecord is what boxer remembers of a sandbox's git, in a file no sandbox can write.
type gitRecord struct {
	Root   string // the worktree
	Gitdir string // the linked worktree's own git directory; "" in a main checkout
	Common string // the shared one, in a repository the stand-in is for
	// Refs are the refs as they last were on both sides.
	Refs  map[string]string
	Packs []string // packs already brought back
	Marks [2]string
	// Runs are the settings of the repository's own config that name a program, as they were before
	// anything ran in the sandbox.
	Runs []string
	User [2]string
}

func gitDirOf(key string) string   { return filepath.Join(stateRoot(), "git", key) }
func (e *Env) gitDir() string      { return gitDirOf(e.worktreeKey()) }
func standIn(dir string) string    { return filepath.Join(dir, "common") }
func recordPath(dir string) string { return filepath.Join(dir, "record.json") }
func saveRecord(dir string, r gitRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeAtomic(recordPath(dir), b, 0o600)
}

func readRecord(dir string) (r gitRecord, ok bool) {
	b, err := os.ReadFile(recordPath(dir))
	return r, err == nil && json.Unmarshal(b, &r) == nil
}

// linkedGit returns the git directory of the linked worktree at root and the shared one it belongs
// to, spelled as the worktree's .git file spells them, which is where git in the guest looks.
func linkedGit(root string) (gitdir, common string, ok bool) {
	dotGit := filepath.Join(root, ".git")
	b, err := config.ReadGuestFile(dotGit, root, 4096)
	dir, isPointer := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if err != nil || !isPointer {
		return "", "", false
	}
	if dir = strings.TrimSpace(dir); !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	if !linkedGitDir(dir, dotGit) {
		return "", "", false
	}
	return filepath.Clean(dir), filepath.Dir(filepath.Dir(filepath.Clean(dir))), true
}

// gitMounts prepares git for the sandbox about to be created and returns what to mount for it.
func (e *Env) gitMounts() ([]string, error) {
	if !e.Cfg.SandboxGit {
		return nil, nil
	}
	dir := e.gitDir()
	e.gitSync(true) // what the last sandbox left there
	old, _ := readRecord(dir)
	rec := gitRecord{Root: e.Scope.Root, Packs: old.Packs}
	for i, k := range []string{"user.name", "user.email"} {
		out, _ := scope.GitCommand(e.Scope.Root, "config", "--get", k).Output()
		rec.User[i] = strings.TrimSpace(string(out))
	}
	if !e.Git.Linked {
		rec.Runs = rec.programs()
		return nil, saveRecord(dir, rec)
	}
	gitdir, common, ok := linkedGit(e.Scope.Root)
	why := ""
	switch {
	case !ok:
		why = "its .git does not name a linked worktree of a repository"
	case exists(filepath.Join(common, "reftable")):
		why = "the repository keeps its refs in a reftable" // shortcut: read files only; the format has no plain-file form
	case strings.Contains(gitdir, ":") || strings.Contains(dir, ":"):
		why = "a path with a colon in it cannot be mounted"
	}
	if why != "" {
		e.Warnings = append(e.Warnings, "sandbox_git has no effect here: "+why)
		return nil, saveRecord(dir, rec)
	}
	rec.Gitdir, rec.Common = gitdir, common
	rec.Runs = rec.programs()
	stand := standIn(dir)
	for _, d := range []string{"objects/info", "objects/pack", "refs/heads", "refs/tags", "info", "hooks", "worktrees/" + filepath.Base(gitdir)} {
		if err := os.MkdirAll(filepath.Join(stand, d), 0o755); err != nil {
			return nil, err
		}
	}
	r, err := os.OpenRoot(stand)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	husky, _ := r.ReadFile("config")
	mounts := []string{stand + ":" + common, gitdir + ":" + gitdir, filepath.Join(common, "objects") + ":" + guestObjects + ":ro"}
	alternates := guestObjects + "\n"
	// A repository cloned with --reference or --shared keeps part of its objects in another one.
	if b, err := os.ReadFile(filepath.Join(common, "objects", "info", "alternates")); err == nil {
		for i, a := range strings.Fields(string(b)) {
			if !filepath.IsAbs(a) {
				a = filepath.Join(common, "objects", a)
			}
			at := fmt.Sprintf("%s-%d", guestObjects, i+1)
			mounts, alternates = append(mounts, a+":"+at+":ro"), alternates+at+"\n"
		}
	}
	files := map[string][]byte{"config": e.guestGitConfig(husky), "objects/info/alternates": []byte(alternates)}
	for _, f := range []string{"HEAD", "info/exclude", "info/attributes"} {
		if b, err := os.ReadFile(filepath.Join(common, f)); err == nil {
			files[f] = b
		}
	}
	hooks, _ := os.ReadDir(filepath.Join(common, "hooks"))
	for _, h := range hooks {
		if b, err := os.ReadFile(filepath.Join(common, "hooks", h.Name())); err == nil && !strings.HasSuffix(h.Name(), ".sample") {
			files["hooks/"+h.Name()] = b
		}
	}
	for name, b := range files {
		_ = r.Remove(name)
		if err := r.WriteFile(name, b, 0o755); err != nil {
			return nil, err
		}
	}
	rec.Refs = map[string]string{}
	if err := saveRecord(dir, rec); err != nil {
		return nil, err
	}
	e.gitSync(true)
	return mounts, nil
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// guestSections are the parts of git's configuration a guest's git needs: who commits, where the
// remotes are, and how this repository stores and merges files. Credentials, signing and the programs
// a person's git starts stay on the host.
var guestSections = regexp.MustCompile(`^(user\.(name|email)|extensions\..*|core\.(repositoryformatversion|autocrlf|eol|safecrlf|filemode|ignorecase|precomposeunicode|symlinks|whitespace|abbrev|longpaths|hookspath)|remote\..*\.(url|fetch)|branch\..*\.(remote|merge|rebase)|init\.defaultbranch|pull\.(rebase|ff)|merge\.(conflictstyle|ff)|rebase\.(autosquash|autostash|updaterefs))$`)

var urlLogin = regexp.MustCompile(`^([a-z+]+://)[^/@]*@`)

// guestGitConfig renders the stand-in's config from the host's, keeping a hooks path that a tool in
// the sandbox set in the one before (husky does, on install).
func (e *Env) guestGitConfig(before []byte) []byte {
	var b strings.Builder
	b.WriteString("[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	write := func(key, val string) {
		section, name := key[:strings.IndexByte(key, '.')], key[strings.LastIndexByte(key, '.')+1:]
		if sub := strings.TrimSuffix(strings.TrimPrefix(key, section+"."), name); sub != "" {
			section += ` "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(strings.TrimSuffix(sub, ".")) + `"`
		}
		fmt.Fprintf(&b, "[%s]\n\t%s = \"%s\"\n", section, name, strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(val))
	}
	out, _ := scope.GitCommand(e.Scope.Root, "config", "--list", "--show-scope", "-z").Output()
	f := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(f); i += 2 {
		key, val, _ := strings.Cut(f[i+1], "\n")
		if f[i] != "command" && guestSections.MatchString(key) {
			write(key, urlLogin.ReplaceAllString(val, "$1"))
		}
	}
	if dir := hooksPathIn(before); dir != "" {
		write("core.hookspath", dir)
	}
	// Repacking in the sandbox would copy the whole history into the stand-in.
	b.WriteString("[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n")
	return []byte(b.String())
}

// gitEnv is what git in the guest needs to be told besides: that a worktree owned by another uid is
// its own, and who is committing where no config in the mount says so.
func (e *Env) gitEnv() []string {
	if !e.Cfg.SandboxGit {
		return nil
	}
	kv := [][2]string{{"safe.directory", "*"}}
	rec, _ := readRecord(e.gitDir())
	for i, k := range []string{"user.name", "user.email"} {
		if rec.User[i] != "" {
			kv = append(kv, [2]string{k, rec.User[i]})
		}
	}
	out := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(kv))}
	for i, p := range kv {
		out = append(out, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, p[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, p[1]))
	}
	return out
}

// ShareGit keeps the two sides together while a command runs: the guest starts with the refs as they
// are, and what it commits is brought back every few seconds and when it ends.
func (e *Env) ShareGit() (stop func()) {
	if !e.Cfg.SandboxGit || !e.Git.Linked {
		return func() {}
	}
	e.gitSync(true)
	done, gone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				e.gitSync(false)
			}
		}
	}()
	return func() { close(done); <-gone; e.gitSync(true) }
}

// gitSync brings back what the sandbox's git wrote and hands it the host's refs. A failure is a
// warning: the work is still in the stand-in, and the next call tries again. settled is false while a
// command runs, when a stash may be one a tool is about to drop.
func (e *Env) gitSync(settled bool) {
	dir := e.gitDir()
	if !exists(standIn(dir)) {
		return
	}
	warned, err := syncGit(dir, settled)
	for _, w := range warned {
		fmt.Fprintf(e.Stderr, "boxer: warning: %s\n", w)
	}
	if err != nil {
		fmt.Fprintf(e.Stderr, "boxer: warning: could not bring back what git did in the sandbox: %v\nboxer: fix: it is kept in %s; the next command tries again\n", err, standIn(dir))
	}
}

func syncGit(dir string, settled bool) (warned []string, err error) {
	unlock, err := lockFile(filepath.Join(dir, "lock"))
	if err != nil {
		return nil, err
	}
	defer unlock()
	rec, ok := readRecord(dir)
	if !ok || rec.Common == "" || !exists(rec.Common) {
		return nil, nil
	}
	stand, err := os.OpenRoot(standIn(dir))
	if err != nil {
		return nil, err
	}
	defer func() { _ = stand.Close() }()
	marks := [2]string{gitMark(os.DirFS(rec.Common), false), gitMark(stand.FS(), true)}
	if marks == rec.Marks {
		return nil, nil
	}
	if err := bringObjects(stand, filepath.Join(rec.Common, "objects"), &rec); err != nil {
		return nil, err
	}
	real, err := readRefs(os.DirFS(rec.Common))
	if err != nil {
		return nil, err
	}
	guest, err := readRefs(stand.FS())
	if err != nil {
		return nil, err
	}
	git := func(args ...string) error {
		if out, err := scope.GitCommand(rec.Common, args...).CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %s", strings.Join(args, " "), firstNonEmpty(strings.TrimSpace(string(out)), err.Error()))
		}
		return nil
	}
	busy := checkedOut(rec)
	var failed error // one ref that cannot be brought back does not hold up the rest
	for _, ref := range slices.Sorted(maps.Keys(guest)) {
		val, last := guest[ref], rec.Refs[ref]
		if val == last || val == real[ref] || strings.HasPrefix(val, "ref:") {
			continue
		}
		if git("cat-file", "-e", val) != nil {
			if ref == "refs/stash" {
				_ = stand.Remove("logs/refs/stash")
			}
			warned = append(warned, fmt.Sprintf("the sandbox deleted the commit it had put on %s, %s; the repository's own is unchanged", ref, val))
			continue
		}
		switch {
		case ref == "refs/stash":
			if !settled {
				continue
			}
			log, _ := guestFile(stand.FS(), "logs/refs/stash", 1<<20)
			for _, id := range stashes(log, val) {
				if git("cat-file", "-e", id) != nil {
					continue // stashed and dropped, its objects gone
				}
				err := git("--git-dir="+rec.Gitdir, "--work-tree="+rec.Root, "stash", "store", "-m", "stashed in the sandbox", id)
				failed = errors.Join(failed, err)
			}
			if failed == nil {
				_ = stand.Remove("logs/refs/stash")
				real[ref] = val
			}
		case real[ref] == last && !busy[ref] && (last != "" || keepable(ref)):
			old := last
			if old == "" {
				old = strings.Repeat("0", len(val))
			}
			if err := git("update-ref", "-m", "boxer: made in the sandbox", ref, val, old); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			real[ref] = val
		default:
			kept := "refs/boxer/" + filepath.Base(dir) + "/" + strings.TrimPrefix(ref, "refs/")
			if err := git("update-ref", kept, val); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			warned = append(warned, fmt.Sprintf("the sandbox moved %s, which is also checked out or changed on this machine; its commit is kept as %s", ref, kept))
		}
	}
	if failed != nil || !settled && guest["refs/stash"] != real["refs/stash"] {
		// The stand-in keeps what it holds: what could not be brought back is tried again, and a stash
		// belongs to the command that is using it.
		return warned, errors.Join(failed, saveRecord(dir, rec))
	}
	for r := range real { // boxer's own copies are not the sandbox's business
		if strings.HasPrefix(r, "refs/boxer/") {
			delete(real, r)
		}
	}
	if !maps.Equal(real, guest) {
		if err := writeRefs(stand, real, guest); err != nil {
			return warned, err
		}
	}
	rec.Refs = real
	rec.Marks = [2]string{gitMark(os.DirFS(rec.Common), false), gitMark(stand.FS(), true)}
	return warned, saveRecord(dir, rec)
}

// stashes lists what the sandbox stashed, oldest first: git keeps all but the last in its reflog.
func stashes(log []byte, last string) (ids []string) {
	for _, line := range strings.Split(string(log), "\n") {
		if f := strings.Fields(line); len(f) > 1 && objectID.MatchString(f[1]) {
			ids = append(ids, f[1])
		}
	}
	if !slices.Contains(ids, last) {
		return []string{last}
	}
	return ids
}

// keepable is a ref a sandbox may add to the repository.
func keepable(ref string) bool {
	return strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/") || strings.HasPrefix(ref, "refs/notes/")
}

// checkedOut are the branches other worktrees are on: moving one from here would leave its files
// looking changed there.
func checkedOut(rec gitRecord) map[string]bool {
	out := map[string]bool{}
	heads, _ := filepath.Glob(filepath.Join(rec.Common, "worktrees", "*", "HEAD"))
	for _, h := range append(heads, filepath.Join(rec.Common, "HEAD")) {
		if b, err := config.ReadGuestFile(h, "", 4096); err == nil && filepath.Dir(h) != rec.Gitdir {
			if ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: "); ok {
				out[ref] = true
			}
		}
	}
	return out
}

var (
	objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	refValue = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64}|ref: refs/[^\s~^:?*\[\\]+)$`)
	refName  = regexp.MustCompile(`^refs(/[^\s~^:?*\[\\/.-][^\s~^:?*\[\\/]*)+$`)
)

// guestFile reads a small regular file of a git directory without blocking on anything else.
func guestFile(f fs.FS, name string, max int64) ([]byte, error) {
	st, err := fs.Lstat(f, name)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.Join(err, config.ErrNotRegular)
	}
	h, err := f.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = h.Close() }()
	return io.ReadAll(io.LimitReader(h, max))
}

// looseRefs calls do for every file under refs/ but the per-worktree ones.
func looseRefs(f fs.FS, do func(name string, d fs.DirEntry)) {
	_ = fs.WalkDir(f, "refs", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case d.IsDir() && (p == "refs/bisect" || p == "refs/worktree" || p == "refs/rewritten"):
			return fs.SkipDir
		case d.Type().IsRegular() && !strings.HasSuffix(p, ".lock"):
			do(p, d)
		}
		return nil
	})
}

// readRefs reads a git directory's refs, loose ones over packed ones.
func readRefs(f fs.FS) (map[string]string, error) {
	refs := map[string]string{}
	b, err := guestFile(f, "packed-refs", 64<<20)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("packed-refs: %w", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if id, ref, ok := strings.Cut(line, " "); ok && objectID.MatchString(id) && refName.MatchString(ref) {
			refs[ref] = id
		}
	}
	looseRefs(f, func(p string, _ fs.DirEntry) {
		if b, err := guestFile(f, p, 4096); err == nil {
			if v := strings.TrimSpace(string(b)); refValue.MatchString(v) && refName.MatchString(p) {
				refs[p] = v
			}
		}
	})
	return refs, nil
}

// writeRefs makes the stand-in's refs the host's: one packed file, and no loose ref but the symbolic
// ones, which cannot be packed. was is what the stand-in held: a loose ref that says anything else by
// now was written meanwhile and stays.
func writeRefs(stand *os.Root, refs, was map[string]string) error {
	var b bytes.Buffer
	b.WriteString("# pack-refs with: sorted \n")
	for _, r := range slices.Sorted(maps.Keys(refs)) {
		if objectID.MatchString(refs[r]) {
			fmt.Fprintf(&b, "%s %s\n", refs[r], r)
		}
	}
	// git takes this name before it rewrites the file, so neither side undoes the other's.
	f, err := stand.OpenFile("packed-refs.lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b.Bytes())
	if err = errors.Join(err, f.Close()); err == nil {
		err = stand.Rename("packed-refs.lock", "packed-refs")
	}
	if err != nil {
		_ = stand.Remove("packed-refs.lock")
		return err
	}
	looseRefs(stand.FS(), func(p string, _ fs.DirEntry) {
		if b, err := guestFile(stand.FS(), p, 4096); err == nil && strings.TrimSpace(string(b)) == was[p] {
			_ = stand.Remove(p)
		}
	})
	for r, v := range refs {
		if strings.HasPrefix(v, "ref:") {
			_ = stand.MkdirAll(filepath.Dir(r), 0o755)
			_ = stand.WriteFile(r, []byte(v+"\n"), 0o644)
		}
	}
	return nil
}

// gitMark changes when a git directory's refs do, and with objects its object store: names, sizes
// and times, which is what git itself goes by.
func gitMark(f fs.FS, objects bool) string {
	h := sha256.New()
	note := func(name string, st fs.FileInfo, err error) {
		if err == nil {
			fmt.Fprintf(h, "%s %d %d\n", name, st.Size(), st.ModTime().UnixNano())
		}
	}
	st, err := fs.Stat(f, "packed-refs")
	note("packed-refs", st, err)
	looseRefs(f, func(p string, d fs.DirEntry) { st, err := d.Info(); note(p, st, err) })
	if objects {
		dirs, _ := fs.ReadDir(f, "objects")
		for _, d := range dirs {
			st, err := d.Info()
			note(d.Name(), st, err)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// bringObjects copies the objects the sandbox's git wrote into the real store, each only once its
// content is what its name says.
func bringObjects(stand *os.Root, to string, rec *gitRecord) error {
	dirs, err := fs.ReadDir(stand.FS(), "objects")
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if len(d.Name()) != 2 || !d.IsDir() {
			continue
		}
		files, _ := fs.ReadDir(stand.FS(), "objects/"+d.Name())
		for _, f := range files {
			id, dst := d.Name()+f.Name(), filepath.Join(to, d.Name(), f.Name())
			if !objectID.MatchString(id) || !f.Type().IsRegular() {
				continue
			}
			if !exists(dst) {
				if err := bringObject(stand, "objects/"+d.Name()+"/"+f.Name(), id, dst); err != nil {
					return fmt.Errorf("object %s: %w", id, err)
				}
			}
			_ = stand.Remove("objects/" + d.Name() + "/" + f.Name()) // the read-only store has it now
		}
	}
	packs, _ := fs.ReadDir(stand.FS(), "objects/pack")
	for _, p := range packs {
		if !strings.HasSuffix(p.Name(), ".pack") || !p.Type().IsRegular() || slices.Contains(rec.Packs, p.Name()) {
			continue
		}
		f, err := openGuest(stand, "objects/pack/"+p.Name())
		if err != nil {
			return err
		}
		cmd := scope.GitCommand(rec.Common, "index-pack", "--stdin", "--strict", "--fix-thin")
		cmd.Stdin = f
		out, err := cmd.CombinedOutput()
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("pack %s: %s", p.Name(), strings.TrimSpace(string(out)))
		}
		rec.Packs = append(rec.Packs, p.Name())
	}
	return nil
}

func openGuest(stand *os.Root, name string) (*os.File, error) {
	f, err := stand.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.Join(err, config.ErrNotRegular)
	}
	return f, nil
}

func bringObject(stand *os.Root, name, id, dst string) error {
	src, err := openGuest(stand, name)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "tmp_obj_boxer")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone already once renamed
	copied := io.TeeReader(src, tmp)
	sum := sha1.New()
	if len(id) == 64 {
		sum = sha256.New()
	}
	z, err := zlib.NewReader(copied)
	if err == nil {
		_, err = io.Copy(sum, z)
	}
	if err == nil {
		_, err = io.Copy(io.Discard, copied)
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != id {
		return errors.New("its content is not what its name says; it was not copied")
	}
	if err := os.Chmod(tmp.Name(), 0o444); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// programs lists the settings that name something git would run, in the config files of the repository
// that the sandbox can write: a main checkout's own, and what extensions.worktreeConfig adds to it for
// one worktree. The hooks path is left out: with sandbox_git the hooks run in the sandbox.
func (rec gitRecord) programs() (out []string) {
	files := []string{filepath.Join(rec.Gitdir, "config.worktree")}
	if rec.Gitdir == "" {
		dir := filepath.Join(rec.Root, ".git")
		files = []string{filepath.Join(dir, "config"), filepath.Join(dir, "config.worktree")}
	}
	for _, path := range files {
		b, err := config.ReadGuestFile(path, "", 4<<20)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			out = append(out, path+": "+err.Error())
			continue
		}
		cmd := exec.Command("git", "config", "--file", "-", "--no-includes", "--list", "-z")
		cmd.Stdin, cmd.Dir = bytes.NewReader(b), rec.Root
		list, err := cmd.Output()
		if err != nil {
			out = append(out, path+": git cannot read it")
		}
		for _, kv := range strings.Split(string(list), "\x00") {
			key, val, _ := strings.Cut(kv, "\n")
			if key != "" && key != "core.hookspath" && decide.GitRuns(key, val) {
				out = append(out, path+": "+key+"="+val)
			}
		}
	}
	return out
}

// GitChanged says how the sandbox changed what git on this machine would run here, or "". The worktree
// is the sandbox's to write, its .git included: a planted core.sshCommand, or a .git file aimed at a
// directory with one, ran on the host with the agent's next `git push`. undo is the command that takes the
// setting out again: an agent that set core.editor itself was left without git.
func (e *Env) GitChanged() (what, undo string) {
	if !e.Cfg.SandboxGit {
		return "", ""
	}
	rec, ok := readRecord(e.gitDir())
	if !ok || rec.Root != e.Scope.Root {
		return "", ""
	}
	if rec.Gitdir != "" {
		gitdir, common, ok := linkedGit(e.Scope.Root)
		back, err := config.ReadGuestFile(filepath.Join(rec.Gitdir, "commondir"), "", 4096)
		at := strings.TrimSpace(string(back))
		if !filepath.IsAbs(at) {
			at = filepath.Join(rec.Gitdir, at)
		}
		if !ok || gitdir != rec.Gitdir || common != rec.Common || err != nil || filepath.Clean(at) != rec.Common {
			return "this worktree's .git no longer points at its repository, " + rec.Common, ""
		}
	}
	for _, p := range rec.programs() {
		if !slices.Contains(rec.Runs, p) {
			return "since the sandbox was made, git's configuration here names a program that git on this machine would run: " + p, undoGit(p)
		}
	}
	return "", ""
}

// undoGit is the command that removes a setting programs named, "" for a file git cannot read. Unsetting one
// runs nothing.
func undoGit(p string) string {
	path, setting, _ := strings.Cut(p, ": ")
	key, _, ok := strings.Cut(setting, "=")
	if !ok {
		return ""
	}
	return "git config --file " + sh.Quote(path) + " --unset-all " + sh.Quote(key)
}

// AcceptGit takes the repository's git configuration as it is now: `boxer trust` calls it.
func AcceptGit(root string) {
	recs, _ := filepath.Glob(filepath.Join(stateRoot(), "git", "*", "record.json"))
	for _, p := range recs {
		if rec, ok := readRecord(filepath.Dir(p)); ok && rec.Root == root {
			rec.Runs = rec.programs()
			_ = saveRecord(filepath.Dir(p), rec)
		}
	}
}

// RemoveGit deletes a scope's stand-in once what it holds has been brought back.
func RemoveGit(key string) {
	if key == "" || strings.ContainsAny(key, `/\`) {
		return
	}
	dir := gitDirOf(key)
	if exists(standIn(dir)) {
		if _, err := syncGit(dir, true); err != nil {
			return
		}
	}
	_ = os.RemoveAll(dir)
}
