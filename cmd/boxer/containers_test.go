package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// After a change of backend, status said only "absent", while up and run warned that the
// worktree's sandbox on the old backend was still running.
func TestStatusNamesASandboxLeftOnTheOldBackend(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	var st map[string]any
	call(t, &st, "status", "--json")
	p := filepath.Join(filepath.Dir(box.LastUsedDir()), "backend", st["scope"].(string))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("container\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := call(t, nil, "status"); code != exitAbsent || !strings.Contains(out, "sandbox on container is still there") ||
		!strings.Contains(out, "BOXER_BACKEND=container boxer down") {
		t.Fatalf("%d %s", code, out)
	}
	// down on the new backend said only "had no sandbox".
	if code, out := call(t, nil, "down"); code != 0 || !strings.Contains(out, "sandbox on container is still there") {
		t.Fatalf("down: %d %s", code, out)
	}
}

// doctor on a backend with no packs said "environment cache no" and then named the pack it would
// look for, "not cached yet", which it never makes.
func TestDoctorNamesNoPackOnABackendWithout(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"image_setup = [\"true\"]\n[network]\nmode = \"on\"\n")
	if _, out := call(t, nil, "doctor"); !strings.Contains(out, "environment:") {
		t.Fatalf("smolvm packs, and doctor says which:\n%s", out)
	}
	t.Setenv("BOXER_BACKEND", "docker")
	t.Setenv("DOCKER_HOST", "unix:///nonexistent") // never a real daemon
	if _, out := call(t, nil, "doctor"); strings.Contains(out, "environment:") || strings.Contains(out, "smolmachine") {
		t.Fatalf("a pack line on docker:\n%s", out)
	} else if !strings.Contains(out, "environment cache  yes") { // an image, which boxer commits
		t.Fatalf("image_setup is kept on docker:\n%s", out)
	}
}
