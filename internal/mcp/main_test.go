package mcp

import (
	"os"
	"testing"

	"github.com/BarakChamo/boxer/internal/box"
)

// TestMain keeps the server's warm-up from re-executing the test binary. initialize spawns a
// detached `boxer up` through box.Executable, which in a test is this binary: it ran again with
// `up` for arguments and wrote a pack into a temporary directory the test had already removed,
// leaving one behind on every run (81 on the host that found it). A test that wants to see the
// spawn sets its own stand-in.
func TestMain(m *testing.M) {
	box.Executable = func() (string, error) { return "/usr/bin/true", nil }
	os.Exit(m.Run())
}
