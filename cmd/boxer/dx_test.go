package main

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// ls says what a person needs in order to act: the backend, the branch, whether the worktree is
// dirty or gone, and where it serves — and says it as JSON for a program.
func TestLsReportsWorktreeState(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"network = { ports = [\"auto:3000\"] }\n")
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	if err := os.WriteFile(filepath.Join(dir, "scratch.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if code, out := call(t, &rows, "ls", "--json"); code != 0 || len(rows) != 1 {
		t.Fatalf("%d %s", code, out)
	}
	r := rows[0]
	g, _ := r["git"].(map[string]any)
	if r["backend"] != "smolvm" || g == nil || g["exists"] != true || g["dirty"] != true || g["branch"] == "" {
		t.Fatalf("ls row: %v", r)
	}
	if p, _ := r["ports"].(map[string]any); p["3000"] == nil {
		t.Fatalf("forwarded ports: %v", r)
	}
	// The text form is a table an agent can read, with no colour codes in it.
	_, out := call(t, nil, "ls")
	if !strings.Contains(out, "dirty(") || !strings.Contains(out, "smolvm") || strings.Contains(out, "\x1b[") {
		t.Fatalf("text ls:\n%s", out)
	}
	// BOXER_OUTPUT=json is --json for a caller that cannot add a flag.
	t.Setenv("BOXER_OUTPUT", "json")
	if code, _ := call(t, &rows, "ls"); code != 0 || len(rows) != 1 {
		t.Fatalf("BOXER_OUTPUT=json: %d", code)
	}
}

// A backend that cannot list is one boxer line with the command that starts it, not the runtime's
// own message, which on podman runs to two lines.
func TestLsSaysABackendIsNotAnsweringOnOneLine(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"backend = \"podman\"\n")
	bin := t.TempDir()
	podman := "#!/bin/sh\necho 'Cannot connect to Podman. Please verify your connection to the Linux system.' >&2\n" +
		"echo 'Error: unable to connect to Podman socket: connection refused' >&2\nexit 125\n"
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(podman), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, errb bytes.Buffer
	if code := run([]string{"ls"}, strings.NewReader(""), &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	lines := strings.Split(strings.TrimSpace(errb.String()), "\n")
	if !strings.HasPrefix(lines[0], "boxer: podman is not answering: ") || !strings.Contains(lines[0], "Error: unable") ||
		strings.Count(errb.String(), "boxer: ") != 1 || !strings.Contains(errb.String(), "BACKEND_UNAVAILABLE") || !strings.Contains(errb.String(), "fix: ") {
		t.Fatalf("want one boxer refusal with the runtime's message on one line, a cause and a fix:\n%s", errb.String())
	}
	// doctor called an installed runtime that does not answer MISSING.
	out.Reset()
	run([]string{"doctor"}, strings.NewReader(""), &out, &errb)
	if !strings.Contains(out.String(), "runtime:   NOT ANSWERING — ") || strings.Contains(out.String(), "MISSING") {
		t.Fatalf("doctor:\n%s", out.String())
	}
}

// gc, gc --dry-run, watch, url, stop and rm with the backend down print boxer's refusal, with its
// cause and fix, once: gc, url and watch printed the runtime's raw line, and stop and rm printed
// the error twice. ls --json leaves stdout empty, as every failure does, rather than print [].
func TestABackendThatIsDownIsSaidOnce(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	vmtest.FailVerb(t, "machine status", "daemon not reachable")
	vmtest.FailVerb(t, "machine ls", "daemon not reachable")
	// url --all printed the runtime's raw error, and a bare stop the refusal and then its usage.
	for _, args := range [][]string{{"gc"}, {"gc", "--dry-run"}, {"watch"}, {"url"}, {"url", "--all"}, {"stop"}, {"stop", "swift-crab"}, {"rm", "swift-crab"}, {"stop", "--all"}} {
		var out, errb bytes.Buffer
		code := run(args, strings.NewReader(""), &out, &errb)
		if code != 1 || strings.Count(errb.String(), "BACKEND_UNAVAILABLE") != 1 || strings.Count(errb.String(), "daemon not reachable") != 1 ||
			strings.Contains(errb.String(), "needs to know which") {
			t.Errorf("%v: exit %d, want boxer's refusal once:\n%s", args, code, errb.String())
		}
	}
	// url has no JSON form, and --all took --json silently.
	if code, out := call(t, nil, "url", "--all", "--json"); code != 2 || strings.Contains(out, "daemon") {
		t.Errorf("url --all --json: %d %s", code, out)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"ls", "--json"}, strings.NewReader(""), &out, &errb); code != 1 || out.Len() != 0 {
		t.Fatalf("ls --json with the backend down: exit %d, stdout %q", code, out.String())
	}
}

