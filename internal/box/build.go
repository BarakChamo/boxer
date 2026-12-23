package box

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/vm"
)

// BuildBin is the host builder smolvm uses for `build`; tests point it at a script.
var BuildBin = "docker"

// buildPaths resolves `build` and `build_context` against the worktree. The context defaults to
// the directory holding the Dockerfile, which is what `docker build -f` users expect for a file at
// the root and what devcontainer.json means by a Dockerfile beside it.
func (e *Env) buildPaths() (dockerfile, context string) {
	dockerfile = e.Cfg.Build
	if !filepath.IsAbs(dockerfile) {
		dockerfile = filepath.Join(e.Scope.Root, dockerfile)
	}
	context = e.Cfg.BuildContext
	switch {
	case context == "":
		context = filepath.Dir(dockerfile)
	case !filepath.IsAbs(context):
		context = filepath.Join(e.Scope.Root, context)
	}
	return dockerfile, context
}

// buildTag names the image a Dockerfile builds. It hashes the file and where the context sits
// relative to the worktree, not the worktree's own path, so every worktree of a repository shares
// one tag and one set of layers.
func (e *Env) buildTag() string {
	dockerfile, context := e.buildPaths()
	b, _ := config.ReadGuestFile(dockerfile, "", config.MaxConfigBytes) // the guest can write it
	rel, _ := filepath.Rel(e.Scope.Root, context)
	sum := sha256.Sum256(append(b, "\x00"+rel...))
	return "boxer-" + hex.EncodeToString(sum[:6])
}

// buildImage builds `build` and returns what the backend boots: the tag on docker, podman and
// Apple container, which build into their own image store, and a `docker save` archive on
// smolvm, which boots archives but builds nothing. The build runs every time a sandbox is
// created, because only the builder knows whether a file the Dockerfile copies has changed, and
// its layer cache makes an unchanged build take a second.
func (e *Env) buildImage() (string, error) {
	if _, ok := e.VM.(vm.Unkernel); ok { // it boots no image, so none is built for it
		return "", e.refusal()
	}
	dockerfile, context := e.buildPaths()
	if _, err := os.Stat(dockerfile); err != nil {
		return "", e.fail(&Error{Reason: "build names a Dockerfile that is not there: " + dockerfile, Cause: "CONFIG_INVALID",
			Scope: e.Scope, Fix: "fix `build` in boxer.toml; it is relative to the worktree"})
	}
	// The tag is per scope: two worktrees building at once each tag their own result, where one
	// shared tag could be re-pointed by the other between this build and its use. Layers are still
	// shared through the builder's cache, and the smolvm archive is named by content, so nothing
	// is built or stored twice.
	base := e.buildTag()
	tag := e.scopeTag()
	bin := builderBin(e.Cfg.Backend)
	if _, err := exec.LookPath(bin); err != nil {
		fix := "install " + bin
		if e.Cfg.Backend == "smolvm" || e.Cfg.Backend == "" {
			fix = "install docker to build the image, or build it yourself and set image = \"./image.tar\" to a `docker save` archive"
		}
		return "", e.fail(&Error{Reason: "build needs " + bin + " on the host, and it is not on PATH", Cause: "BUILD_FAILED", Scope: e.Scope, Fix: fix})
	}
	fmt.Fprintf(e.Stderr, "boxer: building %s from %s\n", tag, rel(e.Scope.Root, dockerfile))
	// Which worktree the tag is for, so gc can tell a tag whose worktree is gone from one that is
	// only between sandboxes.
	recordBuild(e.Scope.Key, e.Scope.Root)
	existed := exec.Command(bin, "image", "inspect", tag).Run() == nil
	if err := e.hostRun(bin, "build", "-t", tag, "-f", dockerfile, context); err != nil {
		var intr *vm.Interrupted
		if errors.As(err, &intr) {
			// A builder that got as far as tagging left a tag nothing will use. One from an
			// earlier build is the sandbox's image, and stays.
			if !existed {
				removeTag(bin, tag)
			}
			return "", err
		}
		return "", e.fail(&Error{Reason: "image build failed: " + err.Error(), Cause: "BUILD_FAILED", Scope: e.Scope,
			Fix: "run `" + bin + " build -f " + rel(e.Scope.Root, dockerfile) + " " + rel(e.Scope.Root, context) + "` to see the whole error"})
	}
	if bin != BuildBin || (e.Cfg.Backend != "smolvm" && e.Cfg.Backend != "") {
		return tag, nil
	}
	// smolvm: an archive per image ID, so a rebuild that changed nothing reuses the file and one
	// that changed something gets a new path, and with it a new pack key.
	out, err := exec.Command(bin, "image", "inspect", "-f", "{{.Id}}", tag).Output()
	if err != nil {
		return "", e.fail(&Error{Reason: "reading the built image: " + errText(err), Cause: "BUILD_FAILED", Scope: e.Scope, Fix: "boxer doctor"})
	}
	id := strings.TrimPrefix(strings.TrimSpace(string(out)), "sha256:")
	if len(id) > 16 {
		id = id[:16]
	}
	dir := filepath.Join(filepath.Dir(LastUsedDir()), "images")
	archive := filepath.Join(dir, base+"-"+id+".tar")
	if _, err := os.Stat(archive); err == nil {
		now := time.Now()
		_ = os.Chtimes(archive, now, now) // its mtime is its last use, which the sweep reads
		return archive, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp := fmt.Sprintf("%s.%d.part", archive, os.Getpid()) // two creates saving at once each get their own
	if err := e.hostRun(bin, "save", "-o", tmp, tag); err != nil {
		_ = os.Remove(tmp)
		var intr *vm.Interrupted
		if errors.As(err, &intr) {
			return "", err
		}
		return "", e.fail(&Error{Reason: "saving the built image: " + err.Error(), Cause: "BUILD_FAILED", Scope: e.Scope, Fix: "boxer doctor"})
	}
	if err := os.Rename(tmp, archive); err != nil {
		return "", err
	}
	pruneArchives(dir, base, 2)
	return archive, nil
}

// pruneArchives keeps the newest keep archives of one tag. Each is the whole image, often
// hundreds of megabytes, and every edit to the Dockerfile's inputs writes another.
// ponytail: per tag by mtime; a sandbox still booted from an older archive keeps running, since
// smolvm unpacks it at create.
func pruneArchives(dir, tag string, keep int) {
	paths, _ := filepath.Glob(filepath.Join(dir, tag+"-*.tar"))
	sort.Slice(paths, func(i, j int) bool { return mtime(paths[i]).After(mtime(paths[j])) })
	for i, p := range paths {
		if i >= keep {
			_ = os.Remove(p)
		}
	}
}

func mtime(p string) time.Time {
	if st, err := os.Stat(p); err == nil {
		return st.ModTime()
	}
	return time.Time{}
}

// hostRun runs a builder on the host and passes an interrupt on to it. It runs in a process group
// of its own, so a signal only boxer was sent (an orchestrator's SIGTERM, a kill) still reaches
// it: boxer used to wait out the whole build. The group is killed if the signal has not ended it
// within vm.KillAfter, or at a second signal, and the caller gets *vm.Interrupted.
func (e *Env) hostRun(bin string, args ...string) error {
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = e.Stderr, e.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if e.sigs != nil { // the second signal is this function's to answer
		e.sigs.guest.Add(1)
		defer e.sigs.guest.Add(-1)
	}
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case s := <-sigs:
		sig, _ := s.(syscall.Signal)
		group := -cmd.Process.Pid
		_ = syscall.Kill(group, sig)
		select {
		case <-done:
		case <-sigs:
			_ = syscall.Kill(group, syscall.SIGKILL)
			<-done
		case <-time.After(vm.KillAfter):
			_ = syscall.Kill(group, syscall.SIGKILL)
			<-done
		}
		return &vm.Interrupted{Signal: sig}
	}
}

