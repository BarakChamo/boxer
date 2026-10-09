package box

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// fakeDocker records its argv and answers build, image inspect and save the way docker does.
func fakeDocker(t *testing.T, id string) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "docker.log")
	script := `#!/bin/sh
echo "$*" >> "` + log + `"
case "$1" in
  build) exit 0;;
  image) echo "sha256:` + id + `";;
  save) while [ $# -gt 0 ]; do [ "$1" = -o ] && { echo archive > "$2"; }; shift; done;;
esac
`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := BuildBin
	BuildBin = bin
	t.Cleanup(func() { BuildBin = old })
	return log
}

// On smolvm, `build` is built by the host's docker and booted from its saved archive, and a
// rebuild that changed nothing reuses the archive.
func TestBuildBootsTheSavedArchiveOnSmolvm(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, vmlog := vmtest.Install(t)
	dockerLog := fakeDocker(t, "0123456789abcdef0123")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"Dockerfile\"\nvolumes = [\"pg:/var/lib/postgresql/data\"]\n")
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	base := e.buildTag()
	tag := base + "-" + strings.TrimPrefix(e.Scope.Key, "sb-")
	b, _ := os.ReadFile(dockerLog)
	if !strings.Contains(string(b), "build -t "+tag+" -f "+filepath.Join(dir, "Dockerfile")+" "+dir) {
		t.Fatalf("the Dockerfile must be built with the worktree as context:\n%s", b)
	}
	archive := filepath.Join(filepath.Dir(LastUsedDir()), "images", base+"-0123456789abcdef.tar")
	v, _ := os.ReadFile(vmlog)
	if !strings.Contains(string(v), archive) {
		t.Fatalf("smolvm must boot the saved archive %s:\n%s", archive, v)
	}
	if !strings.Contains(string(v), filepath.Join(VolumeDir(), e.Scope.Key, "pg")+":/var/lib/postgresql/data") {
		t.Fatalf("the named volume must be mounted:\n%s", v)
	}
	if strings.Contains(string(v), "pack create") {
		t.Fatalf("a local archive is not pulled, so it must not be packed:\n%s", v)
	}
	if img, why := e.Image(); img != archive || !strings.Contains(why, "Dockerfile") {
		t.Fatalf("doctor must say what was built: %q %q", img, why)
	}

	if err := e.Down(); err != nil {
		t.Fatal(err)
	}
	e.built = ""
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(dockerLog)
	if n := strings.Count(string(b), "save "); n != 1 {
		t.Fatalf("an unchanged image must not be saved again, saved %d times", n)
	}
	if n := strings.Count(string(b), "build "); n != 2 {
		t.Fatalf("the build runs at every create, since only docker knows what changed: %d", n)
	}
}

// After the Dockerfile changes, a plain `up` named the tag the new Dockerfile would build, which
// nothing had built, and a run recorded it; the sandbox still ran the old image. What it runs is
// what is reported, and the change is said with the command that picks it up.
func TestAnExistingSandboxReportsTheImageItRuns(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\n"), 0o644)
	var warn strings.Builder
	e := &Env{Scope: scope.Scope{Root: dir, Key: "sb-0123456789ab"}, Stderr: &warn}
	e.Cfg.Build = "Dockerfile"
	current := e.scopeTag()
	e.adoptRunningImage(vm.Machine{Image: "localhost/" + current + ":latest"})
	if img, _ := e.Image(); img != current || warn.Len() != 0 {
		t.Fatalf("unchanged: %q %q", img, warn.String())
	}
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM debian\n"), 0o644)
	e = &Env{Scope: e.Scope, Stderr: &warn, Cfg: e.Cfg}
	e.adoptRunningImage(vm.Machine{Image: current})
	if img, _ := e.Image(); img != current {
		t.Fatalf("reported %q, but the sandbox runs %q", img, current)
	}
	// Said as drift, which status reports too: up and run warned of it in a line of their own,
	// which status, and status --json, never had.
	e.VM = vm.Client{}
	if d := e.Drift(vm.Machine{Image: current}); !slices.Contains(d, "build") {
		t.Fatalf("the change is not drift: %v", d)
	}
	if d := e.Drift(vm.Machine{Image: e.scopeTag()}); slices.Contains(d, "build") {
		t.Fatalf("an image built from this Dockerfile is drift: %v", d)
	}
	// A sandbox from an image boxer did not build is not boxer's to describe.
	e = &Env{Scope: e.Scope, Stderr: &warn, Cfg: e.Cfg}
	e.adoptRunningImage(vm.Machine{Image: "alpine:3"})
	if img, _ := e.Image(); img != e.buildTag() {
		t.Fatalf("a foreign image was adopted: %q", img)
	}
}

