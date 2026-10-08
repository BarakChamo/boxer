package main

import (
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// gc read each repository's idle rules from its files unapproved, so a guest that wrote
// idle_timeout = "1m" decided when sandboxes and the packs every repository shares were deleted.
// Until approved, the operator's idle_timeout applies.
func TestGCUsesTheApprovedIdleRules(t *testing.T) {
	client, _ := vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"idle_timeout = \"1m\"\nidle_action = \"delete\"\n")
	if code, out := call(t, nil, "up"); code != 0 {
		t.Fatal(out)
	}
	var ls []map[string]any
	call(t, &ls, "ls", "--json")
	key := ls[0]["scope"].(string)
	ageStamp(t, key) // an hour: past the file's 1m, inside the default 2h
	t.Setenv("BOXER_TRUST", "")
	var rows []map[string]any
	if code, out := call(t, &rows, "gc", "--json"); code != 0 || len(rows) != 0 {
		t.Fatalf("an unapproved idle_timeout deleted a sandbox: %d %v %s", code, rows, out)
	}
	if _, ok, _ := client.Status(key); !ok {
		t.Fatal("the sandbox must survive")
	}
	if code, out := call(t, nil, "trust"); code != 0 {
		t.Fatal(out)
	}
	if code, out := call(t, &rows, "gc", "--json"); code != 0 || len(rows) != 1 {
		t.Fatalf("an approved idle_timeout applies: %d %v %s", code, rows, out)
	}
}

// Outside a repository, trust refuses the way every command does: a `boxer:` line, a cause, a fix.
func TestTrustOutsideARepositoryIsARefusal(t *testing.T) {
	vmtest.Install(t)
	t.Chdir(t.TempDir())
	code, out := call(t, nil, "trust")
	if code != 1 || !strings.Contains(out, "boxer: not inside a git repository") || !strings.Contains(out, "cause:     NO_REPOSITORY") ||
		!strings.Contains(out, "fix:       cd into") {
		t.Fatalf("%d %s", code, out)
	}
}
