package main

import (
	"strings"
	"testing"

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
