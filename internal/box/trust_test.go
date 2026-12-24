package box

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// Code in the guest can write boxer.toml. Until a person approves it with trust, host-affecting
// keys are held back: prep does not run on the host, and the sandbox uses boxer's defaults.
func TestHostKeysAreHeldBackUntilTrusted(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "") // the harness default would trust everything
	ran := filepath.Join(t.TempDir(), "prep-ran")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"mounts = [\"/etc:/host-etc\"]\n[prep]\ncommands = [\"touch "+ran+"\"]\n")

	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Cfg.Prep.Commands) != 0 || len(e.Cfg.Mounts) != 0 {
		t.Fatal("untrusted host keys must be held back")
	}
	if len(e.Warnings) == 0 {
		t.Fatal("holding keys back must warn")
	}
	if err := e.Prep(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("untrusted prep ran on the host")
	}

	// Approve the real configuration (the digest comes from the file, not the neutered cfg).
	trustFromRepo(t, dir)
	e2, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if len(e2.Cfg.Prep.Commands) != 1 || len(e2.Cfg.Mounts) != 1 {
		t.Fatalf("a trusted configuration takes effect: %+v", e2.Cfg.Prep)
	}
	if err := e2.Prep(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("trusted prep must run")
	}
}

// Nothing host-affecting means nothing to trust: an ordinary repository is not gated.
func TestPlainConfigNeedsNoTrust(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\ncpus = 2\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range e.Warnings {
		if len(w) > 0 && w[:4] == "this" {
			t.Fatalf("a plain configuration must not be gated: %q", w)
		}
	}
}

// A refusal hands back a configuration too, and a hook decides from it: whether to deny, whether
// the command is passthrough. Every return of Resolve carries the approved configuration, so a
// guest that writes mode = "off" next to a setting that makes resolution fail gets nothing.
func TestRefusalsCarryOnlyTheApprovedConfiguration(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	for _, tc := range []struct {
		name, toml, cause string
		linked            bool
	}{
		{"scope", "isolation = \"subagent\"\non_missing_id = \"fail\"\nmode = \"off\"\n", "SCOPE_UNRESOLVED", true},
		{"passthrough", "isolation = \"subagent\"\non_missing_id = \"fail\"\non_sandbox_unavailable = \"passthrough\"\nintercept = [\"cargo\"]\npassthrough = [\"npm\"]\n", "SCOPE_UNRESOLVED", true},
		{"main checkout", "require_worktree = \"require\"\nmode = \"off\"\n", "WORKTREE_REQUIRED", false},
	} {
		dir := vmtest.Repo(t, tc.toml)
		if tc.linked {
			dir = linkedWorktree(t, dir)
		}
		e, err := Resolve(dir, "", scope.Identity{})
		var be *Error
		if !errors.As(err, &be) || be.Cause != tc.cause || e == nil {
			t.Fatalf("%s: want %s, got %v", tc.name, tc.cause, err)
		}
		c := e.Cfg
		if c.Mode == "off" || c.OnSandboxUnavailable == "passthrough" || !slices.Contains(c.Intercept, "npm") || slices.Contains(c.Passthrough, "npm") {
			t.Fatalf("%s: a refusal carried the unapproved configuration: mode=%s unavailable=%s intercept=%v passthrough=%v",
				tc.name, c.Mode, c.OnSandboxUnavailable, c.Intercept, c.Passthrough)
		}
	}
}

// The telemetry path is where boxer writes on the host. It is configured from the approved
// configuration, so a refusal does not first point the event log at a file the guest named.
func TestUnapprovedTelemetryPathIsNeverConfigured(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	evil := filepath.Join(t.TempDir(), "evil.jsonl")
	dir := linkedWorktree(t, vmtest.Repo(t, "isolation = \"subagent\"\non_missing_id = \"fail\"\n[telemetry]\nenabled = true\nsink = \"file\"\npath = \""+evil+"\"\n"))
	if _, err := Resolve(dir, "", scope.Identity{}); err == nil {
		t.Fatal("want a scope refusal")
	}
	if obs.Current().Path == evil {
		t.Fatal("the event log was pointed at an unapproved path")
	}
	obs.Emit(obs.Event{Name: obs.Hook, Outcome: obs.OK})
	if _, err := os.Stat(evil); err == nil {
		t.Fatal("an unapproved telemetry path was written")
	}
}

