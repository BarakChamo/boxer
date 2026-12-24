package box

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func put(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// reuseRepo is a repository whose setup counts its runs, and a function that adds a worktree to it, lets
// prepare change that, brings its sandbox up, and says how often setup has run and what boxer printed.
func reuseRepo(t *testing.T, config string) (main string, up func(name string, prepare func(wt string)) (runs int, said string)) {
	t.Helper()
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	main = vmtest.Repo(t, config)
	put(t, filepath.Join(main, "package.json"), "{}")
	put(t, filepath.Join(main, "src/a.js"), "1")
	put(t, filepath.Join(main, ".gitignore"), "node_modules\n.env\n")
	git := func(args ...string) {
		t.Helper()
		if out, err := scope.GitCommand(main, append([]string{"-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	git("branch", "-M", "main")
	git("add", ".")
	git("commit", "-qm", "one")
	count := filepath.Join(t.TempDir(), "count")
	t.Setenv("COUNT", count)
	probe := t.TempDir()
	put(t, filepath.Join(probe, "a/x"), "x")
	a, _ := os.OpenRoot(filepath.Join(probe, "a"))
	b, _ := os.OpenRoot(probe)
	if err := cloneInto(a, b, "x"); err != nil {
		t.Skip("this filesystem cannot clone: ", err)
	}
	trees := t.TempDir()
	return main, func(name string, prepare func(string)) (int, string) {
		t.Helper()
		wt := filepath.Join(trees, name)
		if _, err := os.Stat(wt); err != nil {
			git("worktree", "add", "-q", wt, "-b", name)
		}
		if prepare != nil {
			prepare(wt)
		}
		e, err := Resolve(wt, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("WT", e.Scope.Root) // the fake ignores the directory a command is to run in
		var said bytes.Buffer
		e.Stderr = &said
		if _, err := e.Ensure(true, false); err != nil {
			t.Fatal(err, said.String())
		}
		ran, _ := os.ReadFile(count)
		return len(ran), said.String()
	}
}

const countingSetup = "mount_at = \"host\"\nsetup = [\"cd $WT && printf x >> $COUNT && mkdir -p node_modules/.bin packages/a/node_modules && echo dep > node_modules/dep.js && echo a > packages/a/node_modules/a.js\"]\n"

func TestTheNextWorktreeGetsWhatSetupMadeInTheFirst(t *testing.T) {
	main, up := reuseRepo(t, countingSetup+"setup_inputs = [\"**/package.json\"]\n")
	if n, said := up("one", nil); n != 1 || strings.Contains(said, "runs setup again") {
		t.Fatal(n, said)
	}
	n, said := up("two", func(wt string) { put(t, filepath.Join(wt, ".env"), "A=1") })
	if n != 1 || !strings.Contains(said, "cloned node_modules, packages") {
		t.Fatal(n, said)
	}
	two := wtOf(t, main, "two")
	for _, f := range []string{"node_modules/dep.js", "packages/a/node_modules/a.js"} {
		if !exists(filepath.Join(two, f)) {
			t.Error(f, "is missing")
		}
	}
	// What one worktree does to its copy is its own.
	put(t, filepath.Join(two, "node_modules/dep.js"), "changed")
	if n, _ := up("three", nil); n != 1 {
		t.Fatal("setup ran again")
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(two), "three/node_modules/dep.js")); string(b) != "dep\n" {
		t.Errorf("three got %q", b)
	}
	// Other inputs, another result; and the first one is not disturbed.
	if n, _ := up("four", func(wt string) { put(t, filepath.Join(wt, "package.json"), `{"a":1}`) }); n != 2 {
		t.Error("a changed package.json got the old dependencies")
	}
	if n, _ := up("five", func(wt string) { put(t, filepath.Join(wt, "src/a.js"), "2") }); n != 2 {
		t.Error("a file setup does not depend on made it run again")
	}
	if SweepSetups(true, true) != 1 || SweepSetups(false, false) != 0 || SweepSetups(true, false) != 1 {
		t.Error("gc kept or dropped the wrong ones")
	}
	if n, _ := up("six", nil); n != 3 {
		t.Error("a result that was dropped was used")
	}
}

func wtOf(t *testing.T, main, branch string) string {
	t.Helper()
	out, err := scope.GitCommand(main, "worktree", "list", "--porcelain").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split(string(out), "\n\n") {
		if strings.HasSuffix(part, "refs/heads/"+branch) {
			p, _, _ := strings.Cut(strings.TrimPrefix(part, "worktree "), "\n")
			return p
		}
	}
	t.Fatal("no worktree on", branch)
	return ""
}

// What is kept reaches other worktrees' sandboxes, so nothing an agent could have written may be in it.
func TestOnlyAnUntouchedMergedWorktreesSetupIsKept(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, wt string)
		why     string
	}{
		"a changed file":  {func(t *testing.T, wt string) { put(t, filepath.Join(wt, "src/a.js"), "2") }, "not in the commit"},
		"a stray file":    {func(t *testing.T, wt string) { put(t, filepath.Join(wt, ".npmrc"), "script-shell=./x") }, "not in the commit"},
		"dependencies":    {func(t *testing.T, wt string) { fill(t, filepath.Join(wt, "node_modules/d"), 2100) }, "already held"},
		"an agent's work": {func(t *testing.T, wt string) { commitWork(t, wt) }, "not in the default branch"},
	} {
		t.Run(name, func(t *testing.T) {
			_, up := reuseRepo(t, countingSetup+"setup_inputs = [\"package.json\"]\n")
			if _, said := up("one", func(wt string) { tc.prepare(t, wt) }); !strings.Contains(said, tc.why) {
				t.Errorf("did not say why: %s", said)
			}
			if n, _ := up("two", nil); n != 2 {
				t.Error("its setup was reused")
			}
		})
	}
}

func fill(t *testing.T, dir string, n int) {
	for i := range n {
		put(t, filepath.Join(dir, strings.Repeat("a", i%200+1)+time.Duration(i).String()), "")
	}
}

func commitWork(t *testing.T, wt string) {
	put(t, filepath.Join(wt, "src/a.js"), "mine")
	if out, err := scope.GitCommand(wt, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-qam", "mine").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
}

// The sandbox can delete the marker that says setup ran, clean up after itself, and leave a file that git
// ignores for the next setup to read. That setup's result stays where it is.
func TestASecondSetupOfAWorktreeIsNotKept(t *testing.T) {
	main, up := reuseRepo(t, countingSetup+"setup_inputs = [\"package.json\"]\n")
	up("one", nil)
	SweepSetups(true, false)
	one := wtOf(t, main, "one")
	e, _ := Resolve(one, "", scope.Identity{})
	if err := os.Remove(setupMarkerPath(one, e.worktreeKey(), e.Cfg)); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"node_modules", "packages"} {
		_ = os.RemoveAll(filepath.Join(one, d))
	}
	setProvisioned(e.Scope.Key, "")
	if n, _ := up("one", nil); n != 2 {
		t.Fatal("setup did not run again")
	}
	if n, _ := up("two", nil); n != 3 {
		t.Error("what it made then was reused")
	}
}

func TestAResultThatNamesItsWorktreeIsNotKept(t *testing.T) {
	setup := "mount_at = \"host\"\nsetup_inputs = [\"*\"]\nsetup = [\"cd $WT && printf x >> $COUNT && mkdir -p node_modules && printf '#!%s/node_modules/py\\\\n' $PWD > node_modules/tool && chmod +x node_modules/tool\"]\n"
	_, up := reuseRepo(t, setup)
	if _, said := up("one", nil); !strings.Contains(said, "node_modules/tool holds this worktree's path") {
		t.Error(said)
	}
	if n, _ := up("two", nil); n != 2 {
		t.Error("a script that runs the first worktree's interpreter was given to the second")
	}
}

func TestVolumesSetupFilledAreCloned(t *testing.T) {
	_, up := reuseRepo(t, "mount_at = \"host\"\nvolumes = [\"db:/var/lib/db\"]\nsetup_inputs = [\"*\"]\n"+
		"setup = [\"printf x >> $COUNT; for d in $VOLUMES/*/db; do echo seeded > $d/rows; done\"]\n")
	t.Setenv("VOLUMES", VolumeDir()) // the fake runs setup on this machine, where nothing is mounted
	if _, said := up("one", nil); strings.Contains(said, "again") {
		t.Fatal(said)
	}
	n, said := up("two", nil)
	rows, _ := filepath.Glob(filepath.Join(VolumeDir(), "*/db/rows"))
	if n != 1 || len(rows) != 2 {
		t.Error(n, rows, said)
	}
}

// The worktree is the sandbox's to write, and a clone made through a link in it would have copied one of
// this machine's folders into another sandbox, or one sandbox's files onto this machine.
func TestACloneFollowsNoLink(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "home/.ssh/key"), "secret")
	for _, d := range []string{"wt", "store"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "home"), filepath.Join(dir, "wt/packages")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "home/.ssh"), filepath.Join(dir, "wt/node_modules")); err != nil {
		t.Fatal(err)
	}
	a, _ := os.OpenRoot(filepath.Join(dir, "wt"))
	b, _ := os.OpenRoot(filepath.Join(dir, "store"))
	if cloneInto(a, b, "packages/.ssh") == nil || cloneInto(a, b, "../home/.ssh") == nil {
		t.Error("cloned from outside the worktree")
	}
	_ = cloneInto(a, b, "node_modules")
	if st, err := os.Lstat(filepath.Join(dir, "store/node_modules")); err == nil && st.IsDir() {
		t.Error("the link was followed")
	}
}

// An image built from a Dockerfile is tagged for its worktree, and with that tag in the name no worktree
// found what another had kept.
func TestABuiltImageNamesTheSameSetupInEveryWorktree(t *testing.T) {
	main, _ := reuseRepo(t, "build = \"Dockerfile\"\nsetup = [\"true\"]\nsetup_inputs = [\"package.json\"]\n")
	put(t, filepath.Join(main, "Dockerfile"), "FROM alpine")
	key := func(built string) string {
		t.Helper()
		e, err := Resolve(main, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		e.built = built
		k, why := e.setupKey()
		if k == "" {
			t.Fatal(why)
		}
		return k
	}
	before := key("")
	if key("boxer-1-one") != before || key("boxer-1-two") != before {
		t.Error("the worktree's own tag is in the name")
	}
	put(t, filepath.Join(main, "Dockerfile"), "FROM alpine:3.20")
	if key("") == before {
		t.Error("another Dockerfile, and the same name")
	}
}
