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
	if code, out := call(t, nil, "trust", "--show"); code != 0 || !strings.Contains(out, "network") || !strings.Contains(out, "not approved") {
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