// What the person running boxer set — BOXER_* variables, their own boxer.toml — is theirs, so it
// needs no approval in any worktree. The documented CI job (docker, network on, no boxer.toml)
// used to be held back to "allowlist", which docker refuses.
func TestOperatorSettingsNeedNoApproval(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, "")
	user := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "boxer", "boxer.toml")
	if err := os.MkdirAll(filepath.Dir(user), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(user, []byte("mounts = [\"/tmp:/host-tmp\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOXER_BACKEND", "docker")
	t.Setenv("BOXER_NETWORK_MODE", "on")
	cfg, warn, err := LoadTrusted(dir, dir)
	if err != nil || warn != "" {
		t.Fatalf("the operator's own settings were held back: %v %q", err, warn)
	}
	if cfg.Network.Mode != "on" || cfg.Backend != "docker" || len(cfg.Mounts) != 1 {
		t.Fatalf("the operator's settings must take effect: %+v", cfg)
	}
}

// A held-back network falls back to something the backend can run. docker refuses "allowlist",
// so a repository's network = "on" under BOXER_BACKEND=docker is held back to "off".
func TestHeldBackNetworkIsRunnableOnTheBackend(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, "[network]\nmode = \"on\"\n")
	t.Setenv("BOXER_BACKEND", "docker")
	cfg, warn, err := LoadTrusted(dir, dir)
	if err != nil || warn == "" || cfg.Network.Mode != "off" {
		t.Fatalf("want network held back to off: %v %q %s", err, warn, cfg.Network.Mode)
	}
	t.Setenv("BOXER_BACKEND", "smolvm")
	if cfg, _, _ := LoadTrusted(dir, dir); cfg.Network.Mode != "allowlist" {
		t.Fatalf("smolvm keeps the allowlist default: %s", cfg.Network.Mode)
	}
}

// A held-back backend whose fallback is not installed is refused with approval as the fix, not
// sent on to a "smolvm not found" that would have the reader install the wrong thing.
func TestHeldBackBackendThatCannotRunNamesTrust(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	t.Setenv("BOXER_SMOLVM", filepath.Join(t.TempDir(), "no-smolvm"))
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"backend = \"docker\"\n")
	_, err := Resolve(dir, "", scope.Identity{})
	var ce *ConfigError
	if !errors.As(err, &ce) || !strings.Contains(err.Error(), "fix:       ask the person running boxer to run: boxer trust") || strings.Contains(err.Error(), "BOXER_TRUST") {
		t.Fatalf("want a refusal naming boxer trust, got %v", err)
	}
}

// BOXER_TRUST=true reads as approval and approved nothing, silently. Every reader of the
// configuration now says once that only 1 approves, whether or not anything is held back: status,
// tasks and trust --show print no held-back warning, and said nothing. The drift warning names the
// configuration in effect, not boxer.toml: after an approval nothing in the file changed.
func TestTrustValueOtherThanOneIsNamed(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "true")
	var said strings.Builder
	prev := trustValueOut
	trustValueOut, trustValueOnce = &said, sync.Once{}
	t.Cleanup(func() { trustValueOut, trustValueOnce = prev, sync.Once{} })
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"mounts = [\"/etc:/host-etc\"]\n")
	if _, err := CheckTrust(dir, dir); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := LoadTrusted(dir, dir)
	if err != nil || len(cfg.Mounts) != 0 {
		t.Fatalf("%v %v", err, cfg.Mounts)
	}
	if strings.Count(said.String(), `BOXER_TRUST="true" approves nothing`) != 1 {
		t.Fatalf("want the warning once: %q", said.String())
	}
	trustValueOnce = sync.Once{}
	said.Reset()
	plain := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	if _, _, err := LoadTrusted(plain, plain); err != nil || !strings.Contains(said.String(), "approves nothing") {
		t.Fatalf("nothing held back, and no warning: %v %q", err, said.String())
	}
	if w := DriftWarning([]string{"mounts"}); strings.Contains(w, "boxer.toml changed") || !strings.Contains(w, "configuration in effect") {
		t.Fatalf("drift: %q", w)
	}
}

