package inside

import (
	"errors"
	"github.com/BarakChamo/boxer/internal/config"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// R-INT-4: a dropped exec transport during the harness install restarts the VM and retries once.
func TestInstallRetriesAfterDroppedTransport(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	os.WriteFile(filepath.Join(dir, "boxer.toml"), []byte("require_worktree = \"off\"\n"), 0o644)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e, err := box.Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = os.Stderr
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	vmtest.FailExecOnce(t, "touch /var/lib/boxer/harness-x")
	if err := install(e, "x", Harness{Bin: "true", Install: "true"}); err != nil {
		t.Fatalf("install must succeed after one dropped exec: %v", err)
	}
	b, _ := os.ReadFile(log)
	// marker check, recheck under the lock, the failed install, the stop+start, the retry: the
	// recheck is the double-checked lock that stops two sessions installing at once.
	if strings.Count(string(b), "harness-x") != 4 || !strings.Contains(string(b), "machine stop") {
		t.Fatalf("want marker check, lock recheck, failed install, stop+start, retried install:\n%s", b)
	}
}

func TestTableIsConsistent(t *testing.T) {
	for _, n := range Names() {
		h, ok := Harnesses[n]
		if !ok || h.Bin == "" || h.Install == "" || h.ConfigDir == "" {
			t.Fatalf("%s: incomplete row %+v", n, h)
		}
		if h.ACP != nil && h.ACP[0] == "" {
			t.Fatalf("%s: empty ACP argv", n)
		}
	}
	hosts := AllowHosts("")
	if hosts[0] != "registry.npmjs.org" || !slices.Contains(hosts, "deb.debian.org") || !slices.Contains(hosts, "api.anthropic.com") || !slices.Contains(hosts, "api.openai.com") {
		t.Fatalf("allow hosts: %v", hosts)
	}
}

func TestMountsOnlyExistingConfigDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, v := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CLI_HOME", "KIMI_CODE_HOME", "GROK_HOME"} {
		t.Setenv(v, "")
	}
	os.MkdirAll(filepath.Join(home, ".codex"), 0o755)
	custom := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", custom)
	m := Mounts("")
	want := []string{custom + ":" + custom, filepath.Join(home, ".codex") + ":" + filepath.Join(home, ".codex")}
	if strings.Join(m, ",") != strings.Join(want, ",") {
		t.Fatalf("mounts %v, want %v", m, want)
	}
	// A sandbox made for one harness holds that one's logins and reaches that one's API, by either
	// of its names.
	for _, name := range []string{"claude", "claude-code"} {
		if m := Mounts(name); len(m) != 1 || m[0] != want[0] {
			t.Fatalf("%s: mounts %v, want only %s", name, m, want[0])
		}
		if h := AllowHosts(name); !slices.Contains(h, "api.anthropic.com") || slices.Contains(h, "api.openai.com") {
			t.Fatalf("%s: allow hosts %v", name, h)
		}
	}
}

