package shim

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

// Prune takes a shim this or an older release wrote, and nothing else: a user's script that carries
// the marker text, or a shim the user edited, stays, and a symlink is never followed to decide.
func TestPruneTakesOnlyBoxersShims(t *testing.T) {
	bin := t.TempDir()
	write := func(name, body string) { os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755) }
	write("yarn", fmt.Sprintf(pruned[2], "yarn"))
	write("pip", fmt.Sprintf(pruned[1], "pip"))
	write("cargo", fmt.Sprintf(template, "cargo"))
	write("mine", "#!/bin/sh\necho hi\n# boxer shim: is what boxer writes\n")
	write("edited", strings.Replace(fmt.Sprintf(template, "edited"), "exec boxer", "echo wrapped; exec boxer", 1))
	write("renamed", fmt.Sprintf(template, "npm"))
	elsewhere := filepath.Join(t.TempDir(), "pnpm")
	os.WriteFile(elsewhere, []byte(fmt.Sprintf(template, "pnpm")), 0o755)
	os.Symlink(elsewhere, filepath.Join(bin, "pnpm"))
	if _, err := Install(bin, []string{"go"}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"yarn", "pip", "cargo"} {
		if _, err := os.Stat(filepath.Join(bin, n)); err == nil {
			t.Errorf("boxer's shim %s was not pruned", n)
		}
	}
	for _, n := range []string{"mine", "edited", "renamed", "pnpm"} {
		if _, err := os.Lstat(filepath.Join(bin, n)); err != nil {
			t.Errorf("%s is not boxer's shim and was pruned", n)
		}
	}
}

// The marker file is held to the same rules as a shim: a symlink at its name was written through,
// and a FIFO there hung the install. Either is refused before anything is written.
func TestTheMarkerIsNeverWrittenThroughOrWaitedOn(t *testing.T) {
	for _, marker := range []string{Marker, HarnessMarker} {
		bin := t.TempDir()
		victim := filepath.Join(t.TempDir(), "p")
		os.WriteFile(victim, []byte("mine\n"), 0o644)
		os.Symlink(victim, filepath.Join(bin, marker))
		var err error
		if marker == Marker {
			_, err = Install(bin, []string{"go"})
		} else if _, err = InstallHarness(bin, []string{"agent"}); err != nil {
			_, err = InstallShell(bin)
		}
		if err == nil || !strings.HasPrefix(err.Error(), "boxer: ") || !strings.Contains(err.Error(), "\nfix: ") {
			t.Fatalf("%s: want a refusal with a fix, got %v", marker, err)
		}
		if b, _ := os.ReadFile(victim); string(b) != "mine\n" {
			t.Fatalf("%s: written through the link: %q", marker, b)
		}
		if ents, _ := os.ReadDir(bin); len(ents) != 1 {
			t.Fatalf("%s: wrote shims beside a marker it refused", marker)
		}

		fifo := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(fifo, marker), 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := Install(fifo, []string{"go"})
			if marker == HarnessMarker {
				_, err = InstallShell(fifo)
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("%s FIFO: %v", marker, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s FIFO: the install hung", marker)
		}
	}
	// boxer's own marker is replaced as before.
	bin := t.TempDir()
	for i := 0; i < 2; i++ {
		if _, err := Install(bin, []string{"go"}); err != nil {
			t.Fatal(err)
		}
	}
}

// A write that fails part-way puts the directory back as it was, and every failure is a boxer: line
// with a fix: a directory at the marker, a read-only directory and a rename that fails all came
// back as bare system errors.
func TestAFailedShimInstallLeavesTheDirectoryAsItWas(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "shims")
	if _, err := Install(bin, []string{"go", "pip"}); err != nil {
		t.Fatal(err)
	}
	os.Symlink(filepath.Join(bin, "go"), filepath.Join(bin, "npm"))
	before := listing(t, bin)
	calls := 0
	rename = func(from, to string) error {
		if calls++; calls == 5 {
			return syscall.EPERM
		}
		return os.Rename(from, to)
	}
	defer func() { rename = os.Rename }()
	_, err := Install(bin, []string{"go", "npm", "pip", "yarn"})
	if err == nil || !strings.HasPrefix(err.Error(), "boxer: cannot write ") || !strings.Contains(err.Error(), "\nfix: ") {
		t.Fatalf("want a boxer: error with a fix, got %v", err)
	}
	if after := listing(t, bin); after != before {
		t.Fatalf("the directory changed:\nbefore %s\nafter  %s", before, after)
	}
	// Into a directory that did not exist: the directories it made go as well.
	calls = 0
	fresh := filepath.Join(t.TempDir(), "x", "y")
	if _, err := InstallHarness(fresh, []string{"agent", "other", "third", "fourth"}); err == nil {
		t.Fatal("want the injected failure")
	}
	if _, err := os.Lstat(filepath.Dir(fresh)); !os.IsNotExist(err) {
		t.Fatalf("left the directories it made: %v", err)
	}
	rename = os.Rename

	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, Marker), 0o755)
	if _, err := Install(dir, []string{"go"}); err == nil || !strings.HasPrefix(err.Error(), "boxer: ") || !strings.Contains(err.Error(), "\nfix: ") {
		t.Fatalf("a directory at the marker: %v", err)
	}
	if os.Getuid() != 0 {
		ro := t.TempDir()
		os.Chmod(ro, 0o555)
		defer os.Chmod(ro, 0o755)
		if _, err := Install(ro, []string{"go"}); err == nil || !strings.HasPrefix(err.Error(), "boxer: cannot write ") || !strings.Contains(err.Error(), "\nfix: ") {
			t.Fatalf("a read-only directory: %v", err)
		}
	}
}

// listing is every name in dir with its mode, link and bytes.
func listing(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		p := filepath.Join(dir, e.Name())
		fi, _ := os.Lstat(p)
		link, _ := os.Readlink(p)
		b, _ := os.ReadFile(p)
		out = append(out, e.Name()+" "+fi.Mode().String()+" "+link+" "+string(b))
	}
	return strings.Join(out, "|")
}
