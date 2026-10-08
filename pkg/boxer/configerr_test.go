package boxer

import (
	"errors"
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