// A missing Dockerfile is a configuration error that names the file.
func TestBuildNamesAMissingDockerfile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	vmtest.Install(t)
	fakeDocker(t, "00")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"docker/Dockerfile\"\n")
	e, _ := Resolve(dir, "", scope.Identity{})
	e.Stderr = io.Discard
	_, err := e.Ensure(true, false)
	if err == nil || !strings.Contains(err.Error(), "docker/Dockerfile") || !strings.Contains(err.Error(), "CONFIG_INVALID") {
		t.Fatalf("got %v", err)
	}
}

// The tag is shared by every worktree of a repository and changes with the Dockerfile.
func TestBuildTagFollowsTheDockerfile(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{a, b} {
		_ = os.WriteFile(filepath.Join(d, "Dockerfile"), []byte("FROM alpine\n"), 0o644)
	}
	ea := &Env{Scope: scope.Scope{Root: a}}
	eb := &Env{Scope: scope.Scope{Root: b}}
	ea.Cfg.Build, eb.Cfg.Build = "Dockerfile", "Dockerfile"
	if ea.buildTag() != eb.buildTag() {
		t.Fatal("two worktrees with the same Dockerfile must share a tag")
	}
	_ = os.WriteFile(filepath.Join(b, "Dockerfile"), []byte("FROM debian\n"), 0o644)
	if ea.buildTag() == eb.buildTag() {
		t.Fatal("a changed Dockerfile must change the tag")
	}
}

// A container backend builds into its own store and boots the tag; a failed build says how to see
// the whole error; a builder that is not installed is named.
func TestBuildOnAContainerBackendAndItsFailures(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\n"), 0o644)
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\necho \"$*\" >> "+log+"\n[ -f "+bin+"/fail ] && exit 1\nexit 0\n"), 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := &Env{Scope: scope.Scope{Root: dir}, Stderr: io.Discard}
	e.Cfg.Build, e.Cfg.Backend, e.Cfg.BuildContext = "Dockerfile", "podman", "."
	tag, err := e.buildImage()
	if err != nil || tag != e.buildTag() {
		t.Fatalf("%q %v", tag, err)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "build -t "+tag) || strings.Contains(string(b), "save") {
		t.Fatalf("podman builds into its own store and saves nothing:\n%s", b)
	}
	os.WriteFile(filepath.Join(bin, "fail"), nil, 0o644)
	if _, err := e.buildImage(); err == nil || !strings.Contains(err.Error(), "BUILD_FAILED") || !strings.Contains(err.Error(), "podman build -f Dockerfile .") {
		t.Fatalf("got %v", err)
	}
	e.Cfg.Backend = "container"
	if _, err := e.buildImage(); err == nil || !strings.Contains(err.Error(), "build needs container") {
		t.Fatalf("got %v", err)
	}
	if rel(dir, "/elsewhere/x") != "/elsewhere/x" {
		t.Fatal("a path outside the worktree is shown whole")
	}
}

