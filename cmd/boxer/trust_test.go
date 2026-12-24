package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// Shims are built from the approved configuration, as the hook decides from it: a passthrough the
// guest added must not take the shim away from a program before a person approves it.
func TestShimsComeFromTheApprovedConfiguration(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"passthrough = [\"git\", \"npm\"]\n")
	t.Setenv("BOXER_TRUST", "")
	dir := t.TempDir()
	if code, out := call(t, nil, "shim", "install", dir); code != 0 || !strings.Contains(out, "held back") {
		t.Fatalf("%d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "npm")); err != nil {
		t.Fatal("an unapproved passthrough removed the npm shim")
	}
}

// run says when keys are held back, as up does: the command is getting less than the file asks.
// trust --show says whether the configuration is already approved, and trust approves it.
func TestRunWarnsAndTrustApproves(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"[network]\nmode = \"on\"\n")
	t.Setenv("BOXER_TRUST", "")
	if code, out := call(t, nil, "run", "--", "true"); code != 0 || !strings.Contains(out, "held back") {
		t.Fatalf("run must warn about held-back keys: %d %s", code, out)
	}
	// Pending approval exits 1 and shows the value being approved.
	if code, out := call(t, nil, "trust", "--show"); code != 1 || !strings.Contains(out, `"mode":"on"`) || !strings.Contains(out, "not approved") {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := call(t, nil, "trust"); code != 0 || !strings.Contains(out, "trusted") {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := call(t, nil, "trust", "--show"); code != 0 || !strings.Contains(out, "is approved") {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := call(t, nil, "run", "--", "true"); code != 0 || strings.Contains(out, "held back") {
		t.Fatalf("an approved configuration is not held back: %d %s", code, out)
	}
}

// trust --show said only "localEnv", not which host variables a devcontainer copies in. It names
// them, and shows a held value as the file writes it, never with a host variable's value in it.
func TestTrustShowNamesHostVariablesWithoutValues(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	t.Setenv("OTHER_SECRET", "s3cret")
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"auto_reclaim = true\n")
	dc := `{"remoteEnv": {"GOT": "${localEnv:OTHER_SECRET}"}, "mounts": ["source=${localEnv:OTHER_SECRET},target=/x,type=bind"]}`
	if err := os.WriteFile(filepath.Join(dir, ".devcontainer.json"), []byte(dc), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := call(t, nil, "trust", "--show")
	if code != 1 || !strings.Contains(out, "host variables into the guest: OTHER_SECRET") || strings.Contains(out, "s3cret") {
		t.Fatalf("%d %s", code, out)
	}
}

// A guest-added passthrough that the trust step drops left the list nil, and brief --json printed
// "passthrough": null where a reader expects a list.
func TestBriefListsAreNeverNull(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"passthrough = [\"tsc\"]\n")
	t.Setenv("BOXER_TRUST", "")
	if code, out := call(t, nil, "brief", "--json"); code != 0 || !strings.Contains(out, `"passthrough": []`) && !strings.Contains(out, `"passthrough":[]`) {
		t.Fatalf("%d %s", code, out)
	}
}

// `boxer logs` reads the file telemetry.path names. A path the repository set without approval
// must not choose which host file it prints.
func TestLogsIgnoresAnUnapprovedTelemetryPath(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	planted := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	if err := os.WriteFile(planted, []byte(`{"time":"2026-10-08T00:00:00Z","event":"planted"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"[telemetry]\nenabled = true\nsink = \"file\"\npath = \""+planted+"\"\n")
	t.Setenv("BOXER_TRUST", "")
	if _, out := call(t, nil, "logs"); strings.Contains(out, "planted") {
		t.Fatalf("logs read the unapproved telemetry.path:\n%s", out)
	}
}

// A sandbox made while the keys were held back still lacks them after the approval, and trust said
// only that they now take effect.
func TestTrustSaysTheSandboxNeedsARecreate(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"[network]\nallow_hosts = [\"registry.npmjs.org\"]\nports = [\"auto:3000\"]\n")
	t.Setenv("BOXER_TRUST", "")
	const again = "fix: boxer up --recreate"
	for _, cmd := range [][]string{{"trust"}, {"trust", "--repo"}} {
		if code, out := call(t, nil, cmd...); code != 0 || strings.Contains(out, again) {
			t.Fatalf("no sandbox, nothing to recreate: %d %s", code, out)
		}
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // as before the approval
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	// The hint for a sandbox without ports is the same approval, not an edit the file already has.
	if code, out := call(t, nil, "url"); code != 1 || !strings.Contains(out, "boxer trust --repo, then: boxer up --recreate") {
		t.Errorf("%d %s", code, out)
	}
	vmtest.SetEgress(t, `[{"timestamp":"2099-01-01T00:00:00Z","operation":"resolve","dest":"registry.npmjs.org"}]`)
	if _, out := call(t, nil, "doctor"); !strings.Contains(out, "fix: ask the person running boxer to run: boxer trust --repo") {
		t.Errorf("doctor's fix for a denied host: %s", out)
	}
	for _, cmd := range [][]string{{"trust"}, {"trust", "--repo"}} {
		if code, out := call(t, nil, cmd...); code != 0 || !strings.Contains(out, again) {
			t.Errorf("%v: %d %s", cmd, code, out)
		}
	}
}
