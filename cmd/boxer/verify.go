package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
)

// receipt is what `boxer verify` found: which commit, in what, with which command lines. It is this
// machine's word and carries no signature.
type receipt struct {
	Version  int           `json:"version"`
	Result   string        `json:"result"` // pass, fail, conflict or error
	Commit   string        `json:"commit"`
	With     *verifiedWith `json:"with,omitempty"`
	Tasks    []verifiedRun `json:"tasks"`
	Conflict []string      `json:"conflicts,omitempty"`
	Error    string        `json:"error,omitempty"`
	HeldBack string        `json:"held_back,omitempty"` // settings of the commit that did not take effect
	Backend  string        `json:"backend,omitempty"`
	Image    string        `json:"image,omitempty"`
	ImageID  string        `json:"image_id,omitempty"`
	Platform string        `json:"platform"` // of the machine, not of the sandbox
	Boxer    string        `json:"boxer"`
	Started  time.Time     `json:"started"`
	Seconds  float64       `json:"seconds"`
	Path     string        `json:"-"`
}

type verifiedWith struct {
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
}

type verifiedRun struct {
	Name    string           `json:"name"`
	Command string           `json:"command"`
	Exit    int              `json:"exit"`
	Seconds float64          `json:"seconds"`
	Tests   *box.TestSummary `json:"tests,omitempty"`
}

// verifyCmd runs the project's tasks on a commit as it is in git: in a new worktree and a new sandbox,
// both removed after. What an agent's own run cannot say is whether the commit works without the file it
// forgot to add, or once it is merged.
func verifyCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	with := fs.String("with", "", "merge this branch or commit in first, as merging the pull request would")
	names := fs.String("task", "", "comma-separated tasks; default the one called verify, else test")
	asJSON := fs.Bool("json", false, "print the receipt as JSON; the tasks' output goes to stderr")
	asMarkdown := fs.Bool("markdown", false, "print the receipt for a pull request; the tasks' output goes to stderr")
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: boxer verify [--with <branch>] [--task a,b] [--json | --markdown] [commit]")
		return 2
	}
	refuse := func(cause, reason, fix string) int {
		err := &box.Error{Reason: reason, Cause: cause, Fix: fix}
		emit(stdout, errorRow(err), *asJSON)
		fmt.Fprintln(stderr, err)
		return 1
	}
	if vm.Inside() {
		return refuse("INSIDE", "verify makes a sandbox of its own, and this is already one", "run `boxer verify` on the host")
	}
	wt, _ := cwdRoot()
	if wt == "" {
		return refuse("NO_REPOSITORY", "not inside a git repository", "cd into the repository, then run `boxer verify`")
	}
	rev := fs.Arg(0)
	if rev == "" {
		rev = "HEAD"
	}
	commit := func(rev string) (string, error) {
		out, err := scope.GitCommand(wt, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}").Output()
		return strings.TrimSpace(string(out)), err
	}
	r := receipt{Version: 1, Platform: runtime.GOOS + "/" + runtime.GOARCH, Boxer: version(), Started: time.Now().UTC().Truncate(time.Second), Tasks: []verifiedRun{}}
	var err error
	if r.Commit, err = commit(rev); err != nil {
		return refuse("NO_SUCH_COMMIT", fmt.Sprintf("%q names no commit here", rev), "git log --oneline")
	}
	if *with != "" {
		r.With = &verifiedWith{Ref: *with}
		if r.With.Commit, err = commit(*with); err != nil {
			return refuse("NO_SUCH_COMMIT", fmt.Sprintf("%q names no commit here", *with), "git fetch, then name it as `git branch -a` does, such as origin/main")
		}
	}
	if fs.NArg() == 0 {
		if out, err := scope.GitCommand(wt, "status", "--porcelain").Output(); err == nil && len(out) > 0 {
			fmt.Fprintln(stderr, "boxer: warning: what is not committed here is not part of what is verified")
		}
	}

	// Registered for all of it: the worktree and the sandbox go whatever ends this.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	taskOut := stdout
	if *asJSON || *asMarkdown || strings.EqualFold(os.Getenv("BOXER_OUTPUT"), "json") {
		taskOut = stderr
	}
	stopped := r.verify(wt, *names, sigs, taskOut, stderr)
	if stopped != nil {
		fmt.Fprintln(stderr, "boxer: interrupted; nothing was verified")
		return 128 + int(stopped.(syscall.Signal))
	}
	r.Seconds = time.Since(r.Started).Round(time.Millisecond).Seconds()
	r.save(stderr)
	switch {
	case emit(stdout, r, *asJSON):
	case *asMarkdown:
		fmt.Fprint(stdout, r.markdown())
	default:
		fmt.Fprint(stdout, r.text())
	}
	if r.Result != "pass" {
		return 1
	}
	return 0
}

