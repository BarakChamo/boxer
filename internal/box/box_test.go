package box

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func TestRunProvisionsLazilyAndPropagatesExit(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, "setup = [\"echo installing\"]\n"+vmtest.NoWorktreeCheck)
	os.WriteFile(filepath.Join(dir, "bun.lock"), nil, 0o644)
	sub := filepath.Join(dir, "apps", "api")
	os.MkdirAll(sub, 0o755)

	e, err := Resolve(sub, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	if img, why := e.Image(); img != "oven/bun:1-slim" || !strings.Contains(why, "bun.lock") {
		t.Fatalf("image detection: %s %s", img, why)
	}
	if e.GuestWorkdir() != "/workspace/apps/api" {
		t.Fatalf("workdir: %s", e.GuestWorkdir())
	}
	var out bytes.Buffer
	code, err := e.Run([]string{"sh", "-c", "echo ran; exit 7"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out})
	if err != nil || code != 7 || !strings.Contains(out.String(), "ran") {
		t.Fatalf("run: %d %v %q", code, err, out.String())
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	if !strings.Contains(s, "machine create -n "+e.Scope.Key) || !strings.Contains(s, "pack create -I oven/bun:1-slim") || !strings.Contains(s, "--from ") || !strings.Contains(s, "--allow-host registry-1.docker.io") {
		t.Fatalf("create flags:\n%s", s)
	}
	if strings.Count(s, "echo installing") != 1 {
		t.Fatalf("setup should run once:\n%s", s)
	}
	// Second run: VM running, setup marker present, no create.
	code, err = e.Run([]string{"true"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out})
	if err != nil || code != 0 {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(log)
	if strings.Count(string(b), "machine create") != 1 || strings.Count(string(b), "echo installing") != 1 {
		t.Fatalf("second run must reuse:\n%s", b)
	}
	if err := e.Down(); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.Exists(); ok {
		t.Fatal("down should delete")
	}
}

func TestRunRefusesWhenCreateNotAllowed(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "create_on = [\"session_start\"]\n"+vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := e.Run([]string{"true"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out})
	be, ok := err.(*Error)
	if !ok || code != 1 || be.Cause != "NO_SANDBOX" || !strings.Contains(be.Error(), "fix:       boxer up") {
		t.Fatalf("want NO_SANDBOX error, got %d %v", code, err)
	}
	// The refusal names the sandbox both ways: the slug is what a person matches on, the key is
	// what is unique and what --scope takes.
	if !strings.HasPrefix(be.Error(), "boxer: ") || !strings.Contains(be.Error(), "("+e.Scope.Key+", worktree)") || !strings.Contains(be.Error(), "scope:     "+e.Scope.Slug()) {
		t.Fatalf("error contract: %q", be.Error())
	}
}

func TestSetupFailureDeletesVM(t *testing.T) {
	vmtest.Install(t)
	// The image half: a half-built guest is worth throwing away, because the next attempt would
	// otherwise start from a VM in an unknown state.
	dir := vmtest.Repo(t, "image_setup = [\"exit 5\"]\n"+vmtest.NoWorktreeCheck)
	e, _ := Resolve(dir, "", scope.Identity{})
	e.Stderr = &bytes.Buffer{}
	_, err := e.Ensure(true, false)
	be, ok := err.(*Error)
	if !ok || be.Cause != "SETUP_FAILED" {
		t.Fatalf("want SETUP_FAILED, got %v", err)
	}
	if _, exists, _ := e.Exists(); exists {
		t.Fatal("a failed image setup must delete the VM")
	}

	// The worktree half is the opposite: the guest is fine, the worktree is the problem, and
	// throwing away a working VM would make the next attempt slower for no reason.
	other := vmtest.Repo(t, "setup = [\"exit 5\"]\n"+vmtest.NoWorktreeCheck)
	e2, _ := Resolve(other, "", scope.Identity{})
	e2.Stderr = &bytes.Buffer{}
	_, err = e2.Ensure(true, false)
	if be, ok := err.(*Error); !ok || be.Cause != "SETUP_FAILED" {
		t.Fatalf("want SETUP_FAILED, got %v", err)
	}
	if _, exists, _ := e2.Exists(); !exists {
		t.Fatal("a failed worktree setup must leave the VM alone")
	}
	// A setup that failed leaves the sandbox usable: the agent needs it to find out why, and a
	// setup repeated before every command would stop it doing anything else.
	if _, err = e2.Ensure(true, false); err != nil {
		t.Fatalf("a sandbox whose setup failed still runs commands, got %v", err)
	}
	// `boxer up` asks again.
	e2.RetryFailedSetup()
	if _, err = e2.Ensure(true, false); err == nil {
		t.Fatal("up must run the failed setup again")
	}
	// A setup that never finished (interrupted) is run again by the next command.
	setProvisioned(e2.Scope.Key, "")
	if _, err = e2.Ensure(true, false); err == nil {
		t.Fatal("an interrupted setup must run again")
	}
}

func TestRequireWorktree(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"require\"\n")
	_, err := Resolve(dir, "", scope.Identity{})
	be, ok := err.(*Error)
	if !ok || be.Cause != "WORKTREE_REQUIRED" {
		t.Fatalf("want WORKTREE_REQUIRED, got %v", err)
	}
	dir = vmtest.Repo(t, "") // the default is "warn", so a main checkout resolves with a warning
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil || len(e.Warnings) != 1 {
		t.Fatalf("warn default: %v %v", err, e.Warnings)
	}
	// A subdirectory of the main checkout is still the main checkout. It did not used to be:
	// `git rev-parse --git-common-dir` answers relative to the current directory, boxer resolved
	// it against the toplevel instead, and the mismatch it produced read as "this is a linked
	// worktree" — so `require` passed from `src/` and refused from the repository root.
	dir = vmtest.Repo(t, "require_worktree = \"require\"\n")
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Resolve(sub, "", scope.Identity{})
	if be, ok := err.(*Error); !ok || be.Cause != "WORKTREE_REQUIRED" {
		t.Fatalf("from a subdirectory: want WORKTREE_REQUIRED, got %v", err)
	}
}

func TestHarnessOverrideAndInstructions(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\n[harness.gemini-cli]\nmode = \"tool\"\n")
	e, _ := Resolve(dir, "gemini-cli", scope.Identity{})
	if e.Cfg.Mode != "tool" || !strings.Contains(e.Instructions(), "boxer_run tool") {
		t.Fatalf("override: %s\n%s", e.Cfg.Mode, e.Instructions())
	}
	e, _ = Resolve(dir, "claude-code", scope.Identity{})
	if e.Cfg.Mode != "rewrite" || !strings.Contains(e.Instructions(), "transparently") {
		t.Fatal("other harness keeps default")
	}
}

func TestGuestWorkdirThroughSymlinkedCwd(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\n")
	os.MkdirAll(filepath.Join(dir, "apps", "web"), 0o755)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	e, err := Resolve(filepath.Join(link, "apps", "web"), "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if e.GuestWorkdir() != "/workspace/apps/web" {
		t.Fatalf("workdir through symlink: %s", e.GuestWorkdir())
	}
}

func TestConcurrentEnsureCreatesOnce(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\n")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, err := Resolve(dir, "", scope.Identity{})
			if err != nil {
				t.Error(err)
				return
			}
			e.Stderr = &bytes.Buffer{}
			if _, err := e.Ensure(true, false); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	b, _ := os.ReadFile(log)
	if n := strings.Count(string(b), "machine create"); n != 1 {
		t.Fatalf("concurrent Ensure must create once, created %d times:\n%s", n, b)
	}
}

func TestOutsideRepo(t *testing.T) {
	vmtest.Install(t)
	_, err := Resolve(t.TempDir(), "", scope.Identity{})
	if be, ok := err.(*Error); !ok || be.Cause != "NO_REPOSITORY" {
		t.Fatalf("got %v", err)
	}
}

// A bare repository resolves to no toplevel, like a plain directory, but `git init` there is wrong.
func TestBareRepoSaysSo(t *testing.T) {
	vmtest.Install(t)
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	_, err := Resolve(dir, "", scope.Identity{})
	be, ok := err.(*Error)
	if !ok || be.Cause != "NO_REPOSITORY" || !strings.Contains(be.Reason, "bare") || !strings.Contains(be.Fix, "git worktree add") {
		t.Fatalf("got %v", err)
	}
}

