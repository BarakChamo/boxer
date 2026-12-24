package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func TestRestoreListsAndPutsBack(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	if code, out := call(t, nil, "restore"); code != 0 || !strings.Contains(out, "no snapshots of this worktree") {
		t.Fatalf("empty: %d %q", code, out)
	}
	draft := filepath.Join(dir, "draft.txt")
	if err := os.WriteFile(draft, []byte("draft"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := call(t, nil, "run", "--", "true"); code != 0 {
		t.Fatalf("run: %d %s", code, out)
	}
	if err := os.Remove(draft); err != nil {
		t.Fatal(err)
	}
	var rows []snapshotRow
	if code, out := call(t, &rows, "restore", "--json"); code != 0 || len(rows) != 1 || rows[0].Files == 0 {
		t.Fatalf("list: %d %s", code, out)
	}
	var failed map[string]any
	if code, out := call(t, &failed, "restore", "00000000", "--json"); code != 1 || !strings.Contains(out, "NO_SUCH_SNAPSHOT") {
		t.Fatalf("unknown id: %d %s", code, out)
	}
	var r box.Restored
	if code, out := call(t, &r, "restore", rows[0].ID, "--json"); code != 0 || len(r.Left) != 0 {
		t.Fatalf("restore: %d %s", code, out)
	}
	if b, err := os.ReadFile(draft); err != nil || string(b) != "draft" {
		t.Fatalf("draft after restore: %q %v", b, err)
	}
}
