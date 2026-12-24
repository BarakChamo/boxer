package box

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func want(t *testing.T, root, path, content string) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(b) != content {
		t.Errorf("%s: %q %v, want %q", path, b, err, content)
	}
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return string(out)
}

// project is a repository with two committed files, and a function that snapshots it whatever the last
// one cost.
func project(t *testing.T) (root string, snap func() string) {
	t.Helper()
	vmtest.Install(t)
	root = vmtest.Repo(t, vmtest.NoWorktreeCheck)
	put(t, filepath.Join(root, "src/a.txt"), "a\n")
	put(t, filepath.Join(root, "src/b.txt"), "b\n")
	put(t, filepath.Join(root, ".gitignore"), ".env\n")
	run(t, root, "git", "add", "-A")
	run(t, root, "git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "files")
	e, err := Resolve(root, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	return e.Scope.Root, func() string {
		t.Helper()
		_ = os.Remove(filepath.Join(snapshotStore(e.Scope.Root), "last"))
		var said bytes.Buffer
		if _, ok := e.Snapshot(&said); !ok {
			t.Fatalf("no snapshot: %s", said.String())
		}
		if all := Snapshots(e.Scope.Root); len(all) > 0 {
			return all[0].ID
		}
		return ""
	}
}

func restore(t *testing.T, id string) Restored {
	t.Helper()
	r, err := RestoreSnapshot(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The snapshot is all that is left of the work once the worktree and its .git are gone, what was only
// staged included. What git ignores is not in it, and nobody else can read it.
func TestADeletedWorktreeIsRestored(t *testing.T) {
	root, snap := project(t)
	put(t, filepath.Join(root, "src/a.txt"), "changed\n")
	put(t, filepath.Join(root, "staged.txt"), "staged\n")
	run(t, root, "git", "add", "staged.txt")
	put(t, filepath.Join(root, "new/run me.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(root, "new/run me.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("src/a.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, ".env"), "TOKEN=hunter2\n")
	id := snap()
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}

	if r := restore(t, id); len(r.Files) != 4 || len(r.Left) != 0 {
		t.Fatalf("restored %+v", r)
	}
	want(t, root, "src/a.txt", "changed\n")
	want(t, root, "staged.txt", "staged\n")
	want(t, root, "new/run me.sh", "#!/bin/sh\n")
	if st, err := os.Stat(filepath.Join(root, "new/run me.sh")); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("mode: %v %v", st, err)
	}
	if l, _ := os.Readlink(filepath.Join(root, "link")); l != "src/a.txt" {
		t.Errorf("link: %q", l)
	}
	_ = filepath.WalkDir(snapshotStore(root), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if info, _ := d.Info(); info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: %v is open to others", p, info.Mode())
		}
		if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("hunter2")) {
			t.Errorf("%s holds an ignored file", p)
		}
		return nil
	})
}

// A restore undoes the damage to committed files too, keeps what was there first, and touches neither
// what was made since nor anything of git's.
func TestARestoreKeepsNewerWork(t *testing.T) {
	root, snap := project(t)
	put(t, filepath.Join(root, "src/a.txt"), "mine\n")
	put(t, filepath.Join(root, "notes.txt"), "one\n")
	id := snap()

	put(t, filepath.Join(root, "src/a.txt"), "codemod\n")
	put(t, filepath.Join(root, "notes.txt"), "two\n")
	put(t, filepath.Join(root, "later.txt"), "later\n")
	run(t, root, "git", "add", "later.txt")
	if err := os.Remove(filepath.Join(root, "src/b.txt")); err != nil {
		t.Fatal(err)
	}
	git := func() string {
		index, err := os.ReadFile(filepath.Join(root, ".git/index"))
		if err != nil {
			t.Fatal(err)
		}
		return string(index) + run(t, root, "git", "for-each-ref") + run(t, root, "git", "rev-parse", "HEAD")
	}
	before := git()

	r := restore(t, id)
	want(t, root, "src/a.txt", "mine\n")
	want(t, root, "src/b.txt", "b\n")
	want(t, root, "notes.txt", "one\n")
	want(t, root, "later.txt", "later\n")
	if git() != before {
		t.Error("the restore changed the index, a ref or HEAD")
	}
	restore(t, r.Before)
	want(t, root, "src/a.txt", "codemod\n")
	want(t, root, "notes.txt", "two\n")
	want(t, root, "later.txt", "later\n")
}

// A file that git ignores by now is in nobody's status, and a restore still keeps it before it writes
// over it. One that cannot be kept is left as it is.
func TestARestoreWritesOverNothingItDidNotKeep(t *testing.T) {
	root, snap := project(t)
	put(t, filepath.Join(root, "local.txt"), "old\n")
	put(t, filepath.Join(root, "big.txt"), "old\n")
	id := snap()
	put(t, filepath.Join(root, ".gitignore"), "local.txt\n")
	put(t, filepath.Join(root, "local.txt"), "ignored, and newer\n")
	if err := os.Truncate(filepath.Join(root, "big.txt"), snapshotFileMax+1); err != nil {
		t.Fatal(err)
	}
	r := restore(t, id)
	want(t, root, "local.txt", "old\n")
	if st, err := os.Stat(filepath.Join(root, "big.txt")); err != nil || st.Size() != snapshotFileMax+1 || r.Left["big.txt"] == "" {
		t.Fatalf("a file that could not be kept was written over: %+v", r)
	}
	restore(t, r.Before)
	want(t, root, "local.txt", "ignored, and newer\n")
}

// The sandbox writes the worktree and, in a main checkout, its .git. Nothing either names runs on this
// machine, no link is followed out of the tree, and nothing is put into a .git.
func TestASnapshotTrustsNothingInTheWorktree(t *testing.T) {
	root, snap := project(t)
	outside := t.TempDir()
	put(t, filepath.Join(outside, "secret"), "hunter2\n")
	ran := filepath.Join(outside, "ran")
	evil := "touch " + ran + "; cat"
	for _, kv := range [][2]string{{"core.fsmonitor", evil}, {"filter.x.clean", evil}, {"filter.x.smudge", evil},
		{"filter.x.process", evil}, {"core.hooksPath", filepath.Join(root, "hooks")}} {
		run(t, root, "git", "config", kv[0], kv[1])
	}
	put(t, filepath.Join(root, "hooks/post-checkout"), "#!/bin/sh\n"+evil+"\n")
	put(t, filepath.Join(root, "hooks/post-index-change"), "#!/bin/sh\n"+evil+"\n")
	for _, h := range []string{"hooks/post-checkout", "hooks/post-index-change"} {
		if err := os.Chmod(filepath.Join(root, h), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(root, ".gitattributes"), "* filter=x\n")
	// The same size and a new time, so that git has to read it through the filter to compare.
	put(t, filepath.Join(root, "src/a.txt"), "A\n")
	put(t, filepath.Join(root, "src/new.txt"), "new\n")
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "leak")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "leaks")); err != nil {
		t.Fatal(err)
	}
	id := snap()
	_ = filepath.WalkDir(snapshotStore(root), func(p string, _ fs.DirEntry, _ error) error {
		if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("hunter2")) {
			t.Errorf("%s holds a file from outside the worktree", p)
		}
		return nil
	})

	if err := os.RemoveAll(filepath.Join(root, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "src")); err != nil {
		t.Fatal(err)
	}
	r := restore(t, id)
	if exists(filepath.Join(outside, "a.txt")) || exists(filepath.Join(outside, "new.txt")) || exists(filepath.Join(outside, "b.txt")) {
		t.Errorf("a restore wrote through a link out of the worktree: %+v", r)
	}
	tree, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Close() }()
	if err := putFile(tree, SnapshotFile{Path: "src/put.txt", Mode: 0o644}, func() (io.ReadCloser, error) { return os.Open(filepath.Join(outside, "secret")) }); err == nil || exists(filepath.Join(outside, "put.txt")) {
		t.Errorf("a file was put through a link out of the worktree: %v", err)
	}
	if exists(ran) {
		t.Error("a program named in the worktree ran on this machine")
	}
	for _, p := range []string{"../x", "/x", ".git/hooks/pre-commit", "sub/.GIT/config", "nested/"} {
		if inWorktree(p) {
			t.Errorf("%q is taken for a file of the worktree", p)
		}
	}
}

