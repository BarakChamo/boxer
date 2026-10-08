package hook

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// A held-back backend whose fallback is not installed is a configuration waiting for approval, not
// one that failed to load. The refusal said "boxer.toml could not be loaded … fix boxer.toml",
// which sent the reader to a file with nothing wrong in it.
func TestHookNamesTrustForAHeldBackBackend(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"backend = \"docker\"\n")
	t.Setenv("BOXER_SMOLVM", filepath.Join(t.TempDir(), "no-smolvm"))
	out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
		"tool_input": map[string]any{"command": "npm test"}, "cwd": dir})
	reason, _ := hso(out)["permissionDecisionReason"].(string)
	if hso(out)["permissionDecision"] != "deny" || !strings.Contains(reason, "UNTRUSTED_CONFIG") ||
		!strings.Contains(reason, "boxer trust") || strings.Contains(reason, "could not be loaded") {
		t.Fatalf("want a refusal naming boxer trust: %v", out)
	}
}
