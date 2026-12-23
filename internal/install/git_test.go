package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	return dir
}

func TestGitHookMergesIdempotentlyAndFiresOnWorktreeAdd(t *testing.T) {
	dir := gitRepo(t)
	hooks := filepath.Join(dir, "myhooks")
	os.MkdirAll(hooks, 0o755)
	exec.Command("git", "-C", dir, "config", "core.hooksPath", hooks).Run()
	existing := "#!/bin/sh\necho theirs >> " + filepath.Join(dir, "fired") + "\n"
	os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte(existing), 0o755)
	if GitInstalled(dir) {
		t.Fatal("not installed yet")
	}
	for i := 0; i < 2; i++ {
		if _, err := Git(dir); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(hooks, "post-checkout"))
	s := string(b)
	if !strings.HasPrefix(s, existing) || strings.Count(s, gitBlockStart) != 1 || !strings.Contains(s, "boxer up --detach") {
		t.Fatalf("merge: %q", s)
	}
	if !GitInstalled(dir) {
		t.Fatal("GitInstalled after install")
	}
	// A fake boxer on PATH records that the hook ran it in the new worktree, with flag 1.
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "boxer"), []byte("#!/bin/sh\necho \"$PWD $*\" >> "+filepath.Join(dir, "fired")+"\n"), 0o755)
	wt := filepath.Join(t.TempDir(), "wt")
	cmd := exec.Command("git", "-C", dir, "worktree", "add", "-q", wt, "-b", "wt")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	fired, _ := os.ReadFile(filepath.Join(dir, "fired"))
	wtReal, _ := filepath.EvalSymlinks(wt)
	if !strings.Contains(string(fired), "theirs") || !strings.Contains(string(fired), wtReal+" up --detach") {
		t.Fatalf("hook did not run boxer up in the new worktree: %q", fired)
	}
}

func TestGitHookCreatesFileWhenAbsent(t *testing.T) {
	dir := gitRepo(t)
	if _, err := Git(dir); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, ".git", "hooks", "post-checkout")
	b, err := os.ReadFile(p)
	if err != nil || !strings.HasPrefix(string(b), "#!/bin/sh\n"+gitBlockStart) {
		t.Fatalf("%v %q", err, b)
	}
	if st, _ := os.Stat(p); st.Mode()&0o111 == 0 {
		t.Fatal("hook must be executable")
	}
}

// husky 9 points core.hooksPath at .husky/_, whose generated post-checkout runs .husky/post-checkout
// and exits: a block appended to the generated file never ran. boxer's block goes in the file
// husky runs, and a checkout that changes no worktree still succeeds through husky's `sh -e`.
func TestGitHookUnderHusky(t *testing.T) {
	dir := gitRepo(t)
	gen := filepath.Join(dir, ".husky", "_")
	os.MkdirAll(gen, 0o755)
	// husky 9's own wrapper and runner, cut to what decides the outcome.
	wrapper := "#!/usr/bin/env sh\n. \"$(dirname \"$0\")/h\"\n"
	os.WriteFile(filepath.Join(gen, "post-checkout"), []byte(wrapper), 0o755)
	os.WriteFile(filepath.Join(gen, "h"), []byte(`#!/usr/bin/env sh
n=$(basename "$0")
s=$(dirname "$(dirname "$0")")/$n
[ ! -f "$s" ] && exit 0
sh -e "$s" "$@"
c=$?
[ $c != 0 ] && echo "husky - $n script failed (code $c)"
exit $c
`), 0o755)
	exec.Command("git", "-C", dir, "config", "core.hooksPath", ".husky/_").Run()
	if _, err := Git(dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(gen, "post-checkout")); string(b) != wrapper {
		t.Fatalf("husky's generated hook was edited:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".husky", "post-checkout")); !strings.Contains(string(b), gitBlockStart) {
		t.Fatalf(".husky/post-checkout: %q", b)
	}
	if !GitInstalled(dir) {
		t.Fatal("GitInstalled must look where husky runs the hook")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "boxer"), []byte("#!/bin/sh\necho \"$*\" >> "+filepath.Join(dir, "fired")+"\n"), 0o755)
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644)
	for _, args := range [][]string{{"add", "f"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "f"}} {
		exec.Command("git", append([]string{"-C", dir}, args...)...).Run()
	}
	os.WriteFile(filepath.Join(dir, "f"), []byte("y"), 0o644)
	cmd := exec.Command("git", "-C", dir, "checkout", "--", "f")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(out), "failed") {
		t.Fatalf("a file checkout must succeed: %v %s", err, out)
	}
	cmd = exec.Command("git", "-C", dir, "worktree", "add", "-q", filepath.Join(t.TempDir(), "wt"), "-b", "wt")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if fired, _ := os.ReadFile(filepath.Join(dir, "fired")); !strings.Contains(string(fired), "up --detach") {
		t.Fatalf("boxer did not run for the new worktree: %q", fired)
	}
}

