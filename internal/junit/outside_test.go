package junit

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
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
	if !slices.Equal(s.Outside, []string{secret, rel, "link.xml"}) {
		t.Fatalf("each refused pattern is named once: %v", s.Outside)
	}
}

// An absolute or `..` pattern was globbed on the host and every match echoed back, which told the
// guest which host files exist. It is refused unglobbed, matching or not, and only the pattern is
// named; a FIFO named like a report is skipped instead of hanging the host.
func TestCollectRefusesEscapingPatternsAndSkipsFIFOs(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "report.xml"), 0o644); err != nil {
		t.Fatal(err)
	}
	pats := []string{"/*/*", "/no/such/dir/*.xml", "../*", "a/../../b.xml", "*.xml"}
	done := make(chan Summary, 1)
	go func() {
		s, err := Collect(root, pats, time.Now().Add(-time.Minute))
		if err != nil {
			t.Error(err)
		}
		done <- s
	}()
	select {
	case s := <-done:
		if !slices.Equal(s.Outside, pats[:4]) || len(s.Files) != 0 {
			t.Fatalf("want only the four escaping patterns named and nothing read: %+v", s)
		}
		if len(s.NotRegular) != 1 || filepath.Base(s.NotRegular[0]) != "report.xml" {
			t.Fatalf("a skipped FIFO is named, not passed over in silence: %+v", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Collect hung on a FIFO")
	}
}

// A link to an old file outside the worktree was dropped as a stale report, before the check that
// warns about a link outside, so it went unmentioned.
func TestAnOldLinkOutsideIsNamed(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "host.xml")
	if err := os.WriteFile(secret, []byte("<testsuite/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(secret, old, old); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Symlink(secret, filepath.Join(root, "r.xml")); err != nil {
		t.Fatal(err)
	}
	s, err := Collect(root, []string{"*.xml"}, time.Now().Add(-time.Minute))
	if err != nil || !slices.Equal(s.Outside, []string{"*.xml"}) {
		t.Fatalf("%+v %v", s, err)
	}
}

// One report over the size cap aborted the whole collection, and the reports beside it were not
// read. It is skipped and named, and the others are summarised.
func TestAnOversizedReportIsSkipped(t *testing.T) {
	root := t.TempDir()
	report := `<testsuite name="s" tests="1"><testcase name="c"><failure/></testcase></testsuite>`
	if err := os.WriteFile(filepath.Join(root, "a.xml"), []byte(report), 0o644); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(root, "b.xml")
	if err := os.WriteFile(big, make([]byte, MaxReportBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Collect(root, []string{"*.xml"}, time.Time{})
	if err != nil || s.Tests != 1 || len(s.TooLarge) != 1 || filepath.Base(s.TooLarge[0]) != "b.xml" {
		t.Fatalf("%+v %v", s, err)
	}
}