// verify fills in the receipt. It returns the signal that ended it, if one did.
func (r *receipt) verify(wt, names string, sigs chan os.Signal, stdout, stderr io.Writer) (stopped os.Signal) {
	r.Result = "error"
	fail := func(err error) os.Signal {
		r.Error = err.Error()
		return nil
	}
	env, programs := withoutPrograms(wt)
	if len(programs) > 0 {
		fmt.Fprintf(stderr, "boxer: warning: not run, because a sandbox can write this repository's git configuration: %s\n", strings.Join(programs, ", "))
	}
	git := func(args ...string) (string, error) {
		cmd := scope.GitCommand(wt, args...)
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.Output()
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			err = errors.New(strings.TrimSpace(string(ee.Stderr)))
		}
		return string(out), err
	}
	at := r.Commit
	if r.With != nil {
		// Merged in git's object store, so no checkout of the person's is touched.
		out, err := git("merge-tree", "--write-tree", "--name-only", "--no-messages", r.Commit, r.With.Commit)
		tree, rest, _ := strings.Cut(out, "\n")
		if err != nil && strings.TrimSpace(rest) != "" {
			r.Result, r.Conflict = "conflict", strings.Split(strings.TrimSpace(rest), "\n")
			return nil
		}
		if err != nil {
			return fail(fmt.Errorf("git could not merge the two (it needs git 2.38 or later): %w", err))
		}
		out, err = git("-c", "user.name=boxer", "-c", "user.email=boxer@localhost", "commit-tree", tree, "-p", r.Commit, "-p", r.With.Commit, "-m", "boxer verify")
		if err != nil {
			return fail(err)
		}
		at = strings.TrimSpace(out)
	}
	base := filepath.Join(box.StateDir(), "verify")
	discardVerified(base, wt)
	// Named for the process, so that one that was killed is told from one at work.
	dir := filepath.Join(base, strconv.Itoa(os.Getpid())+"-"+at[:12])
	if err := os.MkdirAll(base, 0o755); err != nil {
		return fail(err)
	}
	defer discard(wt, dir)
	if _, err := git("worktree", "add", "--detach", "--quiet", dir, at); err != nil {
		return fail(err)
	}
	if err := box.ExtendTrust(wt, dir); err != nil {
		return fail(err)
	}
	// Its own sandbox, whatever the repository shares between worktrees.
	for k, v := range map[string]string{"BOXER_ISOLATION": "worktree", "BOXER_INTEGRATION": "outside"} {
		if old, had := os.LookupEnv(k); had {
			defer os.Setenv(k, old) //nolint:errcheck // restoring what was there
		} else {
			defer os.Unsetenv(k) //nolint:errcheck
		}
		_ = os.Setenv(k, v)
	}
	e, err := box.Resolve(dir, "", scope.Identity{})
	if err != nil {
		return fail(err)
	}
	e.Stderr = stderr
	if r.HeldBack = e.HeldBack; r.HeldBack != "" {
		fmt.Fprintln(stderr, "boxer: warning:", r.HeldBack)
	}
	tasks := strings.FieldsFunc(names, func(c rune) bool { return c == ',' || c == ' ' })
	if len(tasks) == 0 {
		tasks = []string{"test"}
		if _, ok := e.Cfg.Tasks["verify"]; ok {
			tasks = []string{"verify"}
		}
	}
	for _, n := range tasks {
		if _, err := task(e, n); err != nil {
			return fail(err)
		}
	}
	image, _ := e.Image()
	r.Backend, r.Image = e.VM.Name(), image
	defer func() {
		_ = e.Down()
		_ = box.RemoveVolumes(e.Scope.Key)
	}()
	if _, err := e.Ensure(true, false); err != nil {
		var intr *vm.Interrupted
		if errors.As(err, &intr) {
			return intr.Signal
		}
		return fail(err)
	}
	if c, ok := e.VM.(vm.Committer); ok {
		r.ImageID = c.ImageID(image)
	}
	r.Result = "pass"
	for _, n := range tasks {
		t, _ := task(e, n)
		fmt.Fprintf(stderr, "boxer: verify: %s: %s\n", n, t.Cmd)
		timeout, _ := time.ParseDuration(t.Timeout)
		started := time.Now()
		code, err := e.Run(taskArgv(t), box.RunOpts{Stdin: strings.NewReader(""), Stdout: stdout, Stderr: stderr, Timeout: timeout, Task: n})
		select {
		case sig := <-sigs:
			return sig
		default:
		}
		if err != nil {
			r.Result = "error"
			return fail(err)
		}
		// A runner that exits 0 with failures in its report has not passed.
		code = e.WithTestResults(t, "", true, started, code, stderr)
		run := verifiedRun{Name: n, Command: t.Cmd, Exit: code, Seconds: time.Since(started).Round(time.Millisecond).Seconds()}
		if rec, ok := box.ReadRunRecord(e.Scope.Key); ok {
			run.Tests = rec.Tests
		}
		r.Tasks = append(r.Tasks, run)
		if code != 0 {
			r.Result = "fail"
		}
	}
	return nil
}