// husky 9 runs .husky/post-checkout with `sh -e`, so an ordinary husky hook has no executable bit
// (`npx husky init` writes its hooks 0644). Refusing it as a disabled hook refused every husky repo.
func TestGitHookUnderHuskyNeedsNoExecutableBit(t *testing.T) {
	dir := gitRepo(t)
	os.MkdirAll(filepath.Join(dir, ".husky", "_"), 0o755)
	exec.Command("git", "-C", dir, "config", "core.hooksPath", ".husky/_").Run()
	p := filepath.Join(dir, ".husky", "post-checkout")
	os.WriteFile(p, []byte("echo mine\n"), 0o644)
	os.Chmod(p, 0o644)
	if _, err := Git(dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); !strings.HasPrefix(string(b), "echo mine\n") || !strings.Contains(string(b), gitBlockStart) {
		t.Fatalf(".husky/post-checkout: %q", b)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o644 {
		t.Fatalf("husky's hook was made executable: %v", st.Mode().Perm())
	}
}

// An existing hook keeps its mode, and `env -S bash -e` is a bash script.
func TestGitHookKeepsModeAndReadsEnvOptions(t *testing.T) {
	dir := gitRepo(t)
	p := filepath.Join(dir, ".git", "hooks", "post-checkout")
	os.WriteFile(p, []byte("#!/usr/bin/env -S bash -e\necho mine\n"), 0o744)
	os.Chmod(p, 0o744)
	if _, err := Git(dir); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o744 {
		t.Fatalf("mode changed to %v", st.Mode().Perm())
	}
	if shebang("#!/usr/bin/env -S python3 -u\n") != "python3" {
		t.Fatal("env's options are not the interpreter")
	}
}

// A hook without its executable bit is one the user switched off. Writing boxer's block into it
// and making it executable switched the user's own lines back on, so it is refused instead.
func TestGitHookDoesNotEnableADisabledHook(t *testing.T) {
	dir := gitRepo(t)
	p := filepath.Join(dir, ".git", "hooks", "post-checkout")
	os.WriteFile(p, []byte("#!/bin/sh\necho mine\n"), 0o644)
	os.Chmod(p, 0o644)
	_, err := Git(dir)
	if err == nil || !strings.Contains(err.Error(), "not executable") || !strings.Contains(err.Error(), "\nfix: ") {
		t.Fatalf("want a refusal with a fix line, got %v", err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o644 {
		t.Fatalf("the disabled hook was enabled: %v", st.Mode().Perm())
	}
	if b, _ := os.ReadFile(p); string(b) != "#!/bin/sh\necho mine\n" {
		t.Fatalf("the disabled hook was changed: %q", b)
	}
}

// Switching branches fires post-checkout with the same flag as a new worktree, and used to create a
// sandbox for a checkout nobody was running anything in.
func TestGitHookIgnoresABranchSwitch(t *testing.T) {
	dir := gitRepo(t)
	if _, err := Git(dir); err != nil {
		t.Fatal(err)
	}
	hook, _, _ := hookPath(dir)
	bin, fired := t.TempDir(), filepath.Join(t.TempDir(), "fired")
	os.WriteFile(filepath.Join(bin, "boxer"), []byte("#!/bin/sh\necho x >> "+fired+"\n"), 0o755)
	run := func(old string) bool {
		os.Remove(fired)
		// -e, as husky runs it.
		cmd := exec.Command("sh", "-e", hook, old, "bbbb", "1")
		cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		_, err := os.Stat(fired)
		return err == nil
	}
	if run("1000000000000000000000000000000000000000") {
		t.Error("a branch switch warmed a sandbox")
	}
	if !run(strings.Repeat("0", 40)) || !run(strings.Repeat("0", 64)) {
		t.Error("a new worktree must warm one, SHA-1 and SHA-256")
	}
}
