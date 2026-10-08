package box

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fix for a docker that is not answering names the runtime this Mac has: `open -a Docker` was
// given on a host with only OrbStack, where it fails. A CLI pointed elsewhere by the environment
// is told about first.
func TestStartBackendNamesTheInstalledRuntime(t *testing.T) {
	apps, bin := t.TempDir(), t.TempDir()
	dockerApps = apps
	t.Cleanup(func() { dockerApps = "/Applications" })
	t.Setenv("PATH", bin)
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("CONTAINER_HOST", "")
	if got := StartBackend("docker", "darwin"); got != "start your docker daemon (docker info to check)" {
		t.Errorf("nothing installed: %q", got)
	}
	if err := os.WriteFile(filepath.Join(bin, "colima"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := StartBackend("docker", "darwin"); got != "colima start" {
		t.Errorf("colima: %q", got)
	}
	if err := os.Mkdir(filepath.Join(apps, "Docker.app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := StartBackend("docker", "darwin"); got != "open -a Docker" {
		t.Errorf("Docker.app: %q", got)
	}
	if err := os.Mkdir(filepath.Join(apps, "OrbStack.app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := StartBackend("docker", "darwin"); got != "orb start" {
		t.Errorf("OrbStack: %q", got)
	}
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	if got := StartBackend("docker", "darwin"); !strings.Contains(got, "unset DOCKER_HOST") || !strings.Contains(got, "unix:///nonexistent") {
		t.Errorf("DOCKER_HOST: %q", got)
	}
	if got := StartBackend("podman", "darwin"); got != "podman machine start" {
		t.Errorf("podman does not read DOCKER_HOST: %q", got)
	}
	t.Setenv("CONTAINER_HOST", "ssh://elsewhere")
	if got := StartBackend("podman", "darwin"); !strings.Contains(got, "unset CONTAINER_HOST") {
		t.Errorf("CONTAINER_HOST: %q", got)
	}
}

// held keeps back only what could still be a runtime's start-failure line, and gives everything
// else straight through: a prompt that does not end in a newline must not wait for one.
func TestHeldDelaysOnlyARuntimeStartFailure(t *testing.T) {
	var b strings.Builder
	h := &held{w: &b}
	_, _ = h.Write([]byte("Password: "))
	if b.String() != "Password: " {
		t.Fatalf("a prompt was held: %q", b.String())
	}
	b.Reset()
	h = &held{w: &b}
	_, _ = h.Write([]byte("Error: crun: executable file `x` not found"))
	if b.String() != "" {
		t.Fatalf("the runtime's line went through: %q", b.String())
	}
	h.release()
	if b.String() != "Error: crun: executable file `x` not found" {
		t.Fatalf("released: %q", b.String())
	}
	b.Reset()
	h = &held{w: &b}
	_, _ = h.Write([]byte("OCI runtime exec failed: x"))
	h.drop()
	h.release()
	if b.String() != "" {
		t.Fatalf("dropped: %q", b.String())
	}
}