func TestCreatePacksImageOncePerHost(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\n")
	for i := 0; i < 2; i++ {
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		e.Stderr = &bytes.Buffer{}
		if _, err := e.Ensure(true, true); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	if strings.Count(s, "pack create") != 1 || strings.Count(s, "machine create") != 2 || strings.Count(s, "--from ") != 2 {
		t.Fatalf("want one pack, two creates from it, log:\n%s", s)
	}
}

func TestHarnessPackSkipsInstallOnNextVM(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\nintegration = \"inside\"\n")
	e, err := Resolve(dir, "claude", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	e.PackHarness()
	image, _ := e.Image()
	side := PackPath(harnessKey(image, "claude", nil))
	if _, err := os.Stat(side); err != nil {
		t.Fatalf("harness pack not written: %v", err)
	}
	e.PackHarness() // already packed: no second stop/pack
	if _, err := e.Ensure(true, true); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	if strings.Count(s, "pack create --from-vm") != 1 || !strings.Contains(s, "--from "+side) || !strings.Contains(s, "--label boxer.pack="+side) {
		t.Fatalf("want one from-vm pack, the recreate from it with a boxer.pack label, log:\n%s", s)
	}
	stale := StalePacks([]vm.Machine{{Labels: map[string]string{"boxer.pack": side}}}, time.Nanosecond, 0)
	if len(stale) != 1 || stale[0] == side {
		t.Fatalf("referenced pack must survive, the image pack is stale: %v", stale)
	}
	if got := StalePacks(nil, 0, 0); got != nil {
		t.Fatalf("idle_timeout never must prune nothing: %v", got)
	}
	if got := StalePacks(nil, time.Hour, 0); got != nil {
		t.Fatalf("fresh packs are not stale: %v", got)
	}
}

func TestWorktreeDetectSharesRepoSandbox(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\n[worktree]\nmanage = \"detect\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil || e.Scope.Isolation != "repo" || len(e.Warnings) != 1 {
		t.Fatalf("detect in main checkout: %v %+v %v", err, e.Scope, e.Warnings)
	}
	wt := filepath.Join(filepath.Dir(dir), "wt")
	cmd := exec.Command("git", "-C", dir, "worktree", "add", "-q", wt, "-b", "wt")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	e, err = Resolve(wt, "", scope.Identity{})
	if err != nil || e.Scope.Isolation != "worktree" || len(e.Warnings) != 0 {
		t.Fatalf("detect in linked worktree: %v %+v %v", err, e.Scope, e.Warnings)
	}
}

