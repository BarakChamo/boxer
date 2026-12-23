package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// A gc with nothing to take says so. It printed nothing at all, which reads as a gc that did not
// run; the JSON form is an empty list and stays one.
func TestGCWithNothingToReclaimSaysSo(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_PACKS", t.TempDir())
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	for _, args := range [][]string{{"gc", "--all", "--dry-run"}, {"gc"}} {
		if code, out := call(t, nil, args...); code != 0 || strings.TrimSpace(out) != "nothing to reclaim" {
			t.Fatalf("%v: %d %q", args, code, out)
		}
	}
	var rows []map[string]any
	if code, out := call(t, &rows, "gc", "--json"); code != 0 || len(rows) != 0 || strings.Contains(out, "nothing") {
		t.Fatalf("gc --json: %d %q", code, out)
	}
}

// A worktree missing along with the directory around it may be on a drive that is not plugged in:
// its sandbox is stopped and kept, and goes only after a week. One missing from a directory that is
// still there was deleted, and its sandbox goes at once.
func TestGCKeepsTheSandboxOfAnUnpluggedDrive(t *testing.T) {
	client, _ := vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	drive := filepath.Join(t.TempDir(), "drive", "repo")
	if err := client.Create(vm.CreateSpec{Name: "sb-000000000001", Labels: map[string]string{"boxer.scope": "sb-000000000001", "boxer.root": drive}}); err != nil {
		t.Fatal(err)
	}
	if err := client.Start("sb-000000000001"); err != nil {
		t.Fatal(err)
	}
	if code, out := call(t, nil, "gc"); code != 0 || !strings.Contains(out, "stopped sb-000000000001") {
		t.Fatalf("first sight: %d %s", code, out)
	}
	if code, out := call(t, nil, "gc"); code != 0 || strings.Contains(out, "sb-000000000001") {
		t.Fatalf("within the week: %d %s", code, out)
	}
	old := box.VolumeGrace
	box.VolumeGrace = 0
	t.Cleanup(func() { box.VolumeGrace = old })
	if code, out := call(t, nil, "gc"); code != 0 || !strings.Contains(out, "deleted sb-000000000001") {
		t.Fatalf("after the week: %d %s", code, out)
	}
}
