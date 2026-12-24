package box

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/sh"
)

// git stays on the host, with the person's logins and signing keys, but the hooks it runs are the
// repository's: `npx lint-staged` from a file any postinstall script could have rewritten. So with
// sandbox_git the agent's git is told, through its environment, to look for hooks in a directory of
// boxer's, and what it finds there is `boxer githook`, which runs the repository's own in the sandbox.

// GitHooks are the hooks boxer stands in for: those git runs around what an agent does.
// shortcut: post-index-change and reference-transaction are left out and do not run, because git
// calls them several times per command; add them when a repository is found that needs one.
var GitHooks = []string{"applypatch-msg", "pre-applypatch", "post-applypatch", "pre-commit", "pre-merge-commit",
	"prepare-commit-msg", "commit-msg", "post-commit", "pre-rebase", "post-checkout", "post-merge", "pre-push",
	"post-rewrite", "pre-auto-gc"}

func gitHooksDir() string { return filepath.Join(stateRoot(), "githooks") }

// GitHookEnv is the environment that sends the agent's git to boxer for its hooks, as NAME=value, or
// nil where sandbox_git is off. It writes the directory it names.
func (e *Env) GitHookEnv() ([]string, error) {
	if !e.Cfg.SandboxGit || e.Cfg.Mode == "off" || e.Inside() {
		return nil, nil
	}
	dir := gitHooksDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	for _, name := range GitHooks {
		want := []byte("#!/bin/sh\nexec boxer githook " + name + " \"$@\"\n")
		if have, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(have, want) {
			if err := writeAtomic(filepath.Join(dir, name), want, 0o755); err != nil {
				return nil, err
			}
		}
	}
	// After any the person's own environment sets.
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	env := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", n+1), fmt.Sprintf("GIT_CONFIG_KEY_%d=core.hooksPath", n), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, dir)}
	ids := e.IdentityArgs()
	for i := 0; i+1 < len(ids); i += 2 {
		env = append(env, map[string]string{"--harness": "BOXER_HARNESS", "--session": "BOXER_SESSION_ID", "--agent": "BOXER_AGENT_ID"}[ids[i]]+"="+ids[i+1])
	}
	return env, nil
}

const hookSessions = "githook-sessions"

func (e *Env) hookSession() string {
	sum := sha256.Sum256([]byte(e.ID.SessionID))
	return filepath.Join(stateRoot(), hookSessions, hex.EncodeToString(sum[:8]))
}

// HooksExported records that this session's shell was given GitHookEnv, and HaveHooks reads it. A session
// that began before sandbox_git was approved, or whose start hook did not run, was not, and its git
// commands ran the repository's hooks on this machine and said nothing.
func (e *Env) HooksExported() error {
	p := e.hookSession()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte("1 "+dirID(e.Scope.Root)), 0o644)
}

func (e *Env) HaveHooks() bool { return e.ID.SessionID != "" && exists(e.hookSession()) }

// Exports renders NAME=value settings as one shell command.
func Exports(env []string) string {
	line := "export"
	for _, kv := range env {
		name, val, _ := strings.Cut(kv, "=")
		if strings.Trim(val, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/:@-") != "" {
			val = sh.Quote(val)
		}
		line += " " + name + "=" + val
	}
	return line
}

// OwnGitHooks undoes GitHookEnv in this process, so that git answers for the repository again.
func OwnGitHooks() {
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	for i := range n {
		if val := fmt.Sprintf("GIT_CONFIG_VALUE_%d", i); os.Getenv(val) == gitHooksDir() {
			_ = os.Setenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i), "boxer.hooks")
		}
	}
}

var hooksPath = regexp.MustCompile(`(?mi)^\s*hookspath\s*=\s*(\S+)\s*$`)

// hooksPathIn is the last core.hooksPath a stand-in's config sets, or "".
func hooksPathIn(cfg []byte) string {
	m := hooksPath.FindAllSubmatch(cfg, -1)
	if len(m) == 0 {
		return ""
	}
	return strings.Trim(string(m[len(m)-1][1]), `"`)
}

// HasGitHooks reports whether the repository has a hook boxer would run.
func (e *Env) HasGitHooks() bool {
	return slices.ContainsFunc(GitHooks, func(name string) bool { p, _ := e.findGitHook(name); return p != "" })
}

