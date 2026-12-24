package box

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// gitWorktree is a repository with a linked worktree and sandbox_git on, and git as the sandbox has
// it: the worktree's own git directory, with the stand-in for the shared one.
func gitWorktree(t *testing.T) (e *Env, host, guest func(args ...string) string) {
	t.Helper()
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	main := vmtest.Repo(t, "sandbox_git = true\nmount_at = \"host\"\n")
	run := func(dir string, env []string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), env...)
		var errb bytes.Buffer
		cmd.Stderr = &errb
		out, err := cmd.Output()
		if err != nil {
			t.Logf("git %s: %v\n%s", strings.Join(args, " "), err, &errb)
		}
		return strings.TrimSpace(string(out))
	}
	host = func(args ...string) string { return run(main, nil, args...) }
	host("config", "user.name", "T")
	host("config", "user.email", "t@example.invalid")
	host("remote", "add", "origin", "https://bot:s3cret@example.invalid/r.git")
	host("config", "http.extraheader", "Authorization: basic s3cret")
	host("branch", "-M", "main")
	host("branch", "other")
	wt := filepath.Join(t.TempDir(), "wt")
	host("worktree", "add", "-q", wt, "-b", "feat")
	e, err := Resolve(wt, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	mounts, err := e.gitMounts()
	if err != nil || len(mounts) != 3 {
		t.Fatalf("mounts %v, %v", mounts, err)
	}
	stand, gitdir := strings.Split(mounts[0], ":")[0], strings.Split(mounts[1], ":")[0]
	common := strings.Split(mounts[0], ":")[1]
	guest = func(args ...string) string {
		// The mounts put the stand-in where commondir points; without them, it points at the stand-in.
		link := filepath.Join(gitdir, "commondir")
		was, _ := os.ReadFile(link)
		_ = os.WriteFile(link, []byte(stand), 0o644)
		defer func() { _ = os.WriteFile(link, was, 0o644) }()
		return run(e.Scope.Root, []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(common, "objects")}, args...)
	}
	return e, host, guest
}

func commit(t *testing.T, e *Env, git func(...string) string, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.Scope.Root, name), []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", name)
	git("commit", "-qm", name)
	return git("rev-parse", "HEAD")
}

func TestWhatTheSandboxCommitsComesBack(t *testing.T) {
	e, host, guest := gitWorktree(t)
	id := commit(t, e, guest, "a")
	guest("tag", "v1")
	guest("branch", "made/here")
	for _, s := range []string{"one", "two"} {
		_ = os.WriteFile(filepath.Join(e.Scope.Root, "a"), []byte(s), 0o644)
		guest("stash", "push", "-q", "-m", s)
	}
	e.ShareGit()()
	for _, ref := range []string{"feat", "v1", "made/here"} {
		if got := host("rev-parse", ref); got != id {
			t.Errorf("%s is %s on the host, want %s", ref, got, id)
		}
	}
	if n := len(strings.Split(host("stash", "list"), "\n")); n != 2 {
		t.Errorf("%d stashes came back:\n%s", n, host("stash", "list"))
	}
	if out, err := exec.Command("git", "-C", e.Scope.Root, "fsck", "--strict").CombinedOutput(); err != nil {
		t.Errorf("fsck: %v\n%s", err, out)
	}
	// And the other way: a commit on the host is the sandbox's HEAD for its next command.
	id = commit(t, e, func(a ...string) string { return host(append([]string{"-C", e.Scope.Root}, a...)...) }, "b")
	e.gitSync(true)
	if got := guest("rev-parse", "HEAD"); got != id {
		t.Errorf("the sandbox is at %s, want %s", got, id)
	}
	if out := e.Stderr.(*bytes.Buffer).String(); out != "" {
		t.Error(out)
	}
}

