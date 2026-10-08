package junit

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The patterns come from boxer.toml, which the guest can write. An absolute path, a `..` or a
// planted symlink had the host read and report on a file outside the worktree.
func TestCollectReadsOnlyInsideTheRoot(t *testing.T) {
	report := `<testsuite name="s" tests="1"><testcase name="c"><failure/></testcase></testsuite>`
	secret := filepath.Join(t.TempDir(), "host.xml")
	if err := os.WriteFile(secret, []byte(report), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "link.xml")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "own.xml"), []byte(report), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(root, secret)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Collect(root, []string{secret, rel, "link.xml", "own.xml"}, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Files) != 1 || filepath.Base(s.Files[0]) != "own.xml" || s.Tests != 1 {
		t.Fatalf("only the worktree's own report may be read: %+v", s)
	}
	if len(s.Outside) != 2 || !slices.Contains(s.Outside, secret) {
		t.Fatalf("each refused match is named once: %v", s.Outside)
	}
}
