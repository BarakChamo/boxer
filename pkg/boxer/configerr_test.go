package boxer

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// The documentation promises every refusal is a *Error with a Cause; a boxer.toml that does not
// load was a different type, and a caller matching on Cause missed it.
func TestOpenReportsABadConfigurationAsCONFIGINVALID(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"memory = \"4BIG\"\n")
	_, err := Open(dir, Options{})
	var be *Error
	if !errors.As(err, &be) || be.Cause != "CONFIG_INVALID" || be.Fix == "" {
		t.Fatalf("want *Error CONFIG_INVALID, got %T %v", err, err)
	}
}

// UNTRUSTED_CONFIG came back as a *box.ConfigError, so a type switch on *Error missed it.
func TestOpenReportsUntrustedConfigAsAnError(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"backend = \"docker\"\n")
	t.Setenv("BOXER_SMOLVM", filepath.Join(t.TempDir(), "no-smolvm"))
	_, err := Open(dir, Options{})
	if be, ok := err.(*Error); !ok || be.Cause != "UNTRUSTED_CONFIG" || !strings.Contains(be.Fix, "ask the person") {
		t.Fatalf("want *Error UNTRUSTED_CONFIG, got %T %v", err, err)
	}
}