// builderBin is the program that builds `build` for a backend: the container runtimes build into
// their own store, and smolvm boots an archive BuildBin saved.
func builderBin(backend string) string {
	switch backend {
	case "docker", "podman", "container":
		return backend
	}
	return BuildBin
}

// removeTag removes one image tag, best effort: a tag already gone is fine.
func removeTag(bin, tag string) {
	verb := []string{"image", "rm", tag}
	if bin == "container" {
		verb = []string{"image", "delete", tag}
	}
	_ = exec.Command(bin, verb...).Run()
}

// buildRecord is where the worktree a scope's build tag was made for is written down.
func buildRecord(key string) string { return filepath.Join(stateRoot(), "builds", key) }

func recordBuild(key, root string) {
	if err := os.MkdirAll(filepath.Dir(buildRecord(key)), 0o755); err == nil {
		_ = os.WriteFile(buildRecord(key), []byte(root), 0o644)
	}
}

// buildTagPattern is a per-scope build tag: the Dockerfile's hash, then the scope key's.
var buildTagPattern = regexp.MustCompile(`^boxer-[0-9a-f]{12}-([0-9a-f]{12})$`)

// StaleBuildTags lists the per-scope build tags in backend's builder whose scope has no sandbox in
// live and whose recorded worktree is gone: an interrupted build, or a create that failed after its
// build, left them, and `down` removes only the tag of a sandbox it deletes. Only a tag this state
// directory recorded building is ever named. Judging every boxer-* tag in the builder deleted
// tags other boxers own (another state directory, an older release, a test suite's builds) and,
// run from the unit tests, real images on the developer's machine. The builder is asked about a
// tag only once its record says the worktree is gone.
func StaleBuildTags(backend string, live map[string]bool) (bin string, tags []string) {
	bin = builderBin(backend)
	entries, err := os.ReadDir(filepath.Dir(buildRecord("x")))
	if err != nil {
		return bin, nil
	}
	var stale []string
	for _, ent := range entries {
		key := ent.Name()
		if !strings.HasPrefix(key, "sb-") || live[key] {
			continue
		}
		root, err := os.ReadFile(buildRecord(key))
		if err != nil || len(root) == 0 {
			continue
		}
		if _, err := os.Stat(string(root)); !os.IsNotExist(err) {
			continue // its worktree is still there, and may build again
		}
		stale = append(stale, strings.TrimPrefix(key, "sb-"))
	}
	if len(stale) == 0 {
		return bin, nil
	}
	args := []string{"image", "ls", "--format", "{{.Repository}}:{{.Tag}}"}
	if bin == "container" {
		args = []string{"image", "list", "-q"}
	}
	out, err := exec.Command(bin, args...).Output()
	if err != nil {
		return bin, nil
	}
	for _, ref := range strings.Fields(string(out)) {
		tag := plainTag(ref)
		m := buildTagPattern.FindStringSubmatch(tag)
		if m == nil || !slices.Contains(stale, m[1]) || slices.Contains(tags, tag) {
			continue
		}
		tags = append(tags, tag)
	}
	return bin, tags
}