func TestUpDetachedSpawnsWithoutWaiting(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\n")
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "boxer")
	// Written aside and moved, so the poll below never reads a half-written file.
	os.WriteFile(script, []byte("#!/bin/sh\nsleep 0.3\necho \"$@\" > "+marker+".tmp && mv "+marker+".tmp "+marker+"\n"), 0o755)
	Executable = func() (string, error) { return script, nil }
	t.Cleanup(func() { Executable = os.Executable })
	e, err := Resolve(dir, "claude-code", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := e.UpDetached(); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("UpDetached waited for the child")
	}
	// Generous: under `go test -race -count=3 ./...` the child once took longer than three seconds
	// to start, and the test failed on a host that was only busy.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if b, err := os.ReadFile(marker); err == nil {
			if !strings.Contains(string(b), "up --harness claude-code") {
				t.Fatalf("child args: %q", b)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("detached child never ran")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Two boxer processes with different lock directories (a harness that strips XDG_STATE_HOME from
// its shell) both try to create the scope; smolvm rejects the second, which must wait, not fail.
func TestCreateWaitsForAConcurrentCreator(t *testing.T) {
	_, _ = vmtest.Install(t)
	dir := vmtest.Repo(t, "require_worktree = \"off\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	// The fake now holds this machine; a second create for the same name is what a racing
	// process sees. create() must return nil once Exists reports the machine.
	if err := e.create(); err != nil {
		t.Fatalf("second create should wait for the existing machine, got %v", err)
	}
}

// R-GUEST-1: the detector table is the whole of image selection when nothing is configured, and
// each row is a promise about a repository somebody has.
func TestImageDetectorTable(t *testing.T) {
	vmtest.Install(t)
	for _, tc := range []struct{ file, image string }{
		{"Gemfile.lock", "ruby:3-slim-bookworm"},
		{"pom.xml", "maven:3-eclipse-temurin-21"},
		{"build.gradle", "gradle:8-jdk21"},
		{"build.gradle.kts", "gradle:8-jdk21"},
		{"bun.lock", "oven/bun:1-slim"},
		{"bun.lockb", "oven/bun:1-slim"},
		{"pnpm-lock.yaml", "node:24-bookworm-slim"},
		{"package-lock.json", "node:24-bookworm-slim"},
		{"yarn.lock", "node:24-bookworm-slim"},
		{"uv.lock", "python:3.12-slim-bookworm"},
		{"requirements.txt", "python:3.12-slim-bookworm"},
		{"pyproject.toml", "python:3.12-slim-bookworm"},
		{"Cargo.lock", "rust:1-slim-bookworm"},
		{"go.sum", "golang:1-alpine"},
		{"go.mod", "golang:1-alpine"},
	} {
		dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
		if err := os.WriteFile(filepath.Join(dir, tc.file), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		if img, why := e.Image(); img != tc.image || !strings.Contains(why, tc.file) {
			t.Errorf("%s: image %s (%s), want %s", tc.file, img, why, tc.image)
		}
	}
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, _ := Resolve(dir, "", scope.Identity{})
	if img, why := e.Image(); img != "debian:bookworm-slim" || !strings.Contains(why, "no lockfile") {
		t.Errorf("no lockfile: %s (%s)", img, why)
	}
	// Configuration wins over detection, and a smolfile wins over an image.
	dir = vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine:3\"\n")
	e, _ = Resolve(dir, "", scope.Identity{})
	if img, why := e.Image(); img != "alpine:3" || !strings.Contains(why, "image from") {
		t.Errorf("configured image: %s (%s)", img, why)
	}
	dir = vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine:3\"\nsmolfile = \"Smolfile\"\n")
	e, _ = Resolve(dir, "", scope.Identity{})
	if img, why := e.Image(); img != "" || !strings.Contains(why, "smolfile") {
		t.Errorf("smolfile wins: %q (%s)", img, why)
	}
}

// Pulls happen in the guest, so the allowlist has to admit the registry the image names — and a
// registry serves its blobs from somewhere else, which is the part that is easy to get wrong.
func TestRegistryHosts(t *testing.T) {
	for _, tc := range []struct {
		image string
		first string
		want  string
	}{
		{"node:24", "registry-1.docker.io", "auth.docker.io"},
		{"library/node:24", "registry-1.docker.io", "production.cloudflare.docker.com"},
		{"ghcr.io/owner/img", "ghcr.io", "pkg-containers.githubusercontent.com"},
		{"mirror.gcr.io/library/node:24", "mirror.gcr.io", "storage.googleapis.com"},
		{"gcr.io/p/img", "gcr.io", "storage.googleapis.com"},
		{"public.ecr.aws/x/img", "public.ecr.aws", "d2glxqk2uabbnd.cloudfront.net"},
		{"registry.example.com:5000/img", "registry.example.com:5000", "registry.example.com:5000"},
	} {
		hosts := registryHosts(tc.image)
		if hosts[0] != tc.first || !slices.Contains(hosts, tc.want) {
			t.Errorf("%s: %v, want %s first and %s present", tc.image, hosts, tc.first, tc.want)
		}
	}
}

// An image setup that fails leaves a half-built guest, which is worth throwing away.
// A worktree setup that fails does not: the guest is fine and the worktree is the problem.
//
// A dropped transport is not an absent marker: read as one, the image setup ran again on a VM
// that had already run it, which for an apt install or a toolchain is minutes.
func TestSetupMarkerProbeDistinguishesTransportFailure(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "image_setup = [\"echo installing\"]\n"+vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	vmtest.FailExecOnce(t, "test -f "+imageSetupMarker)
	_, err = e.imageSetup()
	be, ok := err.(*Error)
	if !ok || be.Cause != "TRANSPORT_FAILED" {
		t.Fatalf("want TRANSPORT_FAILED, got %v", err)
	}
}

// PackHarness stops the VM, packs it and starts it again; a pack that fails says so and leaves the
// VM running, because a caching failure must never cost the caller its sandbox.
func TestPackHarnessReportsFailureAndRestarts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"integration = \"inside\"\n")
	e, err := Resolve(dir, "claude", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e.Stderr = &out
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	vmtest.FailVerb(t, "pack create", "no space left on device")
	e.PackHarness()
	if !strings.Contains(out.String(), "harness cache failed") {
		t.Fatalf("a failed pack must be reported: %q", out.String())
	}
	if m, ok, _ := e.Exists(); !ok || !m.Running() {
		t.Fatalf("the VM must be running again after a failed pack: %+v", m)
	}
	image, _ := e.Image()
	if _, err := os.Stat(PackPath(harnessKey(image, "claude", nil))); err == nil {
		t.Fatal("a failed pack must leave no pack behind")
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "machine stop") || !strings.Contains(string(b), "machine start") {
		t.Fatalf("stop, pack, start:\n%s", b)
	}
}

// StalePacks is what `boxer gc` prunes by; its three rules are idle_timeout, the boxer.pack label,
// and the pack's own mtime.
func TestStalePacks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	used, free := PackPath("used"), PackPath("free")
	for _, p := range []string{used, free} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(free, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(used, old, old); err != nil {
		t.Fatal(err)
	}
	ms := []vm.Machine{{Labels: map[string]string{vm.LabelPrefix + "pack": used}}}
	got := StalePacks(ms, time.Minute, 0)
	if len(got) != 1 || got[0] != free {
		t.Fatalf("only the unreferenced, idle pack is stale: %v", got)
	}
	if got := StalePacks(ms, 0, 0); got != nil {
		t.Fatalf(`idle_timeout = "never" prunes nothing: %v`, got)
	}
	if got := StalePacks(nil, 2*time.Hour, 0); got != nil {
		t.Fatalf("packs younger than the timeout survive: %v", got)
	}
}

// A pack can be truncated: an interrupted pack write leaves a file whose footer is missing, and
// smolvm then fails every create from it with the same I/O error until someone deletes it by
// hand. An empty one is never used; a non-empty broken one is deleted at create time and the
// image pulled instead, so a bad cache entry costs one slow run rather than every run.
func TestUnusablePackIsDeletedAndTheImagePulled(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	image, _ := e.Image()
	side := PackPath(image)
	if err := os.MkdirAll(filepath.Dir(side), 0o755); err != nil {
		t.Fatal(err)
	}
	// Empty: not a pack at all, so it is repacked rather than used.
	if err := os.WriteFile(side, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.packed(image); got != side {
		t.Fatalf("an empty pack must be rewritten, not used: %q", got)
	}

	// Truncated: present and non-empty, and smolvm refuses it.
	if err := os.WriteFile(side, []byte("truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatalf("a broken pack must not fail the run: %v", err)
	}
	if _, err := os.Stat(side); !os.IsNotExist(err) {
		t.Fatalf("the broken pack must be deleted: %v", err)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "machine create") || strings.Count(string(b), "--from "+side) != 1 {
		t.Fatalf("want one create from the pack and a retry without it:\n%s", b)
	}
}

// smolvm takes a local image as well as a registry reference: a `docker save` archive, a rootfs
// directory, or stdin. Nothing is pulled for those, so nothing needs opening in the allowlist —
// and asking for host "." or for Docker Hub, as this used to, is both useless and wider than the
// truth.
func TestLocalImagesNeedNoRegistryHosts(t *testing.T) {
	for _, img := range []string{"./myapp.tar", "../build/rootfs", "/abs/path/image.tar", "~/img.tar", "-"} {
		if !IsLocalImage(img) {
			t.Errorf("%q should be local", img)
		}
		if hosts := registryHosts(img); hosts != nil {
			t.Errorf("%q needs no registry hosts, got %v", img, hosts)
		}
	}
	for _, img := range []string{"alpine", "node:24-bookworm", "ghcr.io/o/i:t", "mirror.gcr.io/library/debian"} {
		if IsLocalImage(img) {
			t.Errorf("%q is a registry reference", img)
		}
		if len(registryHosts(img)) == 0 {
			t.Errorf("%q must open its registry: %v", img, registryHosts(img))
		}
	}
}

// The environment pack caches what changes the *image*: an apt install, a toolchain, a global npm
// package. The first worktree pays for it once and snapshots the result; the second starts from
// that snapshot and runs nothing. Changing a line invalidates it, exactly like a Docker layer.
//
// It deliberately does not cache `setup`, which prepares the worktree — see the test below.
func TestEnvironmentPackSkipsImageSetupOnTheNextWorktree(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	toml := vmtest.NoWorktreeCheck + "image = \"alpine\"\nimage_setup = [\"echo installing-a-toolchain\"]\n"

	first := vmtest.Repo(t, toml)
	e, err := Resolve(first, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	pack := PackPath(EnvKey("alpine", e.Cfg))
	if !packReady(pack) {
		t.Fatalf("the first worktree must leave an environment pack at %s", pack)
	}
	b, _ := os.ReadFile(log)
	if n := strings.Count(string(b), "echo installing-a-toolchain"); n != 1 {
		t.Fatalf("image setup runs once for the first worktree, ran %d times:\n%s", n, b)
	}

	// A second worktree of the same repository: same key, so it is created from that pack and the
	// marker inside it means setup has nothing to do.
	second := vmtest.Repo(t, toml)
	e2, err := Resolve(second, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e2.Stderr = io.Discard
	if _, err := e2.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(log)
	if n := strings.Count(string(b), "echo installing-a-toolchain"); n != 1 {
		t.Fatalf("the second worktree must not repeat image setup, it ran %d times total:\n%s", n, b)
	}
	if !strings.Contains(string(b), "--from "+pack) {
		t.Fatalf("the second VM must be created from the environment pack:\n%s", b)
	}

	// Change a setup line: a different environment, so a different key and a fresh run.
	third := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nimage_setup = [\"echo something-else\"]\n")
	e3, err := Resolve(third, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e3.Stderr = io.Discard
	if _, err := e3.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if EnvKey("alpine", e3.Cfg) == EnvKey("alpine", e.Cfg) {
		t.Fatal("a changed image_setup line must change the key")
	}
	b, _ = os.ReadFile(log)
	if !strings.Contains(string(b), "echo something-else") {
		t.Fatalf("a changed environment runs its own image setup:\n%s", b)
	}
}

// A repository with no image_setup has no environment to cache, and packing an unchanged image
// twice would be waste, not caching.
func TestNoImageSetupMeansNoEnvironmentPack(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	packs := t.TempDir()
	t.Setenv("BOXER_PACKS", packs)
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if p := PackPath(EnvKey("alpine", e.Cfg)); packReady(p) {
		t.Fatalf("no setup, no environment pack: %s", p)
	}
}

// `env` is the project's own configuration and reaches every command, including setup, which is
// where a registry token or a proxy setting is usually needed. `mounts` adds what a project needs
// beside its worktree, usually a dependency cache. Both shape the guest, so both belong in the
// environment key: change either and the old pack no longer applies.
func TestEnvAndMountsReachTheGuestAndTheKey(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	cache := t.TempDir()
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n"+
		"setup = [\"echo setting-up\"]\n"+
		"mounts = [\""+cache+":/root/.cache\"]\n"+
		"[env]\nNODE_ENV = \"test\"\nREGISTRY = \"https://example.invalid\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run([]string{"true"}, RunOpts{Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}

	b, _ := os.ReadFile(log)
	s := string(b)
	if !strings.Contains(s, "-v "+cache+":/root/.cache") {
		t.Fatalf("the extra mount must reach smolvm:\n%s", s)
	}
	// Sorted, so the key and the command line are stable rather than map-ordered.
	if !strings.Contains(s, "-e NODE_ENV=test -e REGISTRY=https://example.invalid") {
		t.Fatalf("env must reach the guest, in a stable order:\n%s", s)
	}
	if !strings.Contains(s, "echo setting-up") || strings.Count(s, "NODE_ENV=test") < 2 {
		t.Fatalf("setup must see the same environment as every other command:\n%s", s)
	}

	// Either one changing is a different environment.
	base := EnvKey("alpine", e.Cfg)
	withEnv := e.Cfg
	withEnv.Env = map[string]string{"NODE_ENV": "production", "REGISTRY": "https://example.invalid"}
	if EnvKey("alpine", withEnv) == base {
		t.Fatal("changing env must change the key")
	}
	withMount := e.Cfg
	withMount.Mounts = append([]string{"/other:/other"}, e.Cfg.Mounts...)
	if EnvKey("alpine", withMount) == base {
		t.Fatal("changing mounts must change the key")
	}
	// Order is not meaning: the same mounts listed differently are the same environment.
	reordered := e.Cfg
	reordered.Mounts = []string{cache + ":/root/.cache"}
	if EnvKey("alpine", reordered) != base {
		t.Fatal("reordering the same mounts must not change the key")
	}
}

// A ~ in the host half of a mount is where a dependency cache usually lives, and smolvm does no
// shell expansion.
func TestMountsExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	if got := expandMount("~/.cache/pip:/root/.cache/pip"); got != filepath.Join(home, ".cache/pip")+":/root/.cache/pip" {
		t.Fatalf("got %q", got)
	}
	for _, m := range []string{"/abs:/guest", "rel:/guest", "/abs:/guest:ro"} {
		if got := expandMount(m); got != m {
			t.Fatalf("%q must be left alone, got %q", m, got)
		}
	}
}

// `start` is how a service runs: setup installs it, start launches it detached, ready waits for
// it. The start marker lives in memory-backed /tmp on purpose — a restarted VM has no processes
// and must launch them again — while the setup marker is durable, because what is installed
// survives.
func TestStartAndReady(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n"+
		"start = [\"echo serving\"]\nready = \"true\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	if launches(s) != 1 || !strings.Contains(s, "echo serving") {
		t.Fatalf("a start command must be launched detached:\n%s", s)
	}
	if !strings.Contains(s, startMarker) {
		t.Fatalf("the start marker must be written:\n%s", s)
	}

	// A second Ensure on the same running VM starts nothing again.
	before := strings.Count(s, "HUP;")
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(log)
	if after := strings.Count(string(b), "HUP;"); after != before {
		t.Fatalf("services start once per running VM: %d then %d", before, after)
	}
}

// start and ready see the same environment as setup and boxer run. They once got none of it, so
// a dev server that read DATABASE_URL from [env], or a key from `secrets`, started without it.
func TestStartAndReadyGetTheEnvironment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	t.Setenv("BOXER_TEST_SECRET", "s3cret")
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n"+
		"secrets = [\"BOXER_TEST_SECRET\"]\nstart = [\"echo serving\"]\nready = \"true\"\n[env]\nDATABASE_URL = \"postgres://db\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	for _, line := range strings.Split(string(b), "\n") {
		isStart := strings.Contains(line, "HUP;")
		isReady := strings.Contains(line, "machine exec") && strings.HasSuffix(strings.TrimSpace(line), " true")
		if !isStart && !isReady {
			continue
		}
		if !strings.Contains(line, "DATABASE_URL=postgres://db") || !strings.Contains(line, "BOXER_TEST_SECRET") {
			t.Errorf("a start or ready exec is missing [env] or secrets:\n%s", line)
		}
		if strings.Contains(line, "s3cret") {
			t.Errorf("a secret value reached argv:\n%s", line)
		}
	}
	if !strings.Contains(string(b), "HUP;") {
		t.Fatalf("no start exec logged:\n%s", b)
	}
}

// image_setup installs system packages, so it runs as root whatever the image's USER or `user` is.
func TestImageSetupRunsAsRoot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nuser = \"node\"\nimage_setup = [\"echo installing-system-packages\"]\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	found := false
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, "installing-system-packages") || strings.Contains(line, "image-setup-done") {
			found = true
			if !strings.Contains(line, "-u 0") {
				t.Errorf("an image_setup step did not run as root:\n%s", line)
			}
		}
	}
	if !found {
		t.Fatalf("no image_setup exec logged:\n%s", b)
	}
}

