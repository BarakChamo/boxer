package box

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// A devcontainer the guest rewrote to read a host variable under another name got its value into
// the guest's env without approval; `trust --show` said there was nothing to trust. The read is
// held back now, the variable resolves as unset meanwhile, and approval brings the value.
func TestDevcontainerHostVariableWaitsForTrust(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	t.Setenv("OTHER_SECRET", "s3cret")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"mode = \"off\"\n")
	if err := os.WriteFile(filepath.Join(dir, ".devcontainer.json"), []byte(`{"remoteEnv": {"GOT": "${localEnv:OTHER_SECRET}"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, warn, err := LoadTrusted(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Env["GOT"] != "" || !strings.Contains(warn, "OTHER_SECRET") || strings.Contains(warn, "s3cret") {
		t.Fatalf("an unapproved host variable reached the guest: GOT=%q warn=%q", cfg.Env["GOT"], warn)
	}
	// doctor shows a held-back key as held back, not as the file's.
	if cfg.Sources["mode"] != "held back; boxer trust" {
		t.Fatalf("mode's source = %q", cfg.Sources["mode"])
	}
	st, err := CheckTrust(dir, dir)
	if err != nil || len(st.Held) == 0 {
		t.Fatalf("trust must have something to approve: %v %v", st.Held, err)
	}
	if err := Trust(dir, st.Config.HostDigest()); err != nil {
		t.Fatal(err)
	}
	if cfg, _, err := LoadTrusted(dir, dir); err != nil || cfg.Env["GOT"] != "s3cret" {
		t.Fatalf("an approved read takes effect: %q %v", cfg.Env["GOT"], err)
	}
}

// A held-back backend whose fallback is not installed refuses with UNTRUSTED_CONFIG.
func TestHeldBackendFallbackMissingIsUntrusted(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"backend = \"docker\"\n")
	t.Setenv("BOXER_SMOLVM", filepath.Join(t.TempDir(), "no-smolvm"))
	_, _, err := LoadTrusted(dir, dir)
	var berr *Error
	if !errors.As(err, &berr) || berr.Cause != "UNTRUSTED_CONFIG" || !strings.HasPrefix(berr.Fix, "ask the person running boxer to run: boxer trust") ||
		strings.Contains(berr.Error(), "BOXER_TRUST") {
		// Whoever reads this may be an agent, and an agent cannot approve: the fix names the person.
		t.Fatalf("want UNTRUSTED_CONFIG, got %v", err)
	}
}
