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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/sh"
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

	// Compared is the ref whose settings the commit's were compared with, and Changed what differs: a
	// branch can make its check easier.
	Compared *verifiedWith    `json:"compared_with,omitempty"`
	Changed  []changedSetting `json:"changed_settings,omitempty"`
}

type verifiedWith struct {
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
}

// changedSetting is a setting that decides what verify runs, or in what. Here and There are empty where
// it is not set, and both are for an environment, whose values may be the person's own.
type changedSetting struct {
	Name  string `json:"name"`
	Here  string `json:"here,omitempty"`
	There string `json:"there,omitempty"`

	hidden bool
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
	dir := ""
	fail := func(err error) os.Signal {
		var be *box.Error
		if errors.As(err, &be) { // the worktree it names is gone when this is read
			named := *be
			named.Scope = scope.Scope{Root: wt}
			if be.Cause == "UNTRUSTED_CONFIG" {
				named.Fix = r.trustFix(wt, dir, names)
			}
			err = &named
		}
		r.Error = err.Error()
		if dir != "" {
			r.Error = strings.ReplaceAll(r.Error, dir+string(filepath.Separator), "")
		}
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
	if err := os.MkdirAll(base, 0o755); err != nil {
		return fail(err)
	}
	// An approval is kept by the worktree's real path, which is not this one under a link such as /tmp.
	if real, err := filepath.EvalSymlinks(base); err == nil {
		base = real
	}
	discardVerified(base, wt)
	// Named for the process, so that one that was killed is told from one at work.
	dir = filepath.Join(base, strconv.Itoa(os.Getpid())+"-"+at[:12])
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
	e.Cfg.Snapshots = false // not through the environment, which would change what the person approved
	if r.HeldBack = e.HeldBack; r.HeldBack != "" {
		fmt.Fprintf(stderr, "boxer: warning: %s\nboxer: fix: %s\n", r.HeldBack, r.trustFix(wt, dir, names))
	}
	tasks := strings.FieldsFunc(names, func(c rune) bool { return c == ',' || c == ' ' })
	if len(tasks) == 0 {
		tasks = []string{defaultTask(e.Cfg)}
	}
	for _, n := range tasks {
		if _, err := task(e, n); err != nil {
			return fail(err)
		}
	}
	r.compare(wt, dir, e.Git.RepoRoot(), tasks, names == "", git, stderr)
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
	r.ImageID = e.ImageID()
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

// defaultTask is the task verify runs when none is named.
func defaultTask(c config.Config) string {
	if _, ok := c.Tasks["verify"]; ok {
		return "verify"
	}
	return "test"
}

// compare says which settings that shape the check are not those of the ref it is verified against. Both
// sides are what the files say, so a setting held back here is not also called changed.
func (r *receipt) compare(wt, dir, repo string, tasks []string, byDefault bool, git func(...string) (string, error), stderr io.Writer) {
	at := r.With
	if at == nil {
		name, commit := box.DefaultBranch(wt)
		if commit == "" {
			return
		}
		at = &verifiedWith{Ref: name, Commit: commit}
	}
	there, err := config.LoadCommitted(dir, func(rel string) ([]byte, error) {
		out, err := git("cat-file", "blob", at.Commit+":"+rel)
		if err != nil {
			return nil, os.ErrNotExist
		}
		return []byte(out), nil
	})
	var here config.Config
	if err == nil {
		here, err = config.LoadWithoutHostEnv(dir, repo)
	}
	if err != nil {
		fmt.Fprintf(stderr, "boxer: warning: the settings of this check were not compared with those of %s: %v\n", at.Ref, err)
		return
	}
	r.Compared = at
	// A branch that drops the verify task is checked by its test task instead.
	if n := defaultTask(there); byDefault && !slices.Contains(tasks, n) && n == "verify" {
		tasks = append(slices.Clone(tasks), n)
	}
	was := checkSettings(there, tasks)
	for i, s := range checkSettings(here, tasks) {
		if s.Here == was[i].Here {
			continue
		}
		s.There = was[i].Here
		if s.hidden {
			s.Here, s.There = "", ""
		}
		r.Changed = append(r.Changed, s)
		fmt.Fprintf(stderr, "boxer: warning: this check is not the one %s has: %s\n", at.Ref, s.words(at.Ref))
	}
}

// checkSettings are the settings that decide what verify runs and in what, in one order for every
// configuration.
func checkSettings(c config.Config, tasks []string) (s []changedSetting) {
	add := func(name string, v any) {
		text := fmt.Sprintf("%q", v)
		if t, ok := v.(string); ok {
			text = t
		} else if text == "[]" {
			text = ""
		}
		_, env := v.(map[string]string)
		s = append(s, changedSetting{Name: name, Here: text, hidden: env})
	}
	for _, n := range tasks {
		t := c.Tasks[n]
		add("tasks."+n, t.Cmd)
		add("tasks."+n+".junit", t.JUnit)
		add("tasks."+n+".timeout", t.Timeout)
		add("tasks."+n+".env", t.Env)
	}
	add("setup", c.Setup)
	add("setup_inputs", c.SetupInputs)
	add("image", c.Image)
	add("image_setup", c.ImageSetup)
	add("build", c.Build)
	add("smolfile", c.Smolfile)
	add("start", c.Start)
	add("user", c.User)
	add("env", c.Env)
	return s
}

// words says how the setting differs. The values are the branch's to write, so nothing in them reaches a
// terminal or a comment as anything but text.
func (s changedSetting) words(ref string) string {
	if s.Here == "" && s.There == "" {
		return s.Name + " differs"
	}
	code := func(v string) string {
		if v == "" {
			return "not set"
		}
		return "`" + strings.Map(func(c rune) rune {
			switch {
			case c == '`':
				return '\''
			case !unicode.IsPrint(c):
				return ' '
			}
			return c
		}, v) + "`"
	}
	return fmt.Sprintf("%s is %s here, and %s in %s", s.Name, code(s.Here), code(s.There), ref)
}

// trustFix is the line that approves the configuration of the commit in dir, which is gone when a person
// reads it. The approval of the caller's worktree counts when its settings are the same. Otherwise the
// person needs a worktree that has them.
func (r *receipt) trustFix(wt, dir, names string) string {
	again := "boxer verify "
	if r.With != nil {
		again += "--with " + r.With.Commit[:12] + " "
	}
	if names != "" {
		again += "--task " + sh.Quote(names) + " "
	}
	again += r.Commit[:12]
	const ask, agent = "ask the person running boxer to run: ", " (an agent cannot approve the configuration)"
	_, repo := cwdRoot()
	a, errA := box.CheckTrust(wt, repo)
	b, errB := box.CheckTrust(dir, repo)
	if errA == nil && errB == nil && a.Config.HostDigest() == b.Config.HostDigest() {
		return ask + "cd " + sh.Quote(wt) + " && boxer trust && " + again + agent
	}
	at, _ := scope.GitCommand(dir, "rev-parse", "HEAD").Output()
	commit := strings.TrimSpace(string(at))
	to := sh.Quote(filepath.Clean(wt) + "-" + commit[:min(12, len(commit))])
	return ask + "git -C " + sh.Quote(wt) + " worktree add --detach " + to + " " + commit + " && cd " + to + " && boxer trust && " + again + agent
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

// save keeps the receipt, by commit. An error says nothing about the commit, so it does not replace a
// receipt that does.
func (r *receipt) save(stderr io.Writer) {
	name := r.Commit[:12]
	if r.With != nil {
		name += "-with-" + r.With.Commit[:12]
	}
	r.Path = filepath.Join(box.StateDir(), "receipts", name+".json")
	if r.Result == "error" {
		var had receipt
		if b, err := os.ReadFile(r.Path); err == nil && json.Unmarshal(b, &had) == nil && had.Result != "error" && had.verdict() != "" {
			fmt.Fprintf(stderr, "boxer: kept the earlier receipt, which says the commit %s: %s\n", had.verdict(), r.Path)
			r.Path = ""
			return
		}
	}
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
	for _, s := range r.Changed {
		fmt.Fprintf(&b, "  changed    %s\n", s.words(r.Compared.Ref))
	}
	if r.Path != "" {
		fmt.Fprintf(&b, "  receipt    %s\n", r.Path)
	}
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
	if len(r.Changed) > 0 {
		fmt.Fprintf(&b, "**This check is not the one `%s` has:**\n\n", r.Compared.Ref)
		for _, s := range r.Changed {
			fmt.Fprintf(&b, "- %s\n", s.words("`"+r.Compared.Ref+"`"))
		}
		b.WriteString("\n")
	}
	if r.HeldBack != "" {
		fmt.Fprintf(&b, "Settings held back: %s\n\n", r.HeldBack)
	}
	if r.Backend != "" {
		fmt.Fprintf(&b, "Run on a clean checkout, in a new %s sandbox from `%s`, by boxer %s. Reported by the machine that ran it, and not signed.\n", r.Backend, r.Image, r.Boxer)
	}
	return b.String()
}