// findGitHook is the path of the repository's hook on this machine, "" when it has none. inGuest is
// the path the sandbox sees it at; "" for a hook that is the person's own rather than the
// repository's, or that git-lfs put there, which needs the person's login.
func (e *Env) findGitHook(name string) (path, inGuest string) {
	root := e.Scope.Root
	common := filepath.Join(root, ".git")
	if e.Git.Linked {
		if _, c, ok := linkedGit(root); ok {
			common = c
		}
	}
	ours, _ := os.Stat(gitHooksDir())
	runnable := func(p string) bool {
		// Never boxer's own, however git was told of it: it would call itself for ever.
		if dir, err := os.Stat(filepath.Dir(p)); err != nil || os.SameFile(dir, ours) {
			return false
		}
		st, err := os.Stat(p)
		return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
	}
	dir := filepath.Join(common, "hooks")
	out, _ := exec.Command("git", "-C", root, "config", "--type=path", "--get-all", "core.hooksPath").Output()
	for _, d := range strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' }) { // the last one counts, as in git
		if !filepath.IsAbs(d) {
			d = filepath.Join(root, d)
		}
		if st, err := os.Stat(d); err != nil || !os.SameFile(st, ours) {
			dir = d
		}
	}
	if p := filepath.Join(dir, name); runnable(p) {
		return p, e.guestPath(p, common)
	}
	if !e.Git.Linked {
		return "", ""
	}
	// What a tool in the sandbox set up went to the stand-in: husky's hooks path, a file pre-commit wrote.
	stand, err := os.OpenRoot(standIn(e.gitDir()))
	if err != nil {
		return "", ""
	}
	defer func() { _ = stand.Close() }()
	cfg, _ := guestFile(stand.FS(), "config", 1<<20)
	if dir := hooksPathIn(cfg); dir != "" {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		} else if rel, err := filepath.Rel(e.MountAt(), dir); err == nil && filepath.IsLocal(rel) {
			dir = filepath.Join(root, rel)
		}
		if p := filepath.Join(dir, name); runnable(p) {
			return p, e.guestPath(p, common)
		}
	}
	if st, err := fs.Stat(stand.FS(), "hooks/"+name); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
		return filepath.Join(stand.Name(), "hooks", name), filepath.Join(common, "hooks", name)
	}
	return "", ""
}

// guestPath is where the sandbox sees a path of the worktree or of the shared git directory; "" when
// it sees it nowhere.
func (e *Env) guestPath(p, common string) string {
	within := func(p, dir string) (string, bool) {
		rel, err := filepath.Rel(dir, p)
		return rel, err == nil && filepath.IsLocal(rel)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		real = p
	}
	for _, p := range []string{p, real} {
		if rel, ok := within(p, e.Scope.Root); ok {
			return filepath.ToSlash(filepath.Join(e.MountAt(), rel))
		}
		if _, ok := within(p, common); ok && e.Git.Linked {
			return p
		}
	}
	return ""
}

// lfsHook is what a line of a hook git-lfs installed looks like, comments and blank lines aside.
var lfsHook = regexp.MustCompile(`^(#.*|command -v git-lfs .*|git lfs [a-z-]+ "\$@")?$`)

// GitHook is the command that runs the repository's hook name, and whether it is for the sandbox. nil
// when there is no such hook. given is the environment git started the hook with.
func (e *Env) GitHook(name string, args, given []string) (argv []string, guest bool) {
	path, inGuest := e.findGitHook(name)
	if path == "" {
		return nil, false
	}
	if b, err := config.ReadGuestFile(path, "", 64<<10); err == nil && bytes.Contains(b, []byte("git lfs ")) &&
		!slices.ContainsFunc(strings.Split(string(b), "\n"), func(l string) bool { return !lfsHook.MatchString(strings.TrimSpace(l)) }) {
		return append([]string{"git", "lfs", name}, args...), false
	}
	if inGuest == "" || !e.Cfg.SandboxGit || e.Cfg.Mode == "off" {
		return append([]string{path}, args...), false
	}
	// The copy the sandbox was given may be older than the hook.
	if common := filepath.Dir(filepath.Dir(inGuest)); e.Git.Linked && inGuest == path && exists(standIn(e.gitDir())) {
		if rel, err := filepath.Rel(common, path); err == nil {
			if stand, err := os.OpenRoot(standIn(e.gitDir())); err == nil {
				b, err := os.ReadFile(path)
				if had, _ := guestFile(stand.FS(), rel, 1<<20); err == nil && !bytes.Equal(b, had) {
					_ = stand.Remove(rel)
					_ = stand.WriteFile(rel, b, 0o755)
				}
				_ = stand.Close()
			}
		}
	}
	there := func(s string) string {
		if rest, ok := strings.CutPrefix(s, e.Scope.Root); ok && (rest == "" || rest[0] == '/') {
			return e.MountAt() + rest
		}
		return s
	}
	argv = []string{"env"}
	for _, kv := range given {
		if k, v, _ := strings.Cut(kv, "="); hookEnv.MatchString(k) {
			argv = append(argv, k+"="+there(v))
		}
	}
	argv = append(argv, inGuest)
	for _, a := range args {
		argv = append(argv, there(urlLogin.ReplaceAllString(a, "$1")))
	}
	return argv, true
}

// hookEnv is what a hook reads of the environment git gives it, and the switches that hook managers
// are told to skip themselves with.
var hookEnv = regexp.MustCompile(`^(GIT_(DIR|INDEX_FILE|WORK_TREE|PREFIX|REFLOG_ACTION|(AUTHOR|COMMITTER)_(NAME|EMAIL|DATE))|HUSKY|SKIP|LEFTHOOK(_\w+)?|PRE_COMMIT_\w+)$`)
