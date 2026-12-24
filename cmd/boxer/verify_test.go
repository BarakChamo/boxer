package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// verify answers for the commit, not for what lies around it, and leaves nothing behind.
func TestVerifyTestsTheCommitAlone(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	// The fake runs a task where boxer runs, so the task finds its worktree by the newest one of verify's.
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"[tasks]\ntest = \"cd $STATE/verify/*/ && grep -q ok a.txt && test -f b.txt\"\nother = \"false\"\n")
	t.Setenv("STATE", filepath.Join(os.Getenv("XDG_STATE_HOME"), "boxer"))
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("branch", "-M", "main")
	write("a.txt", "ok")
	git("add", ".")
	git("commit", "-qm", "one")
	write("b.txt", "forgotten") // there for the agent's own run, and not in the commit

	var r receipt
	if code, _ := call(t, &r, "verify", "--json"); code != 1 || r.Result != "fail" || len(r.Tasks) != 1 || r.Tasks[0].Exit == 0 {
		t.Errorf("%d %+v", code, r)
	}
	git("add", ".")
	git("commit", "-qm", "two")
	r = receipt{}
	if code, _ := call(t, &r, "verify", "--json"); code != 0 || r.Result != "pass" || len(r.Commit) != 40 {
		t.Errorf("%d %+v", code, r)
	}
	if code, out := call(t, nil, "verify", "--markdown", "--task", "test,other"); code != 1 || !strings.Contains(out, "| other | `false` | failed, exit 1 |") || !strings.Contains(out, "not signed") {
		t.Errorf("%d %s", code, out)
	}
	if code, out := call(t, nil, "verify", "HEAD~1"); code != 1 || !strings.Contains(out, "failed") {
		t.Errorf("an older commit: %d %s", code, out)
	}
	// What each branch passes alone can fail once merged.
	git("checkout", "-q", "-b", "drops", "HEAD~1")
	git("commit", "-q", "--allow-empty", "-m", "nothing")
	write("a.txt", "no")
	git("commit", "-qam", "breaks it")
	git("checkout", "-q", "main")
	if code, out := call(t, nil, "verify", "--with", "drops"); code != 1 || !strings.Contains(out, "merged with drops") || !strings.Contains(out, "failed") {
		t.Errorf("merged: %d %s", code, out)
	}
	write("a.txt", "ok, and more")
	git("commit", "-qam", "three")
	r = receipt{}
	if code, _ := call(t, &r, "verify", "--json", "--with", "drops"); code != 1 || r.Result != "conflict" || len(r.Conflict) != 1 || r.Conflict[0] != "a.txt" {
		t.Errorf("a conflict: %d %+v", code, r)
	}
	for _, args := range [][]string{{"verify", "nosuch"}, {"verify", "--with", "nosuch"}, {"verify", "--task", "nosuch"}} {
		if code, out := call(t, nil, args...); code != 1 || !strings.Contains(out, "nosuch") {
			t.Errorf("%q: %d %s", args, code, out)
		}
	}
	out, _ := exec.Command("git", "-C", dir, "worktree", "list").Output()
	left, _ := filepath.Glob(filepath.Join(os.Getenv("STATE"), "verify", "*"))
	if strings.Count(string(out), "\n") != 1 || len(left) > 0 {
		t.Errorf("left behind: %s %q", out, left)
	}
	var ls []machineJSON
	if call(t, &ls, "ls", "--json"); len(ls) > 0 {
		t.Errorf("sandboxes left behind: %+v", ls)
	}
	kept, _ := filepath.Glob(filepath.Join(os.Getenv("STATE"), "receipts", "*.json"))
	if len(kept) < 4 {
		t.Errorf("receipts: %q", kept)
	}
}

// A verify that was killed leaves a worktree, which the next one removes.
func TestVerifyRemovesWhatAKilledOneLeft(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"[tasks]\ntest = \"true\"\n")
	base := filepath.Join(os.Getenv("XDG_STATE_HOME"), "boxer", "verify")
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(base, strconv.Itoa(dead.Process.Pid)+"-abc")
	mine := filepath.Join(base, strconv.Itoa(os.Getppid())+"-abc")
	for _, d := range []string{stale, mine} {
		if out, err := exec.Command("git", "-C", dir, "worktree", "add", "-q", "--detach", d).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	base, _ = filepath.EvalSymlinks(base)
	discardVerified(base, dir)
	if _, err := os.Stat(stale); err == nil {
		t.Error("left there")
	}
	if _, err := os.Stat(mine); err != nil {
		t.Error("took the worktree of a verify that is running")
	}
}

// A sandbox can write a main checkout's .git/config, and a checkout or a merge runs what it names.
func TestVerifyRunsNoProgramOfTheRepositorysGitConfig(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"[tasks]\ntest = \"true\"\n")
	ran := filepath.Join(t.TempDir(), "ran")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	commit := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-qm", "x")
	}
	git("branch", "-M", "main")
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.txt filter=F.x merge=M\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commit("1\n2\n3\n4\n5\n")
	git("checkout", "-qb", "side")
	commit("1\n2\n3\n4\nfive\n")
	git("checkout", "-q", "main")
	commit("one\n2\n3\n4\n5\n")
	git("config", "filter.F.x.smudge", "touch "+ran+"; cat")
	git("config", "filter.F.x.clean", "cat")
	git("config", "filter.F.x.required", "true")
	git("config", "merge.M.driver", "touch "+ran)
	code, out := call(t, nil, "verify", "--with", "side")
	if _, err := os.Stat(ran); code != 0 || err == nil || !strings.Contains(out, "not run") {
		t.Errorf("exit %d, ran: %v\n%s", code, err == nil, out)
	}
	// The same line does run it when nothing stops it, so the test would see it.
	git("merge", "-q", "side", "-m", "m")
	if _, err := os.Stat(ran); err != nil {
		t.Error("the planted programs run nowhere; this test shows nothing")
	}
}