// stop and rm act on what they are told, by name, by filter, or on everything; an agent that
// names nothing is told how to rather than asked.
func TestStopAndRm(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	var st map[string]any
	call(t, &st, "status", "--json")
	key, slug := st["scope"].(string), st["name"].(string)

	if code, out := call(t, nil, "rm"); code != 2 || !strings.Contains(out, "fix: boxer ls --json") {
		t.Fatalf("rm with nothing named, not a person: %d %s", code, out)
	}
	if code, out := call(t, nil, "rm", "no-such-sandbox"); code != 1 || !strings.Contains(out, "no boxer sandbox named") {
		t.Fatalf("unknown name: %d %s", code, out)
	}
	if code, out := call(t, nil, "stop", slug); code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("stop by slug: %d %s", code, out)
	}
	if code, _ := call(t, &st, "status", "--json"); code != exitStopped {
		t.Fatalf("after stop: %d %v", code, st)
	}
	var rows []map[string]any
	if code, _ := call(t, &rows, "rm", "--stopped", "-y", "--json"); code != 0 || len(rows) != 1 || rows[0]["scope"] != key {
		t.Fatalf("rm --stopped: %d %v", code, rows)
	}
	if code, _ := call(t, &st, "status", "--json"); code != exitAbsent {
		t.Fatalf("after rm: %d", code)
	}
}

// --gone removes sandboxes whose worktree has been deleted, and nothing else.
func TestRmGone(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	var rows []map[string]any
	if code, _ := call(t, &rows, "rm", "--gone", "-y", "--json"); code != 0 || len(rows) != 0 {
		t.Fatalf("a live worktree is not gone: %v", rows)
	}
	t.Chdir(t.TempDir())
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, &rows, "rm", "--gone", "-y", "--json"); code != 0 || len(rows) != 1 {
		t.Fatalf("rm --gone: %d %v", code, rows)
	}
}

// The interactive picker: a person chooses by number, and choosing is the confirmation.
func TestRmInteractivePicker(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	t.Setenv("BOXER_OUTPUT", "human")
	var out, errb bytes.Buffer
	if code := run([]string{"rm", "-i"}, strings.NewReader("1\n"), &out, &errb); code != 0 {
		t.Fatalf("%d %s %s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "rm which?") || !strings.Contains(out.String(), "removed") {
		t.Fatalf("picker:\n%s", out.String())
	}
	t.Setenv("BOXER_OUTPUT", "json")
	var st map[string]any
	if code, _ := call(t, &st, "status"); code != exitAbsent {
		t.Fatalf("the chosen sandbox must be gone: %d", code)
	}
}

// url prints where the server is; with no sandbox or no forward, it says what to do.
func TestURL(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"network = { ports = [\"auto:3000\"] }\n")
	if code, out := call(t, nil, "url"); code != 4 || !strings.Contains(out, "fix: boxer up") {
		t.Fatalf("no sandbox: %d %s", code, out)
	}
	call(t, nil, "up")
	if code, out := call(t, nil, "url"); code != 0 || !strings.HasPrefix(out, "http://127.0.0.1:") {
		t.Fatalf("url: %d %s", code, out)
	}
	if code, out := call(t, nil, "url", "9999"); code != 1 || !strings.Contains(out, "forwarded: 3000") {
		t.Fatalf("an unforwarded port: %d %s", code, out)
	}
}