// A sandbox that never becomes ready must fail with a reason and the service's own last words,
// not hang, pretend to be up, or send the reader looking for a log file.
func TestReadyTimesOutWithSomewhereToLook(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nready = \"false\"\nready_timeout = \"1s\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	_, err = e.Ensure(true, false)
	be, ok := err.(*Error)
	if !ok || be.Cause != "NOT_READY" {
		t.Fatalf("want NOT_READY, got %v", err)
	}
	if !strings.Contains(be.Fix, "`ready`") {
		t.Fatalf("the fix must point at what to change: %q", be.Fix)
	}
	// The reason carries what the service printed, because that is the whole diagnosis. (The fake
	// runs `tail` on the host, so the content here is whatever that returns; what this pins is
	// that boxer asks for it at all.)
	if !strings.Contains(be.Reason, "never became ready") {
		t.Fatalf("the reason must say what failed: %q", be.Reason)
	}
}

// A restarted VM has no processes: the start marker is in the guest's memory-backed /tmp precisely
// so that a stop clears it and the services launch again, while the setup marker is durable
// because what is installed survives.
func TestServicesRestartAfterAStopButSetupDoesNot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n"+
		"setup = [\"echo installing\"]\nstart = [\"echo serving\"]\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if err := e.VM.Stop(e.Scope.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	s := string(b)
	if n := strings.Count(s, "echo installing"); n != 1 {
		t.Fatalf("setup survives a restart, ran %d times:\n%s", n, s)
	}
	if n := launches(s); n != 2 {
		t.Fatalf("services must start again after a restart, started %d times:\n%s", n, s)
	}
}