// RemoveBuildTag removes a tag StaleBuildTags named, and its record.
func RemoveBuildTag(bin, tag string) {
	removeTag(bin, tag)
	if m := buildTagPattern.FindStringSubmatch(tag); m != nil {
		_ = os.Remove(buildRecord("sb-" + m[1]))
	}
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil && !strings.HasPrefix(r, "..") {
		return r
	}
	return p
}

// scopeTag is the tag this worktree's build is given: the shared base, then the scope.
func (e *Env) scopeTag() string {
	if k := strings.TrimPrefix(e.Scope.Key, "sb-"); k != "" {
		return e.buildTag() + "-" + k
	}
	return e.buildTag()
}

// adoptRunningImage notes the image the existing sandbox m was created from. That, not the tag
// this configuration would build, is what `up` reports and a run records: after an edit to the
// Dockerfile the new tag is not built until the sandbox is recreated, and naming it described an
// image that did not exist. The edit itself is drift, named by Drift (dockerfileChanged).
func (e *Env) adoptRunningImage(m vm.Machine) {
	running := plainTag(m.Image)
	if e.Cfg.Build == "" || e.built != "" || !strings.HasPrefix(filepath.Base(running), "boxer-") {
		return
	}
	e.running = running
}

// dockerfileChanged reports a sandbox running an image boxer built from a Dockerfile that has
// changed since. It is drift ("build"), so status names it as up and run do; they warned of it in
// a line of their own, which status never printed.
func (e *Env) dockerfileChanged(m vm.Machine) bool {
	running := filepath.Base(plainTag(m.Image))
	if e.Cfg.Build == "" || !strings.HasPrefix(running, "boxer-") {
		return false
	}
	tag := e.buildTag()
	return !strings.HasPrefix(running, tag+"-") && running != tag
}

// plainTag is an image reference as boxer tagged it, without the registry and the :latest a
// runtime adds when it reports one.
func plainTag(ref string) string {
	for _, p := range []string{"localhost/", "docker.io/library/"} {
		ref = strings.TrimPrefix(ref, p)
	}
	return strings.TrimSuffix(ref, ":latest")
}

// forgetBuildTag removes this scope's image tags when its sandbox goes. Tags are per worktree, so
// without this every worktree that ever built left one behind; the layers stay in the builder's
// cache for the next build, and smolvm's archives are pruned on their own. was is the image the
// sandbox ran, which is a different tag from the one this configuration builds once the
// Dockerfile has changed; it is removed only when it is boxer's tag for this scope.
func (e *Env) forgetBuildTag(was string) {
	if e.Cfg.Build == "" {
		return
	}
	bin := builderBin(e.Cfg.Backend)
	tags := []string{e.scopeTag()}
	// podman reports the image as localhost/boxer-…:latest and Apple container as boxer-…:latest,
	// which never equalled the plain tag, so every rebuild there left the old one behind.
	if k, w := strings.TrimPrefix(e.Scope.Key, "sb-"), plainTag(was); w != tags[0] && strings.HasPrefix(w, "boxer-") && strings.HasSuffix(w, "-"+k) {
		tags = append(tags, w)
	}
	for _, tag := range tags {
		// A recreate builds before it deletes, under the same tag when the Dockerfile has not
		// changed: that tag is the image the next create boots, so it stays.
		if e.built != "" && tag == plainTag(e.built) {
			continue
		}
		removeTag(bin, tag)
	}
	_ = os.Remove(buildRecord(e.Scope.Key))
}

// BuiltTag is an image a runtime reports, as boxer tagged it when it is one of boxer's builds:
// podman says localhost/boxer-…:latest and Apple container boxer-…:latest, while the run record
// says the plain tag, so `status --json` named one image two ways. Any other image is as given.
func BuiltTag(ref string) string {
	if p := plainTag(ref); buildTagPattern.MatchString(p) {
		return p
	}
	return ref
}