// Ranges reach smolvm as --allow-cidr, hostnames as --allow-host, and a range is never dropped as
// a host that does not resolve.
func TestAllowRangesBecomeCIDRRules(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\n[network]\nallow_hosts = [\"registry.npmjs.org\", \"10.0.0.0/8\", \"192.168.1.10-192.168.1.13\", \"203.0.113.7\"]\n")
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
	for _, want := range []string{"--allow-host registry.npmjs.org", "--allow-cidr 10.0.0.0/8", "--allow-cidr 192.168.1.10/31", "--allow-cidr 192.168.1.12/31", "--allow-cidr 203.0.113.7/32"} {
		if !strings.Contains(s, want) {
			t.Errorf("create is missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "--allow-host 10.0.0.0/8") || strings.Contains(s, "--allow-host 203.0.113.7") {
		t.Errorf("an address must not be passed as a hostname:\n%s", s)
	}
}

// A create that fails for any reason but the pack itself keeps the pack: it is shared by every
// worktree, and deleting it for a bad mount or a resource limit made all of them rebuild.
func TestAnUnrelatedCreateFailureKeepsThePack(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	e, err := Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	image, _ := e.Image()
	side := PackPath(image)
	if p, _ := e.packed(image); p != side {
		t.Fatalf("pack: %q", p)
	}
	vmtest.FailVerb(t, "machine create", "Error: invalid volume /nope: no such file or directory")
	if _, err := e.Ensure(true, false); err == nil {
		t.Fatal("the create must fail")
	}
	if _, err := os.Stat(side); err != nil {
		t.Fatalf("an unrelated failure deleted the shared pack: %v", err)
	}
}

// A save that fails leaves the pack already saved under that name exactly as it was.
func TestAFailedSaveKeepsTheEarlierPack(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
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
	side, err := e.SavePack("keep")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(side, []byte("the earlier snapshot"), 0o644)
	vmtest.FailVerb(t, "pack create", "Error: no space left on device")
	if _, err := e.SavePack("keep"); err == nil {
		t.Fatal("the save must fail")
	}
	if b, _ := os.ReadFile(side); string(b) != "the earlier snapshot" {
		t.Fatalf("a failed save changed the earlier pack: %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(side), "*saving*")); len(left) != 0 {
		t.Fatalf("a failed save left its temporary behind: %v", left)
	}
}

// A sandbox's image tag goes with it even after the Dockerfile changed, when the tag this
// configuration builds is a new one: every --rebuild used to leave the old tag behind. Only
// boxer's own tag for this scope is removed.
func TestTheTagASandboxRanIsRemovedWithIt(t *testing.T) {
	vmtest.Install(t)
	log := fakeDocker(t, "00")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"Dockerfile\"\n")
	e, _ := Resolve(dir, "", scope.Identity{})
	k := strings.TrimPrefix(e.Scope.Key, "sb-")
	old := "boxer-0123456789ab-" + k
	for _, was := range []string{old, "boxer-0123456789ab-ffffffffffff", "node:24"} {
		e.forgetBuildTag(was)
	}
	b, _ := os.ReadFile(log)
	got := string(b)
	if !strings.Contains(got, "image rm "+e.scopeTag()) || strings.Count(got, "image rm "+old) != 1 ||
		strings.Contains(got, "ffffffffffff") || strings.Contains(got, "node:24") {
		t.Fatalf("removed:\n%s", got)
	}
}

// podman reports the image a sandbox ran as localhost/<tag>:latest and Apple container as
// <tag>:latest, and neither was recognised as boxer's tag, so every rebuild there leaked one.
func TestTheTagIsRecognisedAsEachRuntimeReportsIt(t *testing.T) {
	vmtest.Install(t)
	log := fakeDocker(t, "00")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"Dockerfile\"\n")
	e, _ := Resolve(dir, "", scope.Identity{})
	old := "boxer-0123456789ab-" + strings.TrimPrefix(e.Scope.Key, "sb-")
	for _, was := range []string{"localhost/" + old + ":latest", old + ":latest", "docker.io/library/" + old + ":latest"} {
		e.forgetBuildTag(was)
	}
	b, _ := os.ReadFile(log)
	if got := string(b); strings.Count(got, "image rm "+old+"\n") != 3 {
		t.Fatalf("removed:\n%s", got)
	}
}

// A run in a sandbox someone else built records the tag it booted. It recorded the Dockerfile's
// shared base name, which is no image anyone could run or replay.
func TestTheRunRecordNamesTheBuiltTag(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	vmtest.Install(t)
	fakeDocker(t, "0123456789abcdef0123")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"Dockerfile\"\n")
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, _ := Resolve(dir, "", scope.Identity{})
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	again, _ := Resolve(dir, "", scope.Identity{}) // a later process, which built nothing
	again.Stderr = io.Discard
	if code, err := again.Run([]string{"true"}, RunOpts{Stdin: strings.NewReader("")}); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	// On smolvm the sandbox boots the saved archive, so that is the image it runs and the one
	// recorded; the Dockerfile's shared base name is no image at all.
	if r, ok := ReadRunRecord(again.Scope.Key); !ok || r.Image != e.built {
		t.Fatalf("recorded %q, want %q", r.Image, e.built)
	}
}

// --rebuild drops the environment pack of a built image. On smolvm the pack is keyed by the
// archive, which a fresh process has not built yet, so the drop missed it and the rebuild booted
// the stale pack.
func TestRebuildDropsTheEnvironmentPackOfABuiltImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOXER_PACKS", t.TempDir())
	vmtest.Install(t)
	fakeDocker(t, "0123456789abcdef0123")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"Dockerfile\"\nimage_setup = [\"echo tools\"]\n")
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, _ := Resolve(dir, "", scope.Identity{})
	e.Stderr = io.Discard
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	img, _ := e.Image()
	pack := PackPath(EnvKey(img, e.Cfg))
	if !packReady(pack) {
		t.Fatalf("image_setup must have been packed at %s", pack)
	}
	fresh, _ := Resolve(dir, "", scope.Identity{})
	if got, err := fresh.DropEnvPack(); err != nil || got != pack {
		t.Fatalf("drop: %q %v, want %q", got, err, pack)
	}
	if packReady(pack) {
		t.Fatal("the pack is still there")
	}
}

// A recreate builds before it deletes, and the build's tag is the old sandbox's tag when the
// Dockerfile did not change. Removing it with the old sandbox left the create nothing to boot:
// `up --recreate` with `build` failed on every container backend.
func TestARecreateKeepsTheTagItJustBuilt(t *testing.T) {
	vmtest.Install(t)
	log := fakeDocker(t, "00")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"Dockerfile\"\n")
	e, _ := Resolve(dir, "", scope.Identity{})
	e.built = e.scopeTag()
	e.forgetBuildTag("docker.io/library/" + e.scopeTag() + ":latest")
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "image rm "+e.scopeTag()) {
		t.Fatalf("the tag about to be booted was removed:\n%s", b)
	}
}