// withoutPrograms is the environment in which git runs none of the filters and merge drivers that the
// repository's own configuration names, and their names. A checkout or a merge would run them on this
// machine, and a sandbox can write that file. The person's own, such as a global git-lfs, still run.
func withoutPrograms(wt string) (env, names []string) {
	out, _ := scope.GitCommand(wt, "config", "--show-scope", "--name-only", "-z", "--get-regexp", `^(filter\..*\.(smudge|clean|process|required)|merge\..*\.driver)$`).Output()
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	f := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(f); i += 2 {
		key, val := f[i+1], ""
		if f[i] != "local" && f[i] != "worktree" {
			continue
		}
		switch {
		case strings.HasPrefix(key, "merge."):
			val = "git merge-file --marker-size=%L %A %O %B" // what git does without a driver
		case strings.HasSuffix(key, ".required"):
			val = "false"
		}
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n, key), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, val))
		n++
		names = append(names, key)
	}
	if len(env) > 0 {
		env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", n))
	}
	return env, names
}

// discard removes a verify worktree. Nothing in it is anyone's work: it was made from a commit.
func discard(wt, dir string) {
	_ = scope.GitCommand(wt, "worktree", "remove", "--force", "--force", dir).Run()
	_ = os.RemoveAll(dir)
	_ = scope.GitCommand(wt, "worktree", "prune").Run()
}

// discardVerified removes the worktrees of this repository's verify processes that were killed. Their
// sandboxes go with the next gc, as any whose worktree is gone.
func discardVerified(base, wt string) {
	ents, _ := os.ReadDir(base)
	for _, ent := range ents {
		pid, _, _ := strings.Cut(ent.Name(), "-")
		n, err := strconv.Atoi(pid)
		if err != nil || !errors.Is(syscall.Kill(n, 0), syscall.ESRCH) {
			continue
		}
		dir := filepath.Join(base, ent.Name())
		a, errA := scope.Detect(dir)
		b, errB := scope.Detect(wt)
		if errA == nil && errB == nil && a.Toplevel == dir && a.CommonDir == b.CommonDir {
			discard(wt, dir)
		}
	}
}

// save keeps the receipt, by commit.
func (r *receipt) save(stderr io.Writer) {
	name := r.Commit[:12]
	if r.With != nil {
		name += "-with-" + r.With.Commit[:12]
	}
	r.Path = filepath.Join(box.StateDir(), "receipts", name+".json")
	b, err := json.MarshalIndent(r, "", "  ")
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(r.Path), 0o755); err == nil {
			err = os.WriteFile(r.Path, append(b, '\n'), 0o600)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "boxer: warning: the receipt was not saved: %v\n", err)
	}
}

// what says what was verified, in words.
func (r receipt) what(code string) string {
	s := "commit " + code + r.Commit[:12] + code
	if r.With != nil {
		s += " merged with " + code + r.With.Ref + code + " (" + code + r.With.Commit[:12] + code + ")"
	}
	return s
}

func (r receipt) verdict() string {
	return map[string]string{"pass": "passed", "fail": "failed", "conflict": "does not merge", "error": "could not be verified"}[r.Result]
}

func (t verifiedRun) outcome() string {
	s := "passed"
	if t.Exit != 0 {
		s = "failed, exit " + strconv.Itoa(t.Exit)
	}
	if t.Tests != nil {
		s += fmt.Sprintf(" (%d tests, %d failed, %d skipped)", t.Tests.Tests, t.Tests.Failures+t.Tests.Errors, t.Tests.Skipped)
	}
	return s
}

func (r receipt) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "boxer: %s %s\n", r.what(""), r.verdict())
	for _, t := range r.Tasks {
		fmt.Fprintf(&b, "  %-10s %s in %.1fs\n", t.Name, t.outcome(), t.Seconds)
	}
	for _, f := range r.Conflict {
		fmt.Fprintf(&b, "  conflict   %s\n", f)
	}
	if r.Error != "" {
		fmt.Fprintln(&b, r.Error)
	}
	fmt.Fprintf(&b, "  receipt    %s\n", r.Path)
	return b.String()
}

func (r receipt) markdown() string {
	var b strings.Builder
	w := r.what("`")
	fmt.Fprintf(&b, "**boxer verify: %s%s %s**\n\n", strings.ToUpper(w[:1]), w[1:], r.verdict())
	if len(r.Tasks) > 0 {
		b.WriteString("| Task | Command | Result | Time |\n| --- | --- | --- | --- |\n")
		cell := strings.NewReplacer("|", "\\|", "\n", " ", "`", "'")
		for _, t := range r.Tasks {
			fmt.Fprintf(&b, "| %s | `%s` | %s | %.1f s |\n", t.Name, cell.Replace(t.Command), t.outcome(), t.Seconds)
		}
		b.WriteString("\n")
	}
	for _, f := range r.Conflict {
		fmt.Fprintf(&b, "- conflict in `%s`\n", f)
	}
	if r.Error != "" {
		fmt.Fprintf(&b, "```\n%s\n```\n", strings.ReplaceAll(r.Error, "```", "'''"))
	}
	if r.Backend != "" {
		fmt.Fprintf(&b, "Run on a clean checkout, in a new %s sandbox from `%s`, by boxer %s. Reported by the machine that ran it, and not signed.\n", r.Backend, r.Image, r.Boxer)
	}
	return b.String()
}