// A forward bound to [::1] is reported there by url, url --all and status: they printed
// 127.0.0.1, where nothing answers.
func TestURLUsesTheForwardsOwnAddress(t *testing.T) {
	c, _ := vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"[network]\nports = [\"[::1]:18090:8090\"]\n")
	e, err := box.Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	// Made directly: smolvm itself refuses an address in a forward, which the container backends
	// take.
	if err := c.Create(vm.CreateSpec{Name: e.Scope.Key, Image: "alpine", Labels: map[string]string{
		vm.LabelPrefix + "scope": e.Scope.Key, vm.LabelPrefix + "root": dir,
		vm.LabelPrefix + "port.8090": "18090", vm.LabelPrefix + "addr.8090": "::1"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(e.Scope.Key); err != nil {
		t.Fatal(err)
	}
	want := "http://[::1]:18090"
	for _, args := range [][]string{{"url"}, {"url", "--all"}, {"status"}} {
		if code, out := call(t, nil, args...); code != 0 || !strings.Contains(out, want) || strings.Contains(out, "127.0.0.1") {
			t.Errorf("%v: %d %s, want %s", args, code, out, want)
		}
	}
}

func TestCompletion(t *testing.T) {
	for _, sh := range []string{"bash", "zsh", "fish"} {
		if code, out := call(t, nil, "completion", sh); code != 0 || !strings.Contains(out, "backends") || !strings.Contains(out, "integrations") {
			t.Fatalf("%s: %d %s", sh, code, out)
		}
	}
	if code, _ := call(t, nil, "completion", "tcsh"); code != 2 {
		t.Fatal("an unknown shell is a usage error")
	}
}

// backends reports the configured one as installed and answering; a probe of the fake cannot run
// a real guest, so it is exercised by the smoke suite instead.
func TestBackends(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	var rows []map[string]any
	if code, out := call(t, &rows, "backends", "smolvm", "--json"); code != 0 || len(rows) != 1 {
		t.Fatalf("%d %s", code, out)
	}
	if rows[0]["installed"] != true || rows[0]["reachable"] != true || rows[0]["configured"] != true {
		t.Fatalf("%v", rows[0])
	}
	if code, _ := call(t, nil, "backends", "nosuch"); code != 2 {
		t.Fatal("an unknown backend is a usage error")
	}
}

// integrations asks the installer which files it writes and checks them, so an install makes the
// row read installed and nothing else has to know the file list.
func TestIntegrationsReflectsInstall(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	row := func() map[string]any {
		var rows []map[string]any
		if code, out := call(t, &rows, "integrations", "--json"); code != 0 {
			t.Fatalf("%d %s", code, out)
		}
		for _, r := range rows {
			if r["name"] == "claude-code" {
				return r
			}
		}
		t.Fatal("no claude-code row")
		return nil
	}
	if r := row(); r["project"] != "no" {
		t.Fatalf("before install: %v", r)
	}
	if code, out := call(t, nil, "install", "claude-code"); code != 0 {
		t.Fatal(out)
	}
	if r := row(); r["project"] != "installed" || r["skill"] != "yes" {
		t.Fatalf("after install: %v", r)
	}
	_ = exec.Command("git", "-C", dir, "status").Run()
	if code, _ := call(t, nil, "integrations", "add", "nosuch"); code != 2 {
		t.Fatal("an unknown integration is a usage error")
	}
}

// integrations only reads. Its user-level check used to dry-run the installer with HOME moved, so
// with CLAUDE_CONFIG_DIR, CODEX_HOME or COPILOT_HOME set it wrote boxer's hooks into the real files
// and still said `user: no`.
func TestIntegrationsWritesNothing(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	t.Setenv("HOME", t.TempDir())
	homes := map[string]string{}
	for _, env := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "COPILOT_HOME"} {
		homes[env] = t.TempDir()
		t.Setenv(env, homes[env])
	}
	settings := filepath.Join(homes["CLAUDE_CONFIG_DIR"], "settings.json")
	os.WriteFile(settings, []byte("{}\n"), 0o644)
	rows := func() map[string]map[string]any {
		var list []map[string]any
		if code, out := call(t, &list, "integrations", "--json"); code != 0 {
			t.Fatalf("%d %s", code, out)
		}
		byName := map[string]map[string]any{}
		for _, r := range list {
			byName[r["name"].(string)] = r
		}
		return byName
	}
	before := filesUnder(t, dir, homes)
	r := rows()
	if after := filesUnder(t, dir, homes); after != before {
		t.Fatalf("integrations wrote:\n%s", after)
	}
	if r["claude-code"]["user"] != "no" || r["codex"]["user"] != "no" || r["copilot"]["user"] != "no" {
		t.Fatalf("before install: %v %v %v", r["claude-code"], r["codex"], r["copilot"])
	}
	for _, args := range [][]string{{"install", "claude-code", "--user"}, {"install", "grok"}} {
		if code, out := call(t, nil, args...); code != 0 {
			t.Fatal(out)
		}
	}
	r = rows()
	if r["claude-code"]["user"] != "installed" {
		t.Fatalf("after install --user: %v", r["claude-code"])
	}
	// grok's files are shared with others, which do not count as installed because of them.
	for _, h := range []string{"claude-code", "codex", "kimi", "dsh"} {
		if r[h]["project"] != "no" {
			t.Errorf("%s after install grok: %v", h, r[h]["project"])
		}
	}
	if r["grok"]["project"] != "installed" {
		t.Errorf("grok: %v", r["grok"])
	}
	// The skill column is the skill each harness reads: grok's .agents/skills is codex's too, and
	// not Claude Code's; Copilot's lives under COPILOT_HOME. It was one answer for every row.
	if r["codex"]["skill"] != "yes" || r["claude-code"]["skill"] != "no" || r["copilot"]["skill"] != "no" || r["pi"]["skill"] != "n/a" {
		t.Errorf("skill after install grok: codex %v, claude-code %v, copilot %v, pi %v", r["codex"]["skill"], r["claude-code"]["skill"], r["copilot"]["skill"], r["pi"]["skill"])
	}
	if code, out := call(t, nil, "install", "copilot", "--user"); code != 0 {
		t.Fatal(out)
	}
	if r = rows(); r["copilot"]["skill"] != "yes" {
		t.Errorf("copilot after install --user: %v", r["copilot"]["skill"])
	}
}

// filesUnder is every file under the given directories with its bytes.
func filesUnder(t *testing.T, dir string, more map[string]string) string {
	t.Helper()
	var b strings.Builder
	roots := []string{dir}
	for _, d := range more {
		roots = append(roots, d)
	}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				c, _ := os.ReadFile(p)
				b.WriteString(p + "\n" + string(c) + "\n")
			}
			return err
		})
	}
	return b.String()
}

