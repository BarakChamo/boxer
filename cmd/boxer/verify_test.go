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

// verifyRepo is a repository on main with this boxer.toml, and git and a commit of another one in it.
func verifyRepo(t *testing.T, toml string) (dir string, git func(args ...string), commit func(toml string)) {
	t.Helper()
	vmtest.Install(t)
	dir = vmtest.RepoIn(t, vmtest.NoWorktreeCheck+toml)
	git = func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	commit = func(toml string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "boxer.toml"), []byte(vmtest.NoWorktreeCheck+toml), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-q", "--allow-empty", "-m", "x")
	}
	git("branch", "-M", "main")
	commit(toml)
	return dir, git, commit
}

// A branch that sets its own check to `true` passes, and the receipt says that it did.
func TestVerifySaysWhenABranchChangesItsCheck(t *testing.T) {
	t.Setenv("BOXER_TRUST", "1")
	dir, git, commit := verifyRepo(t, "[tasks]\ntest = \"false\"\n")
	git("checkout", "-qb", "cheat")
	commit("setup = [\"true `x`\"]\n[env]\nA = \"hunter2\"\n[tasks]\ntest = \"true\"\n")
	var r receipt
	names := func() (s string) {
		for _, c := range r.Changed {
			s += c.Name + " "
		}
		return s
	}
	if code, _ := call(t, &r, "verify", "--json", "--with", "main"); code != 0 || r.Result != "pass" || r.Compared == nil || r.Compared.Ref != "main" ||
		names() != "tasks.test setup env " || r.Changed[0].Here != "true" || r.Changed[0].There != "false" {
		t.Errorf("%d %+v", code, r)
	}
	if code, out := call(t, nil, "verify", "--markdown", "--with", "main"); code != 0 || !strings.Contains(out, "- tasks.test is `true` here, and `false` in `main`\n") ||
		!strings.Contains(out, "warning: this check is not the one main has: tasks.test") || !strings.Contains(out, "- setup is `[\"true 'x'\"]` here, and not set in `main`") || strings.Contains(out, "hunter2") {
		t.Errorf("%d %s", code, out)
	}
	if _, out := call(t, nil, "verify", "--with", "main"); !strings.Contains(out, "changed    tasks.test is `true` here") {
		t.Error(out)
	}
	// Without --with it is the default branch: what the main checkout has, where there is no remote.
	git("checkout", "-q", "main")
	r = receipt{}
	if code, _ := call(t, &r, "verify", "--json", "cheat"); code != 0 || names() != "tasks.test setup env " {
		t.Errorf("%d %+v", code, r)
	}
	r = receipt{}
	if call(t, &r, "verify", "--json", "main"); r.Compared == nil || len(r.Changed) > 0 {
		t.Errorf("nothing changed: %+v", r)
	}
	// Dropping the verify task leaves the test task to be run instead, which is the same as it was.
	commit("[tasks]\ntest = \"true\"\nverify = \"false\"\n")
	git("checkout", "-qb", "drops")
	commit("[tasks]\ntest = \"true\"\n")
	git("update-ref", "refs/remotes/origin/main", "main")
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	r = receipt{}
	if code, _ := call(t, &r, "verify", "--json"); code != 0 || names() != "tasks.verify " || r.Compared.Ref != "origin/main" {
		t.Errorf("%s: %d %+v", dir, code, r)
	}
}

// A run that could not say anything about the commit leaves the receipt of one that did.
func TestVerifyErrorKeepsAnEarlierVerdict(t *testing.T) {
	t.Setenv("BOXER_TRUST", "1")
	_, _, _ = verifyRepo(t, "[tasks]\ntest = \"true\"\nbad = \"false\"\n")
	saved := func() string {
		t.Helper()
		kept, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "boxer", "receipts", "*.json"))
		if len(kept) != 1 {
			t.Fatalf("receipts: %q", kept)
		}
		b, _ := os.ReadFile(kept[0])
		_, rest, _ := strings.Cut(string(b), `"result": "`)
		result, _, _ := strings.Cut(rest, `"`)
		return result
	}
	for _, step := range []struct{ task, want string }{{"nosuch", "error"}, {"test", "pass"}, {"nosuch", "pass"}, {"bad", "fail"}, {"nosuch", "fail"}} {
		_, out := call(t, nil, "verify", "--task", step.task)
		if got := saved(); got != step.want {
			t.Errorf("after --task %s the receipt says %s, want %s\n%s", step.task, got, step.want, out)
		}
	}
}

func TestVerifyMarkdownSaysWhatWasHeldBack(t *testing.T) {
	verifyRepo(t, "[tasks]\ntest = \"true\"\n[network]\nports = [\"auto:3000\"]\n")
	t.Setenv("BOXER_TRUST", "") // which vmtest sets
	if code, out := call(t, nil, "verify", "--markdown"); code != 0 || !strings.Contains(out, "\nSettings held back: ") || !strings.Contains(out, "(network.ports)") {
		t.Errorf("%d %s", code, out)
	}
}

// The worktree verify was refused in is gone when a person reads why, so the fix names one that is there,
// and doing what it says is enough.
func TestVerifyRefusalNamesAPlaceToApprove(t *testing.T) {
	dir, git, commit := verifyRepo(t, "backend = \"docker\"\n[tasks]\ntest = \"true\"\n")
	t.Setenv("BOXER_TRUST", "")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("BOXER_SMOLVM", filepath.Join(bin, "no-smolvm"))
	git("checkout", "-qb", "other")
	commit("backend = \"docker\"\n[tasks]\ntest = \"true\"\n[network]\nmode = \"on\"\n")
	git("checkout", "-q", "main")
	for _, commit := range []string{"main", "other"} {
		t.Chdir(dir)
		var r receipt
		call(t, &r, "verify", "--json", commit)
		_, fix, _ := strings.Cut(r.Error, "ask the person running boxer to run: ")
		fix, _, _ = strings.Cut(fix, " (an agent")
		before, again, ok := strings.Cut(fix, " && boxer trust && boxer ")
		if !strings.Contains(r.Error, "UNTRUSTED_CONFIG") || strings.Contains(r.Error, filepath.Join("boxer", "verify")) || !ok {
			t.Fatalf("%s: %s", commit, r.Error)
		}
		out, err := exec.Command("sh", "-c", "{ "+before+"; } >&2 && pwd").Output()
		if err != nil {
			t.Fatalf("%s: %v", before, err)
		}
		t.Chdir(strings.TrimSpace(string(out)))
		if code, out := call(t, nil, "trust"); code != 0 {
			t.Fatal(out)
		}
		if _, out := call(t, nil, strings.Fields(again)...); strings.Contains(out, "UNTRUSTED_CONFIG") || !strings.Contains(out, "BACKEND_UNAVAILABLE") {
			t.Errorf("%s: refused again after %s\n%s", commit, fix, out)
		}
	}
}
