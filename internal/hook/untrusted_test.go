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
		!strings.Contains(reason, "boxer trust") || strings.Contains(reason, "could not be loaded") || !strings.Contains(reason, "ask the person") {
		t.Fatalf("want a refusal naming boxer trust: %v", out)
	}
}

// Approval has to come from a person. boxer is passthrough, so `boxer trust` and BOXER_TRUST=1 ran
// on the host when an agent typed them, and boxer's own refusal told it to.
func TestAgentCannotApproveItsOwnConfiguration(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"mounts = [\"/tmp:/host-tmp\"]\n")
	for _, c := range []string{"boxer trust", "BOXER_TRUST=1 boxer up", "env BOXER_TRUST=1 boxer up", "cd . && boxer trust",
		"echo trust | xargs boxer", "xargs boxer <<< trust", "printf %s trust | xargs -0 boxer", "xargs boxer < f",
		"B=BOXER_TRUST; export $B=1; boxer up"} {
		out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
			"tool_input": map[string]any{"command": c}, "cwd": dir})
		reason, _ := hso(out)["permissionDecisionReason"].(string)
		if hso(out)["permissionDecision"] != "deny" || !strings.Contains(reason, "ask the person") {
			t.Errorf("%q: want a refusal that sends the agent to the person: %v", c, out)
		}
	}
	out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
		"tool_input": map[string]any{"command": "boxer trust --show"}, "cwd": dir})
	if out != nil {
		t.Errorf("boxer trust --show only prints: %v", out)
	}
	out, _, _ = call(t, "claude-code", map[string]any{"hook_event_name": "SessionStart", "cwd": dir})
	if ctx, _ := hso(out)["additionalContext"].(string); !strings.Contains(ctx, "held back") || !strings.Contains(ctx, "ask them") {
		t.Errorf("the brief must say approval is the person's: %q", ctx)
	}
}