// Trust is per worktree, whatever the isolation: an approval given from the command line (no
// session) holds for the session-scoped sandboxes a hook resolves.
func TestTrustHoldsAcrossSessions(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"isolation = \"session\"\nmounts = [\"/tmp:/host-tmp\"]\n")
	trustFromRepo(t, dir)
	e, err := Resolve(dir, "", scope.Identity{SessionID: "s1"})
	if err != nil || len(e.Cfg.Mounts) != 1 || e.HeldBack != "" {
		t.Fatalf("an approved configuration must hold in a session: %v %v %q", err, e.Cfg.Mounts, e.HeldBack)
	}
}

func linkedWorktree(t *testing.T, repo string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", wt, "-b", "wt").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	r, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func trustFromRepo(t *testing.T, dir string) {
	t.Helper()
	cfg, err := config.Load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := Trust(dir, cfg.HostDigest()); err != nil {
		t.Fatal(err)
	}
}

// Approving a configuration for the repository spares the person every new worktree, and only those that
// start from their own code.
func TestARepositorysApprovalReachesOnlyMergedWorktrees(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	main := vmtest.Repo(t, "volumes = []\n[network]\nports = [\"auto:3000\"]\n")
	trees := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := scope.GitCommand(dir, append([]string{"-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	commit := func(dir string) { git(dir, "add", "-A"); git(dir, "commit", "--allow-empty", "-qm", "x") }
	approved := func(dir string) bool {
		t.Helper()
		st, err := CheckTrust(dir, main)
		if err != nil {
			t.Fatal(err)
		}
		return st.Approved
	}
	commit(main)
	one, two, pr := filepath.Join(trees, "one"), filepath.Join(trees, "two"), filepath.Join(trees, "pr")
	git(main, "worktree", "add", "-q", one, "-b", "one")
	st, _ := CheckTrust(main, main)
	if err := Trust(main, st.Config.HostDigest()); err != nil {
		t.Fatal(err)
	}
	if approved(one) {
		t.Error("one worktree's approval reached another")
	}
	g, _ := scope.Detect(main)
	if err := TrustRepo(g.CommonDir, st.Config.HostDigest()); err != nil {
		t.Fatal(err)
	}
	if !approved(one) {
		t.Error("the repository's approval did not reach a worktree of its default branch")
	}
	if commit(one); !approved(one) {
		t.Error("the worktree lost it with its first commit")
	}
	// Someone else's branch, first in a place of its own, then where an approved worktree was.
	git(main, "worktree", "add", "-q", pr, "-b", "theirs", "one")
	git(main, "worktree", "remove", "--force", one)
	git(main, "worktree", "add", "-q", one, "-b", "theirs-too", "one")
	if approved(pr) || approved(one) {
		t.Error("code that is not merged was given what was approved for the person's own")
	}
	git(main, "worktree", "add", "-q", two, "-b", "two")
	put(t, filepath.Join(two, "boxer.toml"), "[network]\nports = [\"3000:3000\"]\n")
	if approved(two) {
		t.Error("other settings were approved")
	}
	_ = os.RemoveAll(one)
	if sweepWorktreeRecords() != 1 || !approved(main) {
		t.Error("the sweep took the wrong records")
	}
}