// A signal only boxer was sent did not reach the builder: boxer waited out the whole build, and
// the tag the build then left was never removed by `down` or gc. The builder now gets the signal,
// and a tag this build made is removed.
func TestAnInterruptedBuildStopsTheBuilderAndDropsItsTag(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	vmtest.Install(t)
	dir := t.TempDir()
	log, started, got := filepath.Join(dir, "log"), filepath.Join(dir, "started"), filepath.Join(dir, "got")
	// The builder ignores nothing: TERM ends it and says so. `image inspect` says the tag is new.
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\ncase \"$1 $2\" in\n" +
		"  build*) trap 'echo TERM > " + got + "; exit 143' TERM; : > " + started + "; n=0; while [ $n -lt 150 ]; do sleep 0.1; n=$((n+1)); done;;\n" +
		"  'image inspect') exit 1;;\nesac\n"
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := BuildBin
	BuildBin = bin
	t.Cleanup(func() { BuildBin = old })
	repo := vmtest.Repo(t, vmtest.NoWorktreeCheck+"build = \"Dockerfile\"\n")
	if err := os.WriteFile(filepath.Join(repo, "Dockerfile"), []byte("FROM alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, err := Resolve(repo, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	e.Stderr = io.Discard
	keep := make(chan os.Signal, 1)
	signal.Notify(keep, syscall.SIGTERM)
	defer signal.Stop(keep)
	done := make(chan error, 1)
	go func() { _, err := e.buildImage(); done <- err }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the build never started")
		}
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("boxer waited for the build to finish")
	}
	var intr *vm.Interrupted
	if !errors.As(err, &intr) || intr.Signal != syscall.SIGTERM {
		t.Fatalf("want *vm.Interrupted carrying SIGTERM, got %v", err)
	}
	if b, _ := os.ReadFile(got); !strings.Contains(string(b), "TERM") {
		t.Fatal("the builder was not sent the signal")
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "image rm "+e.scopeTag()) {
		t.Fatalf("the interrupted build's tag was left:\n%s", b)
	}
}

// gc reclaims a per-scope build tag whose scope has no sandbox and whose recorded worktree is gone,
// and keeps one whose sandbox or worktree is still there, or that this state directory never
// recorded building: another boxer's (another state directory, an older release, a test suite) is
// not gc's to judge, and judging it deleted real images.
func TestStaleBuildTags(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	tags := []string{
		"localhost/boxer-aaaaaaaaaaaa-111111111111:latest", // has a sandbox
		"boxer-aaaaaaaaaaaa-222222222222:latest",           // its worktree is here
		"boxer-aaaaaaaaaaaa-333333333333",                  // its worktree is gone
		"boxer-aaaaaaaaaaaa-444444444444",                  // never recorded here: someone else's
		"boxer-aaaaaaaaaaaa",                               // the shared base: not per scope
		"alpine:latest",
	}
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' "+strings.Join(tags, " ")+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := BuildBin
	BuildBin = bin
	t.Cleanup(func() { BuildBin = old })
	recordBuild("sb-222222222222", dir)
	recordBuild("sb-333333333333", filepath.Join(dir, "gone"))
	_, got := StaleBuildTags("smolvm", map[string]bool{"sb-111111111111": true})
	if want := "boxer-aaaaaaaaaaaa-333333333333"; strings.Join(got, " ") != want {
		t.Fatalf("stale tags %v, want %s", got, want)
	}
	// With no record of a build whose worktree is gone, the builder is not asked at all.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	BuildBin = filepath.Join(dir, "no-such-builder")
	if _, got := StaleBuildTags("smolvm", nil); len(got) != 0 {
		t.Fatalf("stale tags %v with no records", got)
	}
}

// status --json named a build as podman and Apple container report it, while last_run.image named
// the plain tag. Only boxer's own build tags are respelled.
func TestBuiltTagIsThePlainTag(t *testing.T) {
	for in, want := range map[string]string{
		"localhost/boxer-0123456789ab-a1b2c3d4e5f6:latest": "boxer-0123456789ab-a1b2c3d4e5f6",
		"boxer-0123456789ab-a1b2c3d4e5f6:latest":           "boxer-0123456789ab-a1b2c3d4e5f6",
		"boxer-0123456789ab-a1b2c3d4e5f6":                  "boxer-0123456789ab-a1b2c3d4e5f6",
		"docker.io/library/alpine:latest":                  "docker.io/library/alpine:latest",
	} {
		if got := BuiltTag(in); got != want {
			t.Errorf("BuiltTag(%q) = %q, want %q", in, got, want)
		}
	}
}