// In a linked worktree the row is about this worktree, where `boxer install` wrote; and the git
// hook row follows core.hooksPath.
func TestIntegrationsReadsThisWorktree(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	t.Setenv("HOME", t.TempDir())
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", dir, "worktree", "add", "-q", wt, "-b", "wt").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	hooks := filepath.Join(dir, "myhooks")
	os.MkdirAll(hooks, 0o755)
	_ = exec.Command("git", "-C", dir, "config", "core.hooksPath", hooks).Run()
	t.Chdir(wt)
	for _, args := range [][]string{{"install", "claude-code"}, {"install", "git"}} {
		if code, out := call(t, nil, args...); code != 0 {
			t.Fatal(out)
		}
	}
	var rows []map[string]any
	if code, out := call(t, &rows, "integrations", "--json"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	for _, r := range rows {
		if (r["name"] == "claude-code" || r["name"] == "git-hook") && r["project"] != "installed" {
			t.Errorf("%s: %v", r["name"], r)
		}
	}
}

// The standard library stops at the first positional, which made `boxer backends docker --probe`
// ignore --probe. Flags must be honoured wherever they are.
func TestParseAnywhere(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	probe := fs.Bool("probe", false, "")
	yes := fs.Bool("y", false, "")
	pos, err := parseAnywhere(fs, []string{"docker", "--probe", "extra", "-y"})
	if err != nil || !*probe || !*yes || strings.Join(pos, ",") != "docker,extra" {
		t.Fatalf("pos %v probe %v yes %v err %v", pos, *probe, *yes, err)
	}
}

// fakeBin puts a script named name on PATH that records its arguments and prints out.
func fakeBin(t *testing.T, name, out string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, name+".args")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\nprintf '%s' '" + out + "'\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// The skill and the plugin go through the ecosystem's own installers, with boxer's source.
func TestIntegrationsAddUsesNpx(t *testing.T) {
	log := fakeBin(t, "npx", "")
	if code, out := call(t, nil, "integrations", "add", "skill", "--agent", "claude-code", "--user"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := call(t, nil, "integrations", "add", "plugin", "--agent", "cursor"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	b, _ := os.ReadFile(log)
	got := string(b)
	for _, want := range []string{"skills add BarakChamo/boxer --skill boxer -y -a claude-code -g", "plugins add BarakChamo/boxer -y -t cursor -s project"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// Branch, distance from upstream, detached HEAD and the pull request, read the way ls reads them.
func TestWorktreeGit(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if b, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, b)
		}
	}
	git("init", "-q", "-b", "main")
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "a")
	g := worktreeGit(dir, false)
	if !g.Exists || g.Branch != "main" || g.Dirty || g.summary() != "clean" || g.branchLabel() != "main" {
		t.Fatalf("%+v", g)
	}
	fakeBin(t, "gh", `{"number":42,"state":"OPEN","url":"https://example/pull/42"}`)
	if g := worktreeGit(dir, true); g.PR == nil || g.PR.Number != 42 || g.branchLabel() != "main #42" {
		t.Fatalf("pr: %+v", g)
	}
	git("checkout", "-q", "--detach")
	if g := worktreeGit(dir, true); !g.Detached || g.PR != nil || g.branchLabel() != "(detached)" {
		t.Fatalf("detached: %+v", g)
	}
	if g := worktreeGit(filepath.Join(dir, "gone"), false); g.Exists || g.summary() != "gone" {
		t.Fatalf("gone: %+v", g)
	}
}

// The misconfiguration that cost the most time here: a podman machine on libkrun cannot mount.
func TestKnownProblemsNamesLibkrun(t *testing.T) {
	fakeBin(t, "podman", "podman-machine-default true")
	p := knownProblems("podman")
	if len(p) != 1 || !strings.Contains(p[0], "libkrun") || !strings.Contains(p[0], "CONTAINERS_MACHINE_PROVIDER=applehv") {
		t.Fatalf("%v", p)
	}
}

// A person removing several sandboxes is asked once; no is no.
func TestRmConfirmsForAPerson(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	call(t, nil, "up")
	t.Setenv("BOXER_OUTPUT", "human")
	var out, errb bytes.Buffer
	if code := run([]string{"rm", "--all"}, strings.NewReader("n\n"), &out, &errb); code != 1 || !strings.Contains(out.String(), "[y/N]") {
		t.Fatalf("declined: %d %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"rm", "--all", "-y"}, strings.NewReader(""), &out, &errb); code != 0 || !strings.Contains(out.String(), "removed") {
		t.Fatalf("-y: %d %s %s", code, out.String(), errb.String())
	}
}

// The text forms, for a person and for an agent.
func TestBackendsAndIntegrationsText(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	t.Setenv("BOXER_OUTPUT", "human")
	t.Setenv("NO_COLOR", "1")
	if code, out := call(t, nil, "backends", "smolvm"); code != 0 || !strings.Contains(out, "smolvm *") || !strings.Contains(out, "boxer backends --probe") {
		t.Fatalf("backends: %d %s", code, out)
	}
	t.Setenv("BOXER_OUTPUT", "text")
	if code, out := call(t, nil, "integrations"); code != 0 || !strings.Contains(out, "INTEGRATION") || !strings.Contains(out, "portless") {
		t.Fatalf("integrations: %d %s", code, out)
	}
}

// A probe that cannot run says why, as a failed probe rather than a crash; the fake cannot run a
// guest, which makes it the failure case. The success case is the smoke suite's.
func TestProbeReportsFailure(t *testing.T) {
	vmtest.Install(t)
	// The fake runs guest commands in this process's directory, so the probe's write would land in
	// the package source tree — it did, once, as cmd/boxer/probe.txt.
	t.Chdir(t.TempDir())
	p := runProbe("smolvm")
	if p == nil || p.OK || p.Error == "" {
		t.Fatalf("%+v", p)
	}
}

func TestDXHelpers(t *testing.T) {
	if plural(1, "sandbox", "sandboxes") != "1 sandbox" || plural(3, "sandbox", "sandboxes") != "3 sandboxes" {
		t.Fatal("plural")
	}
	if v := versionNumber("container CLI version 1.4.1 (build: release, commit: 9a8917c)"); v != "1.4.1" {
		t.Fatalf("version %q", v)
	}
	if v := versionNumber("no digits here\nsecond"); v != "no digits here" {
		t.Fatalf("fallback %q", v)
	}
	home, _ := os.UserHomeDir()
	if got := shortPath(filepath.Join(home, "src", "x")); got != "~/src/x" {
		t.Fatalf("shortPath %q", got)
	}
	if shortPath("/elsewhere") != "/elsewhere" || firstNonBlank("", "b") != "b" || firstSorted(map[string]string{"b": "2", "a": "1"}) != "1" {
		t.Fatal("helpers")
	}
	if firstErr(nil, os.ErrNotExist) != os.ErrNotExist {
		t.Fatal("firstErr")
	}
	if got := lastLines("a\nb\nc\n", 2); got != "b / c" {
		t.Fatalf("lastLines %q", got)
	}
	if got := lastLines("only", 3); got != "only" {
		t.Fatalf("lastLines short %q", got)
	}
}

// A probe tests the backend it names, whatever BOXER_BACKEND says, and puts the variable back.
func TestProbeIgnoresTheBackendVariable(t *testing.T) {
	vmtest.Install(t)
	t.Chdir(t.TempDir())
	t.Setenv("BOXER_BACKEND", "dcoker")
	p := runProbe("smolvm")
	if p == nil || strings.Contains(p.Error, "dcoker") {
		t.Fatalf("the probe ran on BOXER_BACKEND's backend: %+v", p)
	}
	if os.Getenv("BOXER_BACKEND") != "dcoker" {
		t.Fatal("the variable must be restored")
	}
}

// What a person is asked, an agent is refused: rm with a filter needs -y outside a terminal.
func TestRmWithAFilterNeedsYesFromAnAgent(t *testing.T) {
	client, _ := vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	if code, out := call(t, nil, "rm", "--all"); code != 2 || !strings.Contains(out, "-y") {
		t.Fatalf("%d %s", code, out)
	}
	if ms, _ := client.List(); len(ms) != 1 {
		t.Fatal("nothing may be removed without -y")
	}
}

// `boxer url` on a sandbox made before boxer.toml asked for ports told the reader to add ports that
// were already there; it says to recreate.
func TestURLOfASandboxThatPredatesItsPorts(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	if err := os.WriteFile(filepath.Join(dir, "boxer.toml"), []byte(vmtest.NoWorktreeCheck+"[network]\nports = [\"auto:3000\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := call(t, nil, "url")
	if code != 1 || !strings.Contains(out, "created before network.ports") || strings.Contains(out, "add network.ports") {
		t.Fatalf("%d %s", code, out)
	}
}