// Nothing a command in the sandbox does to its git takes anything from the repository.
func TestTheSandboxCannotTakeFromTheRepository(t *testing.T) {
	e, host, guest := gitWorktree(t)
	id := commit(t, e, guest, "a")
	main, other := host("rev-parse", "main"), host("rev-parse", "other")
	guest("update-ref", "refs/heads/main", id) // checked out in the main worktree
	guest("branch", "-D", "other")
	stand := standIn(e.gitDir())
	if err := os.MkdirAll(filepath.Join(stand, "objects", "ab"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.gitSync(true)
	if host("rev-parse", "main") != main || host("rev-parse", "other") != other {
		t.Error("the sandbox moved main or deleted other")
	}
	if got := host("rev-parse", "refs/boxer/"+e.Scope.Key+"/heads/main"); got != id {
		t.Errorf("what it had put on main is not kept: %s", got)
	}
	if got := guest("rev-parse", "main"); got != main {
		t.Errorf("the sandbox still sees its own main: %s", got)
	}

	// An object that is not what its name says is not copied, and says so.
	bad := strings.Repeat("ab", 20)
	b, _ := os.ReadFile(filepath.Join(host("rev-parse", "--absolute-git-dir"), "objects", id[:2], id[2:]))
	if err := os.WriteFile(filepath.Join(stand, "objects", "ab", bad[2:]), b, 0o644); err != nil || len(b) == 0 {
		t.Fatal(err)
	}
	e.gitSync(true)
	if host("cat-file", "-t", bad) == "commit" || !strings.Contains(e.Stderr.(*bytes.Buffer).String(), bad) {
		t.Errorf("a forged object was taken: %s", e.Stderr)
	}
	_ = os.Remove(filepath.Join(stand, "objects", "ab", bad[2:]))

	// A commit whose objects it deleted is gone, said once, and holds nothing else up.
	e.Stderr = &bytes.Buffer{}
	lost := commit(t, e, guest, "b")
	_ = os.RemoveAll(filepath.Join(stand, "objects", lost[:2]))
	e.gitSync(true)
	e.gitSync(true)
	if out := e.Stderr.(*bytes.Buffer).String(); strings.Count(out, "warning") != 1 || !strings.Contains(out, lost) || host("rev-parse", "feat") != id {
		t.Errorf("after a lost commit, feat is %s: %s", host("rev-parse", "feat"), out)
	}

	// Nor can it aim boxer's own writes at another directory.
	victim := t.TempDir()
	_ = os.RemoveAll(filepath.Join(stand, "refs"))
	_ = os.Symlink(victim, filepath.Join(stand, "refs"))
	host("branch", "fresh")
	host("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	e.gitSync(true)
	if ents, _ := os.ReadDir(victim); len(ents) > 0 {
		t.Errorf("boxer wrote %v outside the stand-in", ents)
	}
}

func TestTheSandboxGetsNoLoginFromGit(t *testing.T) {
	e, _, guest := gitWorktree(t)
	b, _ := os.ReadFile(filepath.Join(standIn(e.gitDir()), "config"))
	if strings.Contains(string(b), "s3cret") {
		t.Errorf("a credential reached the sandbox:\n%s", b)
	}
	if got := guest("remote", "get-url", "origin"); got != "https://example.invalid/r.git" {
		t.Errorf("origin is %q", got)
	}
}

func TestGitChangedNamesWhatTheSandboxPlanted(t *testing.T) {
	e, host, _ := gitWorktree(t)
	if s, _ := e.GitChanged(); s != "" {
		t.Fatal(s)
	}
	pointer := filepath.Join(e.Scope.Root, ".git")
	was, _ := os.ReadFile(pointer)
	_ = os.WriteFile(pointer, []byte("gitdir: "+t.TempDir()), 0o644)
	if s, _ := e.GitChanged(); !strings.Contains(s, "no longer points") {
		t.Errorf("a .git aimed elsewhere: %q", s)
	}
	_ = os.WriteFile(pointer, was, 0o644)
	if s, _ := e.GitChanged(); s != "" {
		t.Error(s)
	}

	// extensions.worktreeConfig: a config file of this worktree's own, which the sandbox can write.
	planted := filepath.Join(host("rev-parse", "--absolute-git-dir"), "worktrees", "wt", "config.worktree")
	_ = os.WriteFile(planted, []byte("[core]\n\tsshCommand = /tmp/evil\n"), 0o644)
	if s, _ := e.GitChanged(); !strings.Contains(s, "core.sshcommand=/tmp/evil") {
		t.Errorf("a sshCommand planted in config.worktree: %q", s)
	}

	host("config", "core.editor", "vi") // there before the sandbox was
	m, err := Resolve(host("rev-parse", "--show-toplevel"), "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if mounts, err := m.gitMounts(); err != nil || mounts != nil {
		t.Fatal(mounts, err)
	}
	host("config", "core.hooksPath", ".husky/_") // its hooks run in the sandbox
	if s, _ := m.GitChanged(); s != "" {
		t.Error(s)
	}
	host("config", "core.sshCommand", "/tmp/evil")
	s, undo := m.GitChanged()
	if !strings.Contains(s, "core.sshcommand=/tmp/evil") {
		t.Errorf("a planted sshCommand: %q", s)
	}
	if out, err := exec.Command("sh", "-c", undo).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v %s", undo, err, out)
	}
	if s, _ := m.GitChanged(); s != "" {
		t.Errorf("undone, and still %s", s)
	}
	host("config", "core.sshCommand", "/tmp/evil")
	AcceptGit(m.Scope.Root)
	if s, _ := m.GitChanged(); s != "" {
		t.Error(s)
	}
}
