package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// loadWithin runs Load and fails the test instead of hanging when it does not return.
func loadWithin(t *testing.T, dir string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := Load(dir, dir); done <- err }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Load hung on a file that is not a regular file")
		return nil
	}
}

// A FIFO as boxer.toml or devcontainer.json hung every command that read it: the hook, status,
// trust, and the gc sweep that reads every repository's file. It is refused as CONFIG_INVALID.
func TestNonRegularConfigFileIsRefusedWithoutBlocking(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, rel := range []string{"boxer.toml", filepath.Join(".devcontainer", "devcontainer.json")} {
		dir := t.TempDir()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		err := loadWithin(t, dir)
		var cerr *Error
		if !errors.As(err, &cerr) || !strings.Contains(err.Error(), "not a regular file") || strings.Count(err.Error(), "boxer:") != 1 {
			t.Fatalf("%s: want one CONFIG_INVALID refusal, got %v", rel, err)
		}
	}
	// A link to a FIFO is followed and refused the same way, without blocking on the open.
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pipe", filepath.Join(dir, "boxer.toml")); err != nil {
		t.Fatal(err)
	}
	if err := loadWithin(t, dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a link to a FIFO: %v", err)
	}
}

func TestOversizedConfigFileIsRefused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	big := "# " + strings.Repeat("x", MaxConfigBytes) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "boxer.toml"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := loadWithin(t, dir); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("want a size refusal, got %v", err)
	}
}

// The file that is read is the one that was checked. A guest that swapped boxer.toml between a
// regular file and a link outside got the outside file read after the check passed on the inside
// one. Here the descriptor is the outside file while the path resolves inside: refused.
func TestOpenedFileMustBeTheOneInsideTheRoot(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "boxer.toml")
	if err := os.WriteFile(inside, []byte("cpus = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(secret, []byte("AKIA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outSt, err := os.Stat(secret)
	if err != nil {
		t.Fatal(err)
	}
	if opened(outSt, inside, root) {
		t.Fatal("a descriptor for another file passed as the inside one")
	}
	inSt, err := os.Stat(inside)
	if err != nil {
		t.Fatal(err)
	}
	if !opened(inSt, inside, root) {
		t.Fatal("the inside file itself was refused")
	}
	if _, err := ReadGuestFile(filepath.Join(root, "missing"), root, 10); !os.IsNotExist(err) {
		t.Fatalf("a missing file is os.IsNotExist: %v", err)
	}
}
