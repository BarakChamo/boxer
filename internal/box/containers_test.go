package box

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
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
	// A context someone chose is not started by starting the runtime: `docker context use nope`
	// and DOCKER_CONTEXT=nope were both told to `orb start`.
	context := filepath.Join(bin, "docker")
	if err := os.WriteFile(context, []byte("#!/bin/sh\necho orbstack\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := StartBackend("docker", "darwin"); got != "orb start" {
		t.Errorf("the runtime's own context: %q", got)
	}
	contexts := func(names string) {
		script := "#!/bin/sh\ncase \"$2\" in show) echo nope;; ls) printf '%s\\n' " + names + ";; esac\n"
		if err := os.WriteFile(context, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	contexts("nope orbstack")
	if got := StartBackend("docker", "darwin"); !strings.HasPrefix(got, "docker context use orbstack ") || !strings.Contains(got, "nope") {
		t.Errorf("docker context use nope: %q", got)
	}
	// A context the host does not have is not suggested: `docker context use orbstack` failed.
	contexts("nope default")
	if got := StartBackend("docker", "darwin"); strings.Contains(got, "orbstack") || !strings.Contains(got, "docker context use <name>") {
		t.Errorf("a context that is not there was suggested: %q", got)
	}
	t.Setenv("DOCKER_CONTEXT", "nope")
	if got := StartBackend("docker", "darwin"); !strings.Contains(got, "unset DOCKER_CONTEXT") || !strings.Contains(got, "nope") {
		t.Errorf("DOCKER_CONTEXT: %q", got)
	}
	// A context that does not exist points at nothing to start, and the fix said to start it.
	missing := "#!/bin/sh\ncase \"$2\" in show) echo nope;; ls) printf '%s\\n' default;; inspect) echo \"context \\\"$3\\\": context not found\" >&2; exit 1;; esac\n"
	if err := os.WriteFile(context, []byte(missing), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := StartBackend("docker", "darwin"); !strings.Contains(got, "nope, which does not exist") || strings.Contains(got, "start what") {
		t.Errorf("DOCKER_CONTEXT naming no context: %q", got)
	}
	t.Setenv("DOCKER_CONTEXT", "")
	if got := StartBackend("docker", "darwin"); !strings.Contains(got, "nope, does not exist") || strings.Contains(got, "start what") {
		t.Errorf("docker context use of no context: %q", got)
	}
	t.Setenv("DOCKER_CONTEXT", "nope")
	contexts("nope default")
	t.Setenv("DOCKER_CONTEXT", "")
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

// A user the image does not have was reported as the runtime mapping you to root, and blamed
// rootless podman on docker; and it was looked for before image_setup, which is where
// devcontainer's onCreateCommand creates remoteUser. It is looked for again after image_setup,
// and a user still missing then is named as missing.
func TestAUserImageSetupMayCreateIsMatchedAfterIt(t *testing.T) {
	for _, tc := range []struct{ toml, want string }{
		{"user = \"dev\"\n", "user \"dev\" does not exist in the image"},
		{"user = \"dev\"\nimage_setup = [\"echo adding-dev\"]\n", "image_setup did not create it"},
	} {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("BOXER_PACKS", t.TempDir())
		_, log := vmtest.Install(t)
		t.Setenv("FAKE_USER_OWNER", "nouser")
		dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n"+tc.toml)
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		e.Stderr = io.Discard
		_, err = e.Ensure(true, false)
		var be *Error
		if !errors.As(err, &be) || be.Cause != "CONFIG_INVALID" || !strings.Contains(be.Reason, tc.want) || strings.Contains(be.Reason, "podman") {
			t.Fatalf("%q: %v", tc.toml, err)
		}
		if b, _ := os.ReadFile(log); strings.Contains(tc.toml, "image_setup") && !strings.Contains(string(b), "adding-dev") {
			t.Fatalf("refused before image_setup could create the user:\n%s", b)
		}
	}
}

// A host port another process holds made the sandbox fail to start with the fix `boxer up
// --recreate`, which cannot free it. The refusal names the port, and how to find its holder.
func TestAHostPortInUseIsNamed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"[network]\nports = [\""+port+":80\"]\n")
	vmtest.FailVerb(t, "machine start", `Error: failed to bootstrap container (cause: "bind(descriptor:ptr:bytes:): Address already in use) (errno: 48)")`)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	_, err = e.Ensure(true, false)
	var be *Error
	if !errors.As(err, &be) || !strings.Contains(be.Reason, "host port "+port) || !strings.Contains(be.Fix, "lsof -nP -iTCP:"+port) || strings.Contains(be.Fix, "--recreate") {
		t.Fatalf("%v", err)
	}
	// Said once: the runtime's own words for the same port used to follow in parentheses.
	if strings.Count(be.Reason, port) != 1 || strings.Contains(be.Reason, "address already in use") {
		t.Fatalf("the reason repeats itself: %s", be.Reason)
	}
}

// A runtime whose program is not on PATH was "not answering", with a start command for a program
// that is not there; it is said to be missing, with how to install it, on every backend.
func TestAMissingRuntimeIsSaidToBeMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, b := range []vm.Backend{vm.Client{Bin: "smolvm"}, vm.Docker{Bin: "docker"}, vm.Docker{Bin: "podman"}, vm.Apple{Bin: "container"}} {
		be := Unavailable(b, errors.New(`exec: "`+vm.Bin(b)+`": executable file not found in $PATH`))
		if be.Cause != "BACKEND_UNAVAILABLE" || !strings.Contains(be.Reason, "is not installed") || strings.Contains(be.Reason, "answering") ||
			!strings.Contains(be.Fix, "install") {
			t.Errorf("%s: %s / %s", b.Name(), be.Reason, be.Fix)
		}
	}
}
