package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

func TestGithookRunsTheHookAndReportsItsExit(t *testing.T) {
	_, log := vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"sandbox_git = true\nmount_at = \"host\"\n")
	hook := filepath.Join(dir, ".git/hooks/pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho \"index $GIT_INDEX_FILE\"; exit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", dir+"/.git/next-index")
	code, out := call(t, nil, "githook", "pre-commit")
	if code != 3 || !strings.Contains(out, "index "+dir+"/.git/next-index") || !strings.Contains(out, "pre-commit hook ran in the sandbox and exited 3") {
		t.Errorf("%d %s", code, out)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), hook) {
		t.Errorf("the hook did not go through the sandbox:\n%s", b)
	}
	if code, out := call(t, nil, "githook", "commit-msg", "x"); code != 0 || out != "" {
		t.Errorf("a hook the repository does not have: %d %s", code, out)
	}
	if code, _ := call(t, nil, "githook", "nonsense"); code != 2 {
		t.Errorf("an unknown hook: %d", code)
	}
}
