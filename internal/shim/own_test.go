package shim

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A bin directory holds other people's files: an installer's symlink to the real binary, a user's
// own script. boxer must neither write through the link nor replace the file, and a later install
// with another list must not delete the user's file as a shim.
func TestInstallNeverReplacesFilesItDoesNotOwn(t *testing.T) {
	d := t.TempDir()
	real := filepath.Join(d, "2.1.0")
	os.WriteFile(real, []byte("real harness binary\n"), 0o755)
	bin := filepath.Join(d, "bin")
	os.MkdirAll(bin, 0o755)
	os.Symlink(real, filepath.Join(bin, "agent"))
	os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\necho mine\n"), 0o755)
	if err := syscall.Mkfifo(filepath.Join(bin, "node"), 0o644); err != nil {
		t.Fatal(err)
	}

	for i, try := range []func() error{
		func() error { _, err := InstallHarness(bin, []string{"other", "agent"}); return err },
		func() error { _, err := Install(bin, []string{"go", "npm"}); return err },
		func() error { _, err := Install(bin, []string{"node"}); return err },
	} {
		err := try()
		if err == nil || !strings.Contains(err.Error(), "does not own") || !strings.Contains(err.Error(), "\nfix: ") {
			t.Fatalf("%d: want a refusal with a fix, got %v", i, err)
		}
	}
	if b, _ := os.ReadFile(real); string(b) != "real harness binary\n" {
		t.Fatalf("the link's target was written through: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "npm")); string(b) != "#!/bin/sh\necho mine\n" {
		t.Fatalf("the user's npm was replaced: %q", b)
	}
	// Nothing was written for the names that were free either: every name is checked first.
	for _, n := range []string{"other", "go"} {
		if _, err := os.Lstat(filepath.Join(bin, n)); err == nil {
			t.Fatalf("%s written although the install was refused", n)
		}
	}
	// An install that does not list npm leaves it alone rather than pruning it as a shim.
	if _, err := Install(bin, []string{"go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bin, "npm")); err != nil {
		t.Fatal("the user's npm was pruned as a shim")
	}
	// boxer's own files are replaced, and a symlink to one is replaced, not followed.
	other := t.TempDir()
	if _, err := Install(other, []string{"npm"}); err != nil {
		t.Fatal(err)
	}
	os.Symlink(filepath.Join(other, "npm"), filepath.Join(bin, "pnpm"))
	before, _ := os.ReadFile(filepath.Join(other, "npm"))
	if _, err := Install(bin, []string{"go", "pnpm"}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(filepath.Join(bin, "pnpm")); fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("boxer's symlink should have been replaced by a file")
	}
	if after, _ := os.ReadFile(filepath.Join(other, "npm")); string(after) != string(before) {
		t.Fatal("wrote through a symlink")
	}
	for i := 0; i < 2; i++ {
		if _, err := InstallShell(bin); err != nil {
			t.Fatalf("boxer-bash is boxer's own and is replaced: %v", err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(bin, "go")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("shim mode %v", fi.Mode())
	}
}

// Prune goes by the marker line, so a shim an older release wrote goes too, and a symlink is never
// followed to decide.
func TestPruneGoesByMarker(t *testing.T) {
	bin := t.TempDir()
	old := "#!/bin/sh\n# boxer shim: yarn runs inside the sandbox.\nexec boxer run -- yarn\n"
	os.WriteFile(filepath.Join(bin, "yarn"), []byte(old), 0o755)
	elsewhere := filepath.Join(t.TempDir(), "pnpm")
	os.WriteFile(elsewhere, []byte(old), 0o755)
	os.Symlink(elsewhere, filepath.Join(bin, "pnpm"))
	if _, err := Install(bin, []string{"go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bin, "yarn")); err == nil {
		t.Fatal("an old boxer shim was not pruned")
	}
	if _, err := os.Lstat(filepath.Join(bin, "pnpm")); err != nil {
		t.Fatal("a symlink was pruned")
	}
}
