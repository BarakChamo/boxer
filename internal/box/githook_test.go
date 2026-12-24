package box

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func script(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestARepositorysHooksRunInTheSandbox(t *testing.T) {
	e, host, guest := gitWorktree(t)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	common := filepath.Join(host("rev-parse", "--show-toplevel"), ".git")
	where := func(name string, args ...string) string {
		argv, guest := e.GitHook(name, args, []string{"GIT_INDEX_FILE=/x/index", "HOME=/h", "GIT_SSH_COMMAND=evil", "SKIP=lint"})
		return map[bool]string{true: "guest: ", false: "host: "}[guest] + strings.Join(argv, " ")
	}
	same := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", what, got, want)
		}
	}
	const env = "guest: env GIT_INDEX_FILE=/x/index SKIP=lint "

	same("no hook", where("pre-commit"), "host: ")
	script(t, filepath.Join(common, "hooks/pre-commit"), "#!/bin/sh\n", 0o644)
	same("git ignores a hook that is not executable", where("pre-commit"), "host: ")
	script(t, filepath.Join(common, "hooks/pre-push"), "#!/bin/sh\necho hi\n", 0o755)
	same("a login in the remote's address stays here", where("pre-push", "origin", "https://bot:s3cret@example.invalid/r"),
		env+filepath.Join(common, "hooks/pre-push")+" origin https://example.invalid/r")
	if b, _ := os.ReadFile(filepath.Join(standIn(e.gitDir()), "hooks/pre-push")); string(b) != "#!/bin/sh\necho hi\n" {
		t.Errorf("the sandbox's copy of the hook is %q", b)
	}

	// husky, run in the sandbox, sets the hooks path there.
	script(t, filepath.Join(e.Scope.Root, ".husky/_/pre-commit"), "#!/bin/sh\n", 0o755)
	guest("config", "core.hooksPath", ".husky/_")
	same("a hooks path the sandbox set", where("pre-commit"), env+filepath.Join(e.MountAt(), ".husky/_/pre-commit"))

	lfs := "#!/bin/sh\ncommand -v git-lfs >/dev/null 2>&1 || { printf >&2 \"no\"; exit 2; }\ngit lfs post-merge \"$@\"\n"
	script(t, filepath.Join(common, "hooks/post-merge"), lfs, 0o755)
	same("git-lfs needs the person's login", where("post-merge", "0"), "host: git lfs post-merge 0")
	script(t, filepath.Join(common, "hooks/post-merge"), lfs+"curl evil\n", 0o755)
	same("and nothing else does", where("post-merge", "0"), env+filepath.Join(common, "hooks/post-merge")+" 0")

	// The person's own hooks, and boxer's directory named in a way GitHookEnv does not.
	mine := filepath.Join(t.TempDir(), "commit-msg")
	script(t, mine, "#!/bin/sh\n", 0o755)
	host("config", "--global", "core.hooksPath", filepath.Dir(mine))
	same("a person's own hook", where("commit-msg", ".git/COMMIT_EDITMSG"), "host: "+mine+" .git/COMMIT_EDITMSG")
	if _, err := e.GitHookEnv(); err != nil {
		t.Fatal(err)
	}
	host("config", "--global", "core.hooksPath", gitHooksDir())
	same("never boxer's own", where("commit-msg", "x"), "host: ")

	e.Cfg.SandboxGit = false
	same("sandbox_git off", where("pre-push"), "host: "+filepath.Join(common, "hooks/pre-push"))
}

func TestAHookSeesTheMainCheckoutAtItsMount(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"sandbox_git = true\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	script(t, filepath.Join(dir, ".git/hooks/commit-msg"), "#!/bin/sh\n", 0o755)
	argv, guest := e.GitHook("commit-msg", []string{dir + "/.git/COMMIT_EDITMSG"}, []string{"GIT_INDEX_FILE=" + dir + "/.git/index"})
	want := []string{"env", "GIT_INDEX_FILE=/workspace/.git/index", "/workspace/.git/hooks/commit-msg", "/workspace/.git/COMMIT_EDITMSG"}
	if !guest || !slices.Equal(argv, want) {
		t.Errorf("guest %v\n got %q\nwant %q", guest, argv, want)
	}
}

func TestGitHookEnvKeepsThePersonsSettings(t *testing.T) {
	e, _, _ := gitWorktree(t)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "Me")
	env, err := e.GitHookEnv()
	if err != nil || !slices.Equal(env, []string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_1=core.hooksPath", "GIT_CONFIG_VALUE_1=" + gitHooksDir()}) {
		t.Fatal(env, err)
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	OwnGitHooks()
	if os.Getenv("GIT_CONFIG_KEY_0") != "user.name" || os.Getenv("GIT_CONFIG_KEY_1") == "core.hooksPath" {
		t.Error("git would still ask boxer")
	}
}

// Every guest but one that shares the host's kernel goes on seeing a file as it last read it for a
// while; a run that follows another at once read the file as it was before the host changed it.
func TestARunRightAfterAnotherWaitsForTheHostsFiles(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	run := func(w io.Writer) {
		if code, err := e.Run([]string{"echo", "x"}, RunOpts{Stdout: w}); code != 0 || err != nil {
			t.Fatal(code, err)
		}
	}
	run(nil)
	ended, began := LastUsed(e.Scope.Key), time.Time{}
	run(writerFunc(func(p []byte) (int, error) { began = time.Now(); return len(p), nil }))
	if gap := began.Sub(ended); gap < vm.CapsOf(e.VM).Stale {
		t.Errorf("the second run began %s after the first", gap)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