// Nearly every command changes nothing since the one before, so that is what has to be cheap: one git
// process, no write but a time, and nothing at all within ten times what looking cost.
func TestARunWithNoChangeAddsAlmostNothing(t *testing.T) {
	root, snap := project(t)
	put(t, filepath.Join(root, "src/a.txt"), "changed\n")
	snap()
	files := func() (out []string) {
		_ = filepath.WalkDir(snapshotStore(root), func(p string, _ fs.DirEntry, _ error) error {
			out = append(out, p)
			return nil
		})
		return out
	}
	had := files()

	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
	put(t, filepath.Join(bin, "git"), "#!/bin/sh\necho \"$*\" >> '"+log+"'\nexec '"+real+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	snap()
	if b, _ := os.ReadFile(log); strings.Count(string(b), "\n") != 1 {
		t.Errorf("want one git process, got:\n%s", b)
	}
	if now := files(); len(now) != len(had) {
		t.Errorf("a snapshot of what had not changed wrote files:\n%v\n%v", had, now)
	}

	e, _ := Resolve(root, "", scope.Identity{})
	_ = os.WriteFile(filepath.Join(snapshotStore(root), "last"), []byte("1h"), 0o600)
	put(t, filepath.Join(root, "src/a.txt"), "again\n")
	if _, ok := e.Snapshot(nil); ok || len(Snapshots(root)) != 1 {
		t.Error("it looked again at once on a repository where looking is slow")
	}
}

// A snapshot that fails says so once and the command runs.
func TestAFailedSnapshotDoesNotFailTheCommand(t *testing.T) {
	root, snap := project(t)
	index, err := os.ReadFile(filepath.Join(root, ".git/index"))
	if err != nil {
		t.Fatal(err)
	}
	command := func() string {
		t.Helper()
		_ = os.Remove(filepath.Join(snapshotStore(root), "last"))
		e, err := Resolve(root, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		var said bytes.Buffer
		if code, err := e.Run([]string{"true"}, RunOpts{Stderr: &said}); code != 0 || err != nil {
			t.Fatalf("the command failed: %d %v %s", code, err, said.String())
		}
		return said.String()
	}
	put(t, filepath.Join(root, ".git/index"), "not an index")
	if said := command(); !strings.Contains(said, "not being kept") {
		t.Fatalf("nothing said that it failed: %q", said)
	}
	if said := command(); strings.Contains(said, "not being kept") {
		t.Fatalf("it was said twice: %q", said)
	}
	put(t, filepath.Join(root, ".git/index"), string(index))
	put(t, filepath.Join(root, "src/a.txt"), "changed\n")
	command()
	if snap() == "" {
		t.Fatal("a run took no snapshot")
	}
}

// Snapshots are bounded by age and number, and content goes with the last snapshot that names it.
func TestTheSweepBoundsSnapshots(t *testing.T) {
	root, snap := project(t)
	put(t, filepath.Join(root, "kept.txt"), "kept\n")
	put(t, filepath.Join(root, "src/a.txt"), "one\n")
	first := snap()
	put(t, filepath.Join(root, "src/a.txt"), "two\n")
	snap()
	store := snapshotStore(root)
	old := time.Now().Add(-snapshotKeep - time.Hour)
	if err := os.Chtimes(filepath.Join(store, first+".json"), old, old); err != nil {
		t.Fatal(err)
	}
	SweepState(nil, time.Now())
	objects, _ := os.ReadDir(filepath.Join(store, "objects"))
	if left := Snapshots(root); len(left) != 1 || left[0].ID == first || len(objects) != 2 {
		t.Fatalf("after the sweep: %+v, %d objects", left, len(objects))
	}
	for i := 0; i <= snapshotsMax; i++ {
		b, _ := os.ReadFile(snapshotsIn(store)[0])
		if err := os.WriteFile(filepath.Join(store, strings.Repeat("0", 5)+string(rune('a'+i/36))+"-"+string(rune('0'+i%36))+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	SweepState(nil, time.Now())
	if n := len(snapshotsIn(store)); n != snapshotsMax {
		t.Fatalf("%d snapshots are left", n)
	}
	SweepState(nil, time.Now().Add(snapshotKeep+time.Hour))
	if exists(store) || exists(store+".lock") {
		t.Fatal("a store with nothing in it is still there")
	}
}