// Age is not the only way a pack cache grows. An environment that changes often leaves one pack
// per version, every one of them younger than the idle timeout and none of them referenced, so a
// count bound is what actually holds the cache down.
func TestStalePacksBoundsTheCacheByCountAsWellAsAge(t *testing.T) {
	packs := t.TempDir()
	t.Setenv("BOXER_PACKS", packs)
	now := time.Now()
	var paths []string
	for i := 0; i < 5; i++ {
		p := filepath.Join(packs, fmt.Sprintf("p%d.smolmachine", i))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		// p0 newest, p4 oldest.
		age := now.Add(-time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, age, age); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	// Nothing is old enough to be idle-stale, and no count bound: nothing is reclaimed.
	if got := StalePacks(nil, time.Hour, 0); len(got) != 0 {
		t.Fatalf("young, unbounded: %v", got)
	}
	// Keep the two newest: the other three go, oldest included.
	got := StalePacks(nil, time.Hour, 2)
	if len(got) != 3 {
		t.Fatalf("keep_last = 2 of 5 leaves 3 stale: %v", got)
	}
	for _, p := range got {
		if p == paths[0] || p == paths[1] {
			t.Fatalf("the newest packs must survive: %v", got)
		}
	}
	// A referenced pack is never stale, whatever the count says.
	ms := []vm.Machine{{Labels: map[string]string{vm.LabelPrefix + "pack": paths[4]}}}
	for _, p := range StalePacks(ms, time.Hour, 1) {
		if p == paths[4] {
			t.Fatal("a pack a machine is using must never be reclaimed")
		}
	}
}

// Dropping the cached environment is what `boxer up --rebuild` does, and it has to be safe to call
// when there is nothing to drop.
func TestDropEnvPack(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nimage_setup = [\"echo adding-a-toolchain\"]\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard

	if got, err := e.DropEnvPack(); err != nil || got != "" {
		t.Fatalf("nothing cached yet: %q %v", got, err)
	}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	pack := PackPath(EnvKey("alpine", e.Cfg))
	got, err := e.DropEnvPack()
	if err != nil || got != pack {
		t.Fatalf("drop: %q %v", got, err)
	}
	if packReady(pack) {
		t.Fatal("the pack must be gone")
	}
	// A repository with no image_setup has no environment to drop.
	plain := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n")
	e2, err := Resolve(plain, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e2.DropEnvPack(); err != nil || got != "" {
		t.Fatalf("no image_setup, nothing to drop: %q %v", got, err)
	}
}

// The bug this split exists to prevent, kept as a test because it is subtle and expensive.
//
// `setup` usually installs dependencies *into the worktree* — node_modules, .venv — and the
// worktree is mounted from the host, so no pack can contain it. The first cut cached setup along
// with the image: a second worktree then started from that pack, found the marker, skipped the
// install, and had no dependencies at all. The flow evaluation caught it as a dev server that
// could not start.
func TestASecondWorktreeStillPreparesItself(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	toml := vmtest.NoWorktreeCheck + "image = \"alpine\"\n" +
		"image_setup = [\"echo adding-a-toolchain\"]\n" +
		"setup = [\"echo installing-into-the-worktree\"]\n"

	for i, dir := range []string{vmtest.Repo(t, toml), vmtest.Repo(t, toml)} {
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		e.Stderr = io.Discard
		if _, err := e.Ensure(true, false); err != nil {
			t.Fatalf("worktree %d: %v", i, err)
		}
	}

	b, _ := os.ReadFile(log)
	s := string(b)
	if n := strings.Count(s, "echo adding-a-toolchain"); n != 1 {
		t.Fatalf("the image half is cached: ran %d times, want 1:\n%s", n, s)
	}
	if n := strings.Count(s, "echo installing-into-the-worktree"); n != 2 {
		t.Fatalf("each worktree prepares itself: ran %d times, want 2:\n%s", n, s)
	}
}

// And the same worktree does not repeat it, including after its VM is recreated: the work landed
// in the worktree, which outlives the VM.
func TestTheSameWorktreePreparesItselfOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nsetup = [\"echo preparing\"]\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Ensure(true, true); err != nil { // recreate the VM
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if n := strings.Count(string(b), "echo preparing"); n != 1 {
		t.Fatalf("a recreated VM must not repeat the worktree's own setup: %d times", n)
	}
	// Changing the setup list is a different preparation, so it runs again.
	changed := Resolve
	e2, err := changed(vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nsetup = [\"echo preparing-differently\"]\n"), "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e2.Stderr = io.Discard
	if _, err := e2.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(log)
	if !strings.Contains(string(b), "echo preparing-differently") {
		t.Fatal("a changed setup list runs")
	}
}

// Exit 137 is the guest's out-of-memory killer, and it is what a person meets when several
// sandboxes run `npm install` at once. "exit 137" teaches nothing; the fix is more memory or fewer
// sandboxes, so the error says that.
func TestSetupOutOfMemoryExplainsItself(t *testing.T) {
	e := &Env{Cfg: config.Config{Memory: "4G"}}
	oom := e.setupError("setup", "`setup`", 137, "npm install", refusal{})
	if !strings.Contains(oom.Reason, "out of memory") {
		t.Fatalf("reason: %q", oom.Reason)
	}
	if !strings.Contains(oom.Fix, "memory") || !strings.Contains(oom.Fix, "4G") {
		t.Fatalf("the fix must name the current allocation: %q", oom.Fix)
	}
	other := e.setupError("setup", "`setup`", 1, "npm install", refusal{})
	if strings.Contains(other.Reason, "out of memory") {
		t.Fatalf("an ordinary failure is not an OOM: %q", other.Reason)
	}
	// A lockfile that disagrees with package.json is no fault of the setup list.
	if !strings.HasPrefix(other.Fix, "correct what the command reports, or change the `setup` list") {
		t.Errorf("the fix blames the list: %q", other.Fix)
	}
}

// boxer.toml is committed, so every worktree of a repository asks for the same host port. The
// second one to start would fail with a message about a busy address rather than about worktrees,
// which is the wrong end of the problem. "auto:<guest>" asks for a free one instead, and the
// mapping is recorded on the machine so a person can find out where their server is.
// A stopped sandbox holds its port in a label with nothing listening, so the operating system may
// offer it again. Its owner would fail to start, or its URL would route to the newcomer.
func TestAutomaticPortsSkipStoppedSandboxes(t *testing.T) {
	old := freePort
	t.Cleanup(func() { freePort = old })
	offers := []string{"4000", "4000", "4001"}
	freePort = func() (string, error) { p := offers[0]; offers = offers[1:]; return p, nil }
	_, chosen, err := allocatePorts([]string{"auto:3000"}, map[string]bool{"4000": true})
	if err != nil || chosen["3000"] != "4001" {
		t.Fatalf("a port another sandbox holds must be passed over: %v %v", chosen, err)
	}
}

// Only "auto:" forwards were recorded, so status, url and MCP showed none for `ports =
// ["18089:80"]` while it was published, and an "auto:" could be handed a fixed forward's port.
func TestFixedPortsAreRecordedAndNotReoffered(t *testing.T) {
	old := freePort
	t.Cleanup(func() { freePort = old })
	offers := []string{"18089", "4001"}
	freePort = func() (string, error) { p := offers[0]; offers = offers[1:]; return p, nil }
	spec := []string{"18089:80", "127.0.0.1:9000-9001:3000-3001", "[::1]:7000:70", "5000:50/udp", "6000", "auto:8080"}
	_, chosen, err := allocatePorts(spec, map[string]bool{})
	want := map[string]string{"80": "18089", "3000": "9000", "3001": "9001", "70": "7000", "8080": "4001"}
	if err != nil || !maps.Equal(chosen, want) {
		t.Fatalf("got %v %v, want %v", chosen, err, want)
	}
}

func TestAutomaticPortsDoNotCollide(t *testing.T) {
	fixed, chosen, err := allocatePorts([]string{"8080:80", "auto:3000"}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if fixed[0] != "8080:80" {
		t.Fatalf("a fixed mapping is left alone: %v", fixed)
	}
	host := chosen["3000"]
	if host == "" || !strings.HasSuffix(fixed[1], ":3000") || !strings.HasPrefix(fixed[1], host) {
		t.Fatalf("the resolved mapping must use the chosen host port: %v %v", fixed, chosen)
	}
	// Two allocations in a row must differ, or concurrent worktrees would collide again.
	_, second, err := allocatePorts([]string{"auto:3000"}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if second["3000"] == host {
		t.Fatalf("two allocations returned the same port %s", host)
	}
	// And the mapping survives onto the machine, which is how `status` reports it.
	m := vm.Machine{Labels: map[string]string{vm.LabelPrefix + "port.3000": host, vm.LabelPrefix + "scope": "sb-x"}}
	if got := PortsOf(m); got["3000"] != host {
		t.Fatalf("PortsOf: %v", got)
	}
	if PortsOf(vm.Machine{Labels: map[string]string{vm.LabelPrefix + "scope": "sb-x"}}) != nil {
		t.Fatal("a machine with no forwarded ports reports none")
	}
}

// A forwarded secret must reach the guest without ever appearing in an argument vector: `-e
// KEY=value` would put every token boxer forwards into the command line that `ps` shows to every
// other process on the host. smolvm's --secret-env passes the name and reads the value itself.
func TestForwardedSecretsNeverReachTheArgv(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, "secrets = [\"NPM_TOKEN\"]\nenv_passthrough = [\"CI\"]\n"+vmtest.NoWorktreeCheck)
	t.Setenv("NPM_TOKEN", "s3cr3t-value")
	t.Setenv("CI", "1")

	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = &bytes.Buffer{}
	var out bytes.Buffer
	if code, err := e.Run([]string{"sh", "-c", "echo $NPM_TOKEN"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out}); err != nil || code != 0 {
		t.Fatalf("run: %d %v", code, err)
	}
	if !strings.Contains(out.String(), "s3cr3t-value") {
		t.Fatalf("the guest must see the value: %q", out.String())
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "--secret-env NPM_TOKEN=NPM_TOKEN") || !strings.Contains(string(b), "--secret-env CI=CI") {
		t.Fatalf("secrets must be passed by name:\n%s", b)
	}
	if strings.Contains(string(b), "s3cr3t-value") {
		t.Fatalf("a secret value must never reach the argv:\n%s", b)
	}
}

// A command that fails under an allowlist usually failed because of the allowlist, and the guest
// cannot say so: it saw a connect error with no policy in it. The machine remembers denials from
// every earlier command too, and smolvm stamps each one when it is first read out rather than when
// it happened, so an old refusal read for the first time carries this command's time. The message
// has to mean "during this command" all the same.
func TestFailedRunNamesTheDeniedHost(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	e.Stderr = &errOut
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	// Every event carries the same stamp, now, as smolvm gives events it has not been asked for.
	events := func(dests ...string) string {
		var evs []string
		for _, d := range dests {
			evs = append(evs, `{"timestamp":"`+time.Now().UTC().Format(time.RFC3339)+`","operation":"resolve","dest":"`+d+`"}`)
		}
		return "[" + strings.Join(evs, ",") + "]"
	}
	// The command is refused on its way out: the fake runs it on the host, so it can add to the
	// machine's record exactly as a real refusal would, after the command started. The pause is
	// the guest's own start-up, which the mark is read during.
	refusedBy := func(dests ...string) []string {
		return []string{"sh", "-c", "sleep 0.5; printf '%s' '" + events(dests...) + "' > \"$FAKE_STATE.egress\"; exit 1"}
	}
	vmtest.SetEgress(t, events("ancient.example.com"))
	var out bytes.Buffer
	if code, _ := e.Run(refusedBy("ancient.example.com", "registry.npmjs.org"), RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut}); code != 1 {
		t.Fatalf("exit: %d", code)
	}
	if !strings.Contains(errOut.String(), "registry.npmjs.org") || !strings.Contains(errOut.String(), "network.allow_hosts") {
		t.Fatalf("the denied host and its fix must be named:\n%s", errOut.String())
	}
	if strings.Contains(errOut.String(), "ancient.example.com") {
		t.Fatalf("an earlier command's denial, stamped now, must not be blamed on this command:\n%s", errOut.String())
	}
	// A failure with nothing new refused names nothing, however recent the record's stamps.
	errOut.Reset()
	if code, _ := e.Run([]string{"false"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut}); code != 1 {
		t.Fatal("expected failure")
	}
	if strings.Contains(errOut.String(), "allowlist refused") {
		t.Fatalf("no denial happened during this command:\n%s", errOut.String())
	}
	// doctor asks what is wrong here, not what went wrong in one command, so it takes the lot.
	if hosts := DeniedHosts(e.VM, e.Scope.Key, e.Cfg); len(hosts) != 2 || hosts[0] != "registry.npmjs.org" || hosts[1] != "ancient.example.com" {
		t.Fatalf("the whole history, newest first: %v", hosts)
	}
	// A run that succeeded says nothing: a denied side-channel on a passing command is noise.
	errOut.Reset()
	if code, _ := e.Run([]string{"sh", "-c", "printf '%s' '" + events("a.example.com", "b.example.com", "c.example.com") + "' > \"$FAKE_STATE.egress\""},
		RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut}); code != 0 {
		t.Fatal("expected success")
	}
	if strings.Contains(errOut.String(), "example.com") {
		t.Fatalf("a passing command must stay quiet:\n%s", errOut.String())
	}
}

// smolvm returns the most recent denials, so a long record can have lost its oldest entries
// between the mark and the end of the command. What is new is what follows the overlap.
func TestNewEgressFindsTheOverlap(t *testing.T) {
	ev := func(dests ...string) []vm.EgressEvent {
		var out []vm.EgressEvent
		for _, d := range dests {
			out = append(out, vm.EgressEvent{Operation: "connect", Dest: d})
		}
		return out
	}
	full := func(d string) []vm.EgressEvent { return slices.Repeat(ev(d), egressLimit) }
	for _, c := range []struct {
		before, after, want []vm.EgressEvent
		maybe               bool
	}{
		// Fifty refusals of one host, and fifty more: the two capped lists are equal, and the
		// command's refusals were reported as none. The newest is named, as only possibly this
		// command's: it may have caused none.
		{full("api.example.com:443"), full("api.example.com:443"), ev("api.example.com:443"), true},
		{nil, ev("a"), ev("a"), false},
		{ev("a", "b"), ev("a", "b"), nil, false},
		{ev("a", "b"), ev("a", "b", "b"), ev("b"), false},
		{ev("a", "b", "c"), ev("b", "c", "d"), ev("d"), false}, // the oldest dropped off the front
		{ev("a"), ev("x", "y"), ev("x", "y"), false},           // nothing in common: all of it is new
	} {
		got, maybe := newEgress(c.before, c.after)
		if (len(got) != 0 || len(c.want) != 0) && !slices.Equal(got, c.want) || maybe != c.maybe {
			t.Errorf("newEgress(%v, %v) = %v %v, want %v %v", c.before, c.after, got, maybe, c.want, c.maybe)
		}
	}
}

// A refusal boxer can only guess at is worded as one, in run's line and in setup's refusal.
func TestAGuessedRefusalSaysMay(t *testing.T) {
	e := &Env{}
	r := refusal{hosts: []string{"api.example.com"}, maybe: true}
	if got := e.setupError("setup", "`setup`", 1, "npm ci", r).Reason; !strings.Contains(got, "may have refused api.example.com") || strings.Contains(got, "because") {
		t.Fatalf("setup: %q", got)
	}
	r.maybe = false
	if got := e.setupError("setup", "`setup`", 1, "npm ci", r).Reason; !strings.Contains(got, "because the egress allowlist refused api.example.com") {
		t.Fatalf("setup, certain: %q", got)
	}
}

// smolvm keeps its machine records in SQLite, so several `boxer up` calls arriving together — the
// ordinary case for one sandbox per worktree — lose a race with "database is locked". That error
// says nothing about the request, and boxer used to read it as a corrupt environment pack: it
// deleted the pack every parallel provision was about to boot from and pulled the image from the
// registry instead. Four parallel provisions measured 27s each rather than 2.7s, and the pack had
// to be rebuilt afterwards. Two things are asserted here because either alone lets it back in:
// the create is retried, and the pack survives.
func TestAStoreLockNeitherFailsTheCreateNorCondemnsThePack(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e.Stderr = &out

	// Let boxer build and name its own pack rather than deriving the path here: the key is an
	// implementation detail, and a test that recomputes it tests the recomputation.
	if _, err = e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	packs, _ := filepath.Glob(filepath.Join(PackDir(), "*.smolmachine"))
	if len(packs) != 1 {
		t.Fatalf("want one pack after the first provision, got %v", packs)
	}
	pack := packs[0]
	if err := e.deleteVM(); err != nil {
		t.Fatal(err)
	}

	// Now provision again with the store refusing the first three creates.
	if err := os.Truncate(log, 0); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	vmtest.LockVerb(t, "machine create", 3)
	if _, err = e.Ensure(true, false); err != nil {
		t.Fatalf("a locked store must be waited out, not reported: %v", err)
	}
	if _, err := os.Stat(pack); err != nil {
		t.Fatalf("the pack must survive a lock error: %v", err)
	}
	if strings.Contains(out.String(), "cached image unusable") {
		t.Fatalf("a lock error must not be blamed on the pack: %q", out.String())
	}
	b, _ := os.ReadFile(log)
	if n := strings.Count(string(b), "machine create"); n < 4 {
		t.Fatalf("want the create retried past the lock, saw %d attempts:\n%s", n, b)
	}
	// And every attempt must still have booted from the pack rather than pulling the image.
	if !strings.Contains(string(b), "--from "+pack) {
		t.Fatalf("the retried create must still boot from the pack\nwant --from %s\ngot:\n%s", pack, b)
	}
}

// An install that fails under the allowlist fails because of it, and npm cannot say so: it reports
// ENOTFOUND for a host it was never allowed to resolve. A setup failure used to send the person to
// rewrite a setup list that was fine; it now names the refused host and the line that fixes it.
func TestSetupFailureNamesTheRefusedHost(t *testing.T) {
	vmtest.Install(t)
	// The step is refused as it runs, after an earlier refusal that is not its own; both carry the
	// same stamp, as smolvm gives every event it has not read out before.
	ev := func(dest string) string {
		return `{"timestamp":"` + time.Now().UTC().Format(time.RFC3339) + `","operation":"resolve","dest":"` + dest + `"}`
	}
	step := "sleep 0.5; printf '%s' '[" + ev("ancient.example.com") + "," + ev("registry.npmjs.org") + "]' > \"$FAKE_STATE.egress\"; false"
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"setup = ["+strconv.Quote(step)+"]\n")
	vmtest.SetEgress(t, "["+ev("ancient.example.com")+"]")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	_, err = e.Ensure(true, false)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "SETUP_FAILED" {
		t.Fatalf("want SETUP_FAILED, got %v", err)
	}
	if !strings.Contains(be.Reason, "allowlist refused registry.npmjs.org:") || !strings.Contains(be.Fix, `add "registry.npmjs.org" to network.allow_hosts`) {
		t.Fatalf("reason %q fix %q", be.Reason, be.Fix)
	}
}

// Packing the harness stops the machine, which empties the guest's /tmp and ends every service
// `start` launched. The first `boxer shell` on a host used to leave the dev server dead; the
// matrix saw inside cells lose their server on the first round only, which read as a flake for
// three runs. Services come back after the pack.
func TestPackHarnessRestartsServices(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"integration = \"inside\"\nstart = [\"echo serving\"]\nready = \"true\"\n")
	e, err := Resolve(dir, "claude", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	e.PackHarness()
	b, _ := os.ReadFile(log)
	if n := launches(string(b)); n != 2 {
		t.Fatalf("the service must be launched again after the pack stopped the machine, launched %d times:\n%s", n, b)
	}
}

// `boxer pack save` stops the machine to snapshot it, which ended the dev server the same way.
func TestSavePackRestartsServices(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"start = [\"echo serving\"]\nready = \"true\"\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SavePack("keep"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if n := launches(string(b)); n != 2 {
		t.Fatalf("the service must be launched again after the snapshot, launched %d times:\n%s", n, b)
	}
}

// --rebuild re-runs setup even when there is no environment pack to drop: on docker, podman and
// Apple container, or with no image_setup. The setup record was once cleared only with a pack.
func TestRebuildClearsTheSetupRecordWithoutAPack(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nsetup = [\"echo installing\"]\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	marker := setupMarkerPath(e.Scope.Root, e.Scope.Key, e.Cfg)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("setup should have left its record: %v", err)
	}
	if _, err := e.DropEnvPack(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a rebuild with no pack kept the setup record, so setup would not run again")
	}
}

// A Rails or Spring app with a package.json for its assets gets its server's language, not Node.
func TestServerLanguageWinsOverAssetLockfiles(t *testing.T) {
	vmtest.Install(t)
	for _, tc := range []struct{ lock, image string }{{"Gemfile.lock", "ruby:3-slim-bookworm"}, {"pom.xml", "maven:3-eclipse-temurin-21"}} {
		dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
		for _, f := range []string{tc.lock, "package-lock.json"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		if img, _ := e.Image(); !strings.HasSuffix(img, tc.image) {
			t.Errorf("%s with package-lock.json: got %s, want %s", tc.lock, img, tc.image)
		}
	}
}

// A secret the repository declares but the host does not set is named once, not dropped silently.
func TestUnsetSecretIsNamedOnce(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"secrets = [\"BOXER_UNSET_SECRET_X\"]\n")
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	e.Stderr = &errOut
	e.HostSecrets()
	e.HostSecrets()
	if n := strings.Count(errOut.String(), "BOXER_UNSET_SECRET_X is not set"); n != 1 {
		t.Fatalf("want the missing secret named once, got %d:\n%s", n, errOut.String())
	}
}

// launches counts the start services launched, from the fake's log: one line per launch, however
// the command itself is quoted inside the supervisor.
func launches(log string) int { return strings.Count(log, "mkdir -p "+serviceDir+" && sh -c") }

// A harness pack is taken after image_setup ran, so another repository's sandbox may boot from it
// only when its image_setup is the same: otherwise it would inherit these packages and skip its own.
func TestHarnessPackIsNotSharedAcrossImageSetups(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	vmtest.Install(t)
	a := vmtest.Repo(t, "require_worktree = \"off\"\nintegration = \"inside\"\nimage_setup = [\"echo a-tools\"]\n")
	ea, _ := Resolve(a, "claude", scope.Identity{})
	ea.Stderr = &bytes.Buffer{}
	if _, err := ea.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	ea.PackHarness()
	image, _ := ea.Image()
	if ea.harnessPack(image) == "" {
		t.Fatal("repository a must have a harness pack")
	}
	b := vmtest.Repo(t, "require_worktree = \"off\"\nintegration = \"inside\"\nimage_setup = [\"echo b-tools\"]\n")
	eb, _ := Resolve(b, "claude", scope.Identity{})
	if got := eb.harnessPack(image); got != "" {
		t.Fatalf("repository b, with other image_setup, would boot a's harness pack %s", got)
	}
}

// A worktree of a bare repository reads no configuration from the directory the bare repository
// sits in: the parent of proj.git is not the repository's, and its boxer.toml is someone else's.
func TestBareRepositoryWorktreeReadsNothingBesideIt(t *testing.T) {
	vmtest.Install(t)
	parent := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	seed := filepath.Join(parent, "seed")
	_ = os.MkdirAll(seed, 0o755)
	git(seed, "init", "-q")
	_ = os.WriteFile(filepath.Join(seed, "f"), []byte("x"), 0o644)
	git(seed, "add", "f")
	git(seed, "commit", "-qm", "i")
	git(parent, "clone", "-q", "--bare", seed, "proj.git")
	git(filepath.Join(parent, "proj.git"), "worktree", "add", "-q", filepath.Join(parent, "wt"))
	if err := os.WriteFile(filepath.Join(parent, "boxer.toml"), []byte("image = \"not-this-repos\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, err := Resolve(filepath.Join(parent, "wt"), "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if e.Cfg.Image == "not-this-repos" {
		t.Fatal("read the boxer.toml beside the bare repository")
	}
}

// A worktree whose backend changed still has its sandbox on the old one, running where nothing on
// the new backend sees it: the create says so and how to remove it.
func TestASandboxLeftOnAnotherBackendIsNamed(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, _ := Resolve(dir, "", scope.Identity{})
	setCreatedOn(e.Scope.Key, "podman")
	var errb bytes.Buffer
	e.Stderr = &errb
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errb.String(), "BOXER_BACKEND=podman boxer down") {
		t.Fatalf("no warning:\n%s", errb.String())
	}
	if got := strings.Join(createdOn(e.Scope.Key), " "); got != "podman "+e.VM.Name() {
		t.Fatalf("the record names %q, want both backends", got)
	}
	// Once the new sandbox is down the old one is still running, and still named: the record held
	// one backend, which the new one's create overwrote.
	if err := e.Down(); err != nil {
		t.Fatal(err)
	}
	if got := e.LeftOn(); got != "podman" {
		t.Fatalf("after the new sandbox went, LeftOn is %q", got)
	}
	// Removing the old one ends the warning, and the record with it.
	ForgetScope(e.Scope.Key, "podman")
	if got := e.LeftOn(); got != "" {
		t.Fatalf("LeftOn %q after the old sandbox was removed", got)
	}
	if _, err := os.Stat(filepath.Join(stateRoot(), "backend", e.Scope.Key)); err == nil {
		t.Fatal("an empty record was left behind")
	}
}

// Two sandboxes can share a two-word name; the name is refused rather than taken to mean the
// first one listed, which down --scope would then have deleted.
func TestAnAmbiguousTwoWordNameIsRefused(t *testing.T) {
	client, _ := vmtest.Install(t)
	seen := map[string]string{}
	var a, b string
	for i := 0; a == ""; i++ {
		k := fmt.Sprintf("sb-%012x", i)
		if prev, ok := seen[scope.Slug(k)]; ok {
			a, b = prev, k
		}
		seen[scope.Slug(k)] = k
	}
	for _, k := range []string{a, b} {
		if err := client.Create(vm.CreateSpec{Name: k, Image: "alpine", Labels: map[string]string{vm.LabelPrefix + "scope": k}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ResolveName(client, scope.Slug(a)); err == nil || !strings.Contains(err.Error(), a) || !strings.Contains(err.Error(), b) {
		t.Fatalf("want a refusal naming both keys, got %v", err)
	}
	if got, err := ResolveName(client, a); err != nil || got != a {
		t.Fatalf("a key still resolves: %q %v", got, err)
	}
}

// boxer's own git does not run commands a repository's config names: in a main checkout the
// sandbox can write .git/config, and a planted core.fsmonitor ran on the host on every command.
func TestBoxersGitRunsNothingTheRepositoryNames(t *testing.T) {
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	ran := filepath.Join(t.TempDir(), "ran")
	for _, kv := range [][2]string{{"core.fsmonitor", "touch " + ran}, {"core.pager", "touch " + ran}} {
		if out, err := exec.Command("git", "-C", dir, "config", kv[0], kv[1]).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	gitState(dir)
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("boxer's git status ran a command the repository's config named")
	}
}

// A setting the backend takes only at create, changed under a running sandbox, is named with the
// fix rather than silently ignored, and the worktree is still reported where it really is.
func TestAChangedCreateTimeSettingIsNamed(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	e.Stderr = &errb
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errb.String(), "changed") {
		t.Fatalf("a fresh sandbox has drifted: %s", errb.String())
	}
	was := e.MountAt()
	e2, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e2.Stderr = &errb
	e2.Cfg.Network.Mode = "off"
	e2.Cfg.MountAt = "/src"
	if _, err := e2.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errb.String(), "differs from the one this sandbox was created with (mount_at, network)") || !strings.Contains(errb.String(), "fix: boxer up --recreate") {
		t.Fatalf("no drift warning:\n%s", errb.String())
	}
	if e2.MountAt() != was {
		t.Fatalf("the worktree is reported at %s, but it is mounted at %s", e2.MountAt(), was)
	}
	errb.Reset()
	if _, err := e2.Ensure(true, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errb.String(), "changed") || e2.MountAt() != "/src" {
		t.Fatalf("after --recreate: %s at %s", errb.String(), e2.MountAt())
	}
}

// A run ended by SIGTERM stops the command in the guest, which the runtime's own exec never did,
// and exits as a shell would: 128 plus the signal, with a boxer line saying what happened.
func TestAnInterruptedRunStopsTheGuestCommand(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	var out, errb bytes.Buffer
	// The fake runs the command in place of smolvm, so its parent is this process: the TERM it
	// sends is the one a person would.
	code, err := e.Run([]string{"sh", "-c", "kill -TERM $PPID; exec sleep 5"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
	if err != nil || code != 128+15 {
		t.Fatalf("want 143 and no error, got %d %v\n%s", code, err, errb.String())
	}
	if !strings.Contains(errb.String(), "boxer: interrupted; stopped the command in the sandbox") {
		t.Fatalf("stderr: %s", errb.String())
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "-e BOXER_RUN=") || !strings.Contains(string(b), "boxer-stop BOXER_RUN=") {
		t.Fatalf("the command was not marked, or not stopped by its mark:\n%s", b)
	}
}

// A sandbox stopped between the check and the command (a `boxer down` in another terminal) is a
// refusal with a cause, not smolvm's raw "Use 'smolvm machine start'".
func TestARunWhoseSandboxStoppedIsARefusal(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	vmtest.FailVerb(t, "machine exec", "machine '"+e.Scope.Key+"' is not running. Use 'smolvm machine start'")
	_, err = e.Run([]string{"true"}, RunOpts{Stdin: strings.NewReader("")})
	var be *Error
	if !errors.As(err, &be) || be.Cause != "NO_SANDBOX" || !strings.HasPrefix(err.Error(), "boxer: ") {
		t.Fatalf("want NO_SANDBOX, got %v", err)
	}
}

// `boxer up` interrupted while it caches the image stops there, rather than pulling instead, and
// leaves no state for the sandbox it never made: no pack lock, no last-used stamp, no scope lock.
func TestAnInterruptedFirstUpLeavesNothing(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	t.Setenv("FAKE_PACK_SLEEP", "2")
	// The signal is sent once smolvm's pack machine exists, as the vm package's own test does.
	// The pack lock appears before the sweep of old pack machines, and a signal sent then, on a
	// slow host, once arrived before Pack caught it and ended the test binary.
	vms := t.TempDir()
	t.Setenv("FAKE_PACK_VMS", vms)
	done := make(chan error, 1)
	go func() {
		_, err := e.Ensure(true, false)
		done <- err
	}()
	image, _ := e.Image()
	lock := packLock(PackPath(image))
	// Generous: under `go test -race ./...` on a loaded host, reaching the pack took over three
	// seconds.
	for deadline := time.Now().Add(30 * time.Second); ; {
		if m, _ := filepath.Glob(filepath.Join(vms, "*", "name")); len(m) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pack never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	err = <-done
	// A refusal a library caller can read, not a bare *vm.Interrupted.
	var intr *vm.Interrupted
	var be *Error
	if !errors.As(err, &intr) || !errors.As(err, &be) || be.Cause != "INTERRUPTED" {
		t.Fatalf("want an INTERRUPTED refusal, got %v", err)
	}
	for _, p := range []string{lock, filepath.Join(stateRoot(), "last-used", e.Scope.Key), filepath.Join(stateRoot(), "locks", e.Scope.Key)} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was left behind", p)
		}
	}
}

// A setup list changed under a running sandbox runs on the next command, as documented. The
// running sandbox used to be taken as ready without setup being looked at.
func TestAChangedSetupListRunsOnARunningSandbox(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, "setup = [\"echo one\"]\n"+vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	e.Stderr = &errb
	if _, err := e.Ensure(true, false); err != nil || !strings.Contains(errb.String(), "setup: echo one") {
		t.Fatalf("first setup: %v\n%s", err, errb.String())
	}
	errb.Reset()
	if _, err := e.Ensure(true, false); err != nil || strings.Contains(errb.String(), "setup:") {
		t.Fatalf("an unchanged list ran again: %v\n%s", err, errb.String())
	}
	e.Cfg.Setup = []string{"echo two"}
	if _, err := e.Ensure(true, false); err != nil || !strings.Contains(errb.String(), "setup: echo two") {
		t.Fatalf("the changed list did not run: %v\n%s", err, errb.String())
	}
}

// A program the sandbox does not have exits 127 on every backend, with a boxer line naming it in
// place of the runtime's. vm.StartFailure has each runtime's text.
func TestAMissingProgramExits127(t *testing.T) {
	// End to end through Run: the fake runs the command on the host, so a program that prints
	// smolvm's text and exits 255 is what smolvm does.
	vmtest.Install(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghostprog"), []byte("#!/bin/sh\necho 'executable file `ghostprog` not found in $PATH: No such file or directory' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	var out, errb bytes.Buffer
	code, err := e.Run([]string{"ghostprog"}, RunOpts{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb})
	if err != nil || code != 127 || !strings.Contains(errb.String(), "boxer: ghostprog: command not found in the sandbox") ||
		strings.Contains(errb.String(), "executable file") {
		t.Fatalf("%d %v\n%s", code, err, errb.String())
	}
}

// noAllowlist is the fake smolvm declaring what docker declares: no per-host egress allowlist.
type noAllowlist struct{ vm.Client }

func (noAllowlist) Declare() vm.Caps {
	return vm.Caps{Boundary: "namespace", HostMounts: true, SecretEnv: true, ProvesOwnership: true}
}

// A recreate into a configuration the backend refuses keeps the working sandbox. It used to
// delete it first and then refuse, which left the worktree with nothing.
func TestARefusedRecreateKeepsTheSandbox(t *testing.T) {
	client, _ := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	e.VM = noAllowlist{client}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	e.Cfg.Network.Mode = "allowlist"
	_, err = e.Ensure(true, true)
	var be *Error
	if !errors.As(err, &be) || be.Cause != "UNSUPPORTED" {
		t.Fatalf("want UNSUPPORTED, got %v", err)
	}
	if _, ok, err := client.Status(e.Scope.Key); err != nil || !ok {
		t.Fatalf("the sandbox was deleted before the refusal: %v %v", ok, err)
	}
}

// createdWith is the machine a sandbox created from e would be, as far as Drift reads it.
func createdWith(e *Env) vm.Machine {
	labels := map[string]string{}
	for k, v := range e.createdSettings() {
		labels[settingLabel+k] = v
	}
	return vm.Machine{Labels: labels}
}

// Drift is about what boxer.toml says, not how: "1G" and "1024M" are one memory size, a list in
// another order is the same list, "alpine" and "docker.io/library/alpine:latest" are one image,
// and a preset whose hosts a newer boxer changed is still the preset the person chose. Each of
// these warned on every sandbox once, on a real smolvm or docker.
func TestDriftIgnoresSpellingAndBuiltIns(t *testing.T) {
	cfg := config.Defaults()
	cfg.Image = "alpine"
	cfg.Memory = "1G"
	cfg.Network.AllowHosts = []string{"a.example", "b.example"}
	cfg.Network.AllowPresets = []string{"npm", "pypi"}
	cfg.Network.Ports = []string{"3000", "8080"}
	cfg.Mounts = []string{"/a:/a", "/b:/b"}
	smolvm := vm.Client{}
	m := createdWith(&Env{Cfg: cfg, VM: smolvm})

	now := &Env{Cfg: cfg, VM: smolvm}
	now.Cfg.Network.AllowHosts = []string{"b.example", "a.example"}
	now.Cfg.Network.AllowPresets = []string{"pypi", "npm"}
	now.Cfg.Network.Ports = []string{"8080", "3000"}
	now.Cfg.Mounts = []string{"/b:/b", "/a:/a"}
	defer func(was []string) { config.Presets["npm"] = was }(config.Presets["npm"])
	config.Presets["npm"] = append(slices.Clone(config.Presets["npm"]), "mirror.example")
	for _, mem := range []string{"1G", "1g", "1GiB", "1024M", "1024"} {
		for _, image := range []string{"alpine", "alpine:latest", "docker.io/library/alpine", "library/alpine:latest"} {
			now.Cfg.Memory, now.Cfg.Image = mem, image
			if d := now.Drift(m); len(d) != 0 {
				t.Fatalf("memory %q, image %q: reported drift for the same settings: %v", mem, image, d)
			}
		}
	}

	now.Cfg.Memory = "8G"
	now.Cfg.Image = "alpine:3.20"
	now.Cfg.Network.AllowPresets = []string{"npm"}
	if d := now.Drift(m); strings.Join(d, ",") != "image,memory,network" {
		t.Fatalf("drift %v, want image, memory and network", d)
	}

	// The host list is not enforced on a backend without an allowlist, nor under mode "on", so
	// editing it there changes nothing in the sandbox and is not drift.
	docker := vm.NewDocker("docker")
	m = createdWith(&Env{Cfg: cfg, VM: docker})
	now = &Env{Cfg: cfg, VM: docker}
	now.Cfg.Network.AllowHosts, now.Cfg.Network.AllowPresets = []string{"c.example"}, nil
	if d := now.Drift(m); len(d) != 0 {
		t.Fatalf("docker: reported drift for an allowlist it does not enforce: %v", d)
	}
	on := cfg
	on.Network.Mode = "on"
	m = createdWith(&Env{Cfg: on, VM: smolvm})
	now = &Env{Cfg: on, VM: smolvm}
	now.Cfg.Network.AllowHosts = []string{"c.example"}
	if d := now.Drift(m); len(d) != 0 {
		t.Fatalf("mode on: reported drift for an allowlist that is not in force: %v", d)
	}

	// A sandbox created before boxer recorded settings (1.4.2 and earlier) has no labels, and
	// nothing to compare against.
	if d := now.Drift(vm.Machine{Labels: map[string]string{vm.LabelPrefix + "scope": "x"}}); len(d) != 0 {
		t.Fatalf("an unlabelled sandbox reported drift: %v", d)
	}
}

// A preset and the same hosts written out are one allowlist: switching between them, and a
// replayed capsule, which records the hosts expanded, reported a network change. A sandbox
// labelled before the hosts were expanded still matches the configuration it was made from.
func TestDriftComparesTheReachableHosts(t *testing.T) {
	cfg := config.Defaults()
	cfg.Network.Mode = "allowlist"
	cfg.Network.AllowPresets = []string{"npm"}
	smolvm := vm.Client{}
	made := &Env{Cfg: cfg, VM: smolvm}
	m := createdWith(made)

	written := cfg
	written.Network.AllowPresets = nil
	written.Network.AllowHosts = slices.Clone(config.Presets["npm"])
	if d := (&Env{Cfg: written, VM: smolvm}).Drift(m); len(d) != 0 {
		t.Fatalf("the preset's hosts written out reported drift: %v", d)
	}
	replayed := cfg
	replayed.Network.AllowHosts = cfg.Network.AllowedHosts() // as capsule replay sets it
	if d := (&Env{Cfg: replayed, VM: smolvm}).Drift(m); len(d) != 0 {
		t.Fatalf("a replayed capsule reported drift: %v", d)
	}
	old := vm.Machine{Labels: map[string]string{settingLabel + "network": hashOf(made.writtenNetwork())}}
	if d := made.Drift(old); len(d) != 0 {
		t.Fatalf("a sandbox labelled the old way reported drift: %v", d)
	}
	other := cfg
	other.Network.AllowPresets = []string{"pypi"}
	if d := (&Env{Cfg: other, VM: smolvm}).Drift(m); !slices.Equal(d, []string{"network"}) {
		t.Fatalf("another preset is drift: %v", d)
	}
}

func hashOf(v any) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", v))
	return hex.EncodeToString(sum[:4])
}

// The `start:` and `setup:` lines printed a multi-line script whole, across the output.
func TestProgressShowsTheFirstLine(t *testing.T) {
	if got := firstLineOf("  set -e\n  npm run dev\n"); got != "set -e …" {
		t.Errorf("%q", got)
	}
	if got := firstLineOf("npm run dev"); got != "npm run dev" {
		t.Errorf("%q", got)
	}
}
