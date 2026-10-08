package hook

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// A guest that cannot get mode = "off" approved must not get it through a refusal instead. Setting
// a scope that cannot resolve beside it used to send the hook down its error branch, which read
// mode from the unapproved file and allowed `npm i` on the host.
func TestHookErrorBranchesReadOnlyTheApprovedConfiguration(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	for _, toml := range []string{
		"isolation = \"subagent\"\non_missing_id = \"fail\"\nmode = \"off\"\n",
		"isolation = \"subagent\"\non_missing_id = \"fail\"\non_sandbox_unavailable = \"passthrough\"\nintercept = [\"cargo\"]\n",
	} {
		repo := vmtest.Repo(t, toml)
		wt := filepath.Join(t.TempDir(), "wt")
		if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", wt, "-b", "wt").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
			"tool_input": map[string]any{"command": "npm i"}, "cwd": wt})
		if hso(out)["permissionDecision"] != "deny" {
			t.Fatalf("%q: an unapproved configuration let npm run on the host: %v", toml, out)
		}
	}
	// The main checkout under require_worktree = "require", the same way.
	repo := vmtest.Repo(t, "require_worktree = \"require\"\nmode = \"off\"\n")
	out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
		"tool_input": map[string]any{"command": "npm i"}, "cwd": repo})
	if hso(out)["permissionDecision"] != "deny" {
		t.Fatalf("main checkout: an unapproved mode = off let npm run on the host: %v", out)
	}
}