func TestGuestEnv(t *testing.T) {
	t.Setenv("HOME", "/Users/x")
	t.Setenv("CODEX_HOME", "/Users/x/codex-home")
	t.Setenv("OPENAI_API_KEY", "k")
	t.Setenv("OPENAI_BASE_URL", "")
	env, secrets, err := guestEnv(Harnesses["codex"], []string{"EXTRA=1"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	t.Cleanup(func() { _ = os.Unsetenv("EXTRA") })
	for _, want := range []string{"HOME=/Users/x", "CODEX_HOME=/Users/x/codex-home", `CODEX_CONFIG={"sandbox_mode":"danger-full-access"}`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in\n%s", want, joined)
		}
	}
	// The harness's keys go by name, never by value: a value in env is a value in the host's argv.
	if strings.Contains(joined, "OPENAI_API_KEY") {
		t.Fatalf("an API key must not be passed as KEY=value:\n%s", joined)
	}
	// An -e value goes by name too: it was a token on the runtime's command line.
	if strings.Contains(joined, "EXTRA") || !slices.Contains(secrets, "EXTRA=EXTRA") || os.Getenv("EXTRA") != "1" {
		t.Fatalf("-e EXTRA=1 must be passed by name: env %s secrets %v", joined, secrets)
	}
	if s := strings.Join(secrets, " "); !strings.Contains(s, "OPENAI_API_KEY=OPENAI_API_KEY") || !strings.Contains(s, "OPENAI_BASE_URL=OPENAI_BASE_URL") {
		t.Fatalf("the harness's keys are passed by name: %v", secrets)
	}
	if strings.Contains(joined, "ANTHROPIC") {
		t.Fatal("other harnesses' variables must not leak")
	}
	if a := Harnesses["codex"].Args; len(a) != 2 || a[0] != "-c" {
		t.Fatalf("codex shell args must turn its nested sandbox off: %v", a)
	}
	// An empty HOME would reach the guest and break every mounted config path, so it is refused.
	t.Setenv("HOME", "")
	if _, _, err := guestEnv(Harnesses["codex"], nil); err == nil {
		t.Fatal("an unresolvable home directory must be an error, not HOME=")
	}
}

func TestLoginHintOnlyWithoutCredentials(t *testing.T) {
	for _, k := range Harnesses["claude"].Creds {
		t.Setenv(k, "")
	}
	if loginHint(Harnesses["claude"], nil) == "" {
		t.Fatal("claude without any token must print the setup-token hint")
	}
	if loginHint(Harnesses["claude"], []string{"ANTHROPIC_API_KEY=k"}) != "" {
		t.Fatal("a key passed with -e silences the hint")
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "x")
	if loginHint(Harnesses["claude"], nil) != "" {
		t.Fatal("a token silences the hint")
	}
	if loginHint(Harnesses["codex"], nil) != "" {
		t.Fatal("codex's auth.json travels with the mount; no hint")
	}
}

// The harness marker probe must not read a dropped transport as "not installed": that reinstalls
// a harness that is already there, which is npm in the guest for minutes.
func TestHarnessMarkerProbeDistinguishesTransportFailure(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := box.Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = os.Stderr
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	vmtest.FailExecOnce(t, "test -f /var/lib/boxer/harness-x")
	err = install(e, "x", Harness{Bin: "true", Install: "true"})
	be, ok := err.(*box.Error)
	if !ok || be.Cause != "TRANSPORT_FAILED" {
		t.Fatalf("want TRANSPORT_FAILED, got %v", err)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "npm") {
		t.Fatalf("no install may run when the probe could not answer:\n%s", b)
	}
}

// LastLines is what an install or an agent failure carries instead of a whole log.
func TestLastLines(t *testing.T) {
	raw := "npm warn one\n\n  npm error two  \nnpm error three\n"
	if got := LastLines(raw, 2); got != "npm error two; npm error three" {
		t.Fatalf("got %q", got)
	}
	if got := LastLines(raw, 9); got != "npm warn one; npm error two; npm error three" {
		t.Fatalf("fewer lines than asked for: %q", got)
	}
	if got := LastLines("\n \n", 3); got != "" {
		t.Fatalf("nothing but blank lines: %q", got)
	}
}

// Inside mode is the level where boxer has nothing to hook, because the harness itself is in the
// guest. Run is the whole of it, and these are the four things a user meets: an unknown harness,
// a harness with no ACP server, the shell path, and the ACP path.
func TestRunLaunchesTheHarnessInTheGuest(t *testing.T) {
	_, log := vmtest.Install(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"integration = \"inside\"\n")
	e, err := box.Resolve(dir, "claude", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard

	if code, err := Run(e, "nosuchharness", nil, false, Options{}); code != 2 || err == nil || !strings.Contains(err.Error(), "known:") {
		t.Fatalf("an unknown harness must list the known ones: %d %v", code, err)
	}
	// pi has no ACP server, and the refusal names the command that does work.
	if code, err := Run(e, "pi", nil, true, Options{}); code != 2 || err == nil || !strings.Contains(err.Error(), "boxer shell pi") {
		t.Fatalf("a harness without ACP must point at shell: %d %v", code, err)
	}

	// The shell path: the VM is provisioned, the harness installed once, and the binary run in the
	// guest at the mounted worktree.
	if _, err := Run(e, "claude", []string{"--version"}, false, Options{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatalf("shell: %v", err)
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	if !strings.Contains(s, "machine create") || !strings.Contains(s, "harness-claude") {
		t.Fatalf("inside mode provisions and installs:\n%s", s)
	}
	if !strings.Contains(s, "claude --version") {
		t.Fatalf("the harness binary must run in the guest:\n%s", s)
	}

	// The ACP path runs a different entry point in the same guest, and installs nothing twice.
	before := strings.Count(s, "harness-claude")
	if _, err := Run(e, "claude", nil, true, Options{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatalf("acp: %v", err)
	}
	b, _ = os.ReadFile(log)
	if !strings.Contains(string(b), "claude-agent-acp") {
		t.Fatalf("the ACP server is a different entry point:\n%s", b)
	}
	// One install line per VM. Counting "npm i -g" would count twice, because the line retries
	// itself; the environment prefix appears once per invocation.
	if installs := strings.Count(string(b), "NPM_CONFIG_FETCH_TIMEOUT"); installs != 1 {
		t.Fatalf("the harness installs once per VM, not per launch (%d):\n%s", installs, b)
	}
	if now := strings.Count(string(b), "harness-claude"); now <= before {
		t.Fatalf("the second launch still checks the marker: %d then %d", before, now)
	}
}

// A harness inside the sandbox has no `boxer` to ask where its server is reachable from the host,
// so the launch carries it: BOXER_PORTS always, BOXER_URLS when names exist.
func TestRunTellsTheHarnessWhereItsServersAre(t *testing.T) {
	_, log := vmtest.Install(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"integration = \"inside\"\nnetwork = { mode = \"on\", ports = [\"auto:3000\"] }\n")
	e, err := box.Resolve(dir, "claude", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := Run(e, "claude", []string{"--version"}, false, Options{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if !regexp.MustCompile(`-e BOXER_PORTS=3000=\d+ .*claude --version`).Match(b) {
		t.Fatalf("the harness launch must carry BOXER_PORTS:\n%s", b)
	}
}

// The harness's API key reaches the guest by name only, so its value is never in the command line
// boxer runs on the host; and the repository's [env] and secrets reach the harness's session.
func TestHarnessKeysNeverReachTheCommandLine(t *testing.T) {
	_, log := vmtest.Install(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret-value")
	t.Setenv("NPM_TOKEN", "npm-secret-value")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"integration = \"inside\"\nsecrets = [\"NPM_TOKEN\"]\n[env]\nNODE_ENV = \"development\"\n")
	e, err := box.Resolve(dir, "claude", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := Run(e, "claude", []string{"--version"}, false, Options{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	if strings.Contains(s, "sk-ant-secret-value") || strings.Contains(s, "npm-secret-value") {
		t.Fatalf("a secret value reached the backend's argv:\n%s", s)
	}
	last := s[strings.LastIndex(s, "machine exec"):]
	for _, want := range []string{"--secret-env ANTHROPIC_API_KEY=ANTHROPIC_API_KEY", "--secret-env NPM_TOKEN=NPM_TOKEN", "NODE_ENV=development"} {
		if !strings.Contains(last, want) {
			t.Errorf("the harness launch is missing %q:\n%s", want, last)
		}
	}
}

// A second harness launched in a sandbox already in use does not stop it to cache itself:
// the first harness's session, or a long run, would be cut off.
func TestASecondHarnessDoesNotStopARunningSandbox(t *testing.T) {
	_, log := vmtest.Install(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"integration = \"inside\"\n")
	resolve := func(h string) *box.Env {
		e, err := box.Resolve(dir, h, scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		e.Stderr = io.Discard
		return e
	}
	run := func(h string) error {
		_, err := Run(resolve(h), h, []string{"--version"}, false, Options{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard})
		return err
	}
	// A sandbox `boxer up` made is for any harness.
	if _, err := resolve("").Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if err := run("claude"); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(log)
	if err := run("codex"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if after := string(b[len(before):]); strings.Contains(after, "machine stop") {
		t.Fatalf("the second harness stopped the running sandbox:\n%s", after)
	}
	// One a harness's own launch made holds that harness's login alone. Another is told so, and
	// the sandbox is left as it is.
	if err := resolve("").Down(); err != nil {
		t.Fatal(err)
	}
	if err := run("claude"); err != nil {
		t.Fatal(err)
	}
	var be *box.Error
	if err := run("codex"); !errors.As(err, &be) || be.Cause != "HARNESS_NOT_MOUNTED" || !strings.Contains(be.Fix, "boxer up --recreate") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if err := run("claude"); err != nil {
		t.Fatal(err)
	}
}

// Every harness inside mode runs may be configured by name.
func TestEveryInsideHarnessIsAKnownHarnessName(t *testing.T) {
	for _, n := range Names() {
		if !slices.Contains(config.HarnessNames, n) {
			t.Errorf("[harness.%s] would be refused", n)
		}
	}
}

// -e NAME takes the host's value by name, and is left out when the host has none.
func TestGuestEnvExtrasByName(t *testing.T) {
	t.Setenv("HOME", "/Users/x")
	t.Setenv("BOXER_TEST_SET", "v")
	_ = os.Unsetenv("BOXER_TEST_UNSET")
	_, secrets, err := guestEnv(Harnesses["codex"], []string{"BOXER_TEST_SET", "BOXER_TEST_UNSET"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(secrets, "BOXER_TEST_SET=BOXER_TEST_SET") || slices.Contains(secrets, "BOXER_TEST_UNSET=BOXER_TEST_UNSET") {
		t.Fatalf("%v", secrets)
	}
	if _, _, err := guestEnv(Harnesses["codex"], []string{"=x"}); err == nil {
		t.Fatal("a variable with no name is refused")
	}
}

// An -e that overrides a variable boxer sets replaces it: the caller's config directory, not the
// default, is the one the harness reads.
func TestGuestEnvExtraOverridesItsOwnVariable(t *testing.T) {
	t.Setenv("HOME", "/Users/x")
	t.Setenv("CODEX_HOME", "")
	env, secrets, err := guestEnv(Harnesses["codex"], []string{"CODEX_HOME=/tmp/eval-codex"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "CODEX_HOME=/tmp/eval-codex") || slices.Contains(secrets, "CODEX_HOME=CODEX_HOME") {
		t.Fatalf("env %v secrets %v", env, secrets)
	}
}

// A name the harness passes itself and an -e both name is passed once: the runtime refuses two.
func TestGuestEnvNamesASecretOnce(t *testing.T) {
	t.Setenv("HOME", "/Users/x")
	t.Setenv("OPENAI_API_KEY", "k")
	_, secrets, err := guestEnv(Harnesses["codex"], []string{"OPENAI_API_KEY=other"})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range secrets {
		if s == "OPENAI_API_KEY=OPENAI_API_KEY" {
			n++
		}
	}
	if n != 1 || os.Getenv("OPENAI_API_KEY") != "other" {
		t.Fatalf("%v", secrets)
	}
}

// A dropped connection during install restarts the sandbox and retries without deadlocking: the
// install lock is released around the restart, which takes it itself.
func TestInstallRetryDoesNotDeadlock(t *testing.T) {
	_, _ = vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"integration = \"inside\"\n")
	e, err := box.Resolve(dir, "claude", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	// The install exec drops its connection once, which triggers the restart-and-retry path.
	vmtest.FailExecOnce(t, "NPM_CONFIG_FETCH_TIMEOUT")
	done := make(chan int, 1)
	go func() {
		code, _ := Run(e, "claude", []string{"--version"}, false, Options{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard})
		done <- code
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("install deadlocked on the scope lock")
	}
}

// A name the repository's secrets and an -e both carry is passed once; the runtime refuses two.
func TestInsideSecretsAreDeduped(t *testing.T) {
	if got := dedupeSecrets([]string{"TOK=TOK", "CI=CI", "TOK=TOK"}); len(got) != 2 {
		t.Fatalf("%v", got)
	}
}
