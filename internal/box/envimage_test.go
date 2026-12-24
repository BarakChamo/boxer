package box

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vm"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// committing is a container runtime: it keeps a machine's filesystem as an image.
type committing struct {
	*vmtest.Bare
	images  map[string]string
	commits int
}

func (c *committing) ImageID(ref string) string { return c.images[ref] }
func (c *committing) Commit(name, tag string) error {
	c.commits++
	c.images[tag] = "sha256:" + name
	return nil
}

// Exec answers the one question that differs: whether image_setup has run where the machine came from.
func (c *committing) Exec(o vm.ExecOpts, argv ...string) (int, error) {
	if m, _, _ := c.Status(o.Name); strings.HasSuffix(strings.Join(argv, " "), "test -f "+imageSetupMarker) && !strings.HasPrefix(m.Image, envImageRepo) {
		return 1, nil
	}
	return c.Bare.Exec(o, argv...)
}

// What image_setup made is an image the next worktree starts from, until a rebuild, and is removed once
// nothing has used it for a while.
func TestImageSetupRunsOnceForEveryWorktreeOnAContainerRuntime(t *testing.T) {
	vmtest.Install(t)
	bin := t.TempDir()
	log, inUse := filepath.Join(bin, "log"), filepath.Join(bin, "in-use")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n[ \"$1\" != ps ] || cat " + inUse + " 2>/dev/null || true\n"
	if err := os.WriteFile(filepath.Join(bin, "bare"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	c := &committing{Bare: vmtest.NewBare(), images: map[string]string{"alpine": "sha256:base"}}
	state := t.TempDir()
	up := func(rebuild bool) (*Env, vm.Machine) {
		t.Helper()
		dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"image = \"alpine\"\nimage_setup = [\"apk add git\"]\n[network]\nmode = \"on\"\n")
		t.Setenv("XDG_STATE_HOME", state) // Repo gives each repository its own
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		e.VM, e.Stderr = c, io.Discard
		if rebuild {
			if _, err := e.DropEnvPack(); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.Ensure(true, false); err != nil {
			t.Fatal(err)
		}
		m, _, _ := c.Status(e.Scope.Key)
		return e, m
	}
	if _, m := up(false); m.Image != "alpine" || c.commits != 1 {
		t.Fatalf("the first: from %s, %d commits", m.Image, c.commits)
	}
	e, m := up(false)
	if !strings.HasPrefix(m.Image, envImageRepo+":") || m.Labels[vm.ImageLabel] != "alpine" || c.commits != 1 {
		t.Fatalf("the second: from %s (%s), %d commits", m.Image, m.Labels[vm.ImageLabel], c.commits)
	}
	tag := m.Image
	if got := e.ImageID(); got != c.images[tag] {
		t.Errorf("it ran in %s, and says %s", c.images[tag], got)
	}
	if _, m = up(true); m.Image != "alpine" || c.commits != 2 {
		t.Fatalf("a rebuild: from %s, %d commits", m.Image, c.commits)
	}
	// Another image under the same name is another environment.
	c.images["alpine"] = "sha256:newer"
	if other, _ := e.envImage("alpine"); other != "" {
		t.Error("an environment made from an image that has since changed")
	}

	if got := SweepEnvImages(time.Hour, false); len(got) != 0 {
		t.Errorf("swept what was just used: %v", got)
	}
	records, _ := filepath.Glob(filepath.Join(stateRoot(), "envimages", "*"))
	for _, p := range records {
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	put(t, inUse, "0123\n")
	if got := SweepEnvImages(time.Hour, false); len(got) != 0 {
		t.Errorf("swept an image a container was made from: %v", got)
	}
	put(t, inUse, "")
	if got := SweepEnvImages(time.Hour, true); len(got) != 1 || got[0] != tag {
		t.Errorf("a dry run names %v, want %s", got, tag)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "image rm "+tag) {
		t.Error("a dry run removed it")
	}
	if got := SweepEnvImages(time.Hour, false); len(got) != 1 {
		t.Errorf("swept %v", got)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "image rm "+tag) {
		t.Errorf("not removed:\n%s", b)
	}
	if got := SweepEnvImages(time.Hour, false); len(got) != 0 {
		t.Errorf("swept twice: %v", got)
	}
}

// boxer verify gives its worktree the approval the caller's has, for the same settings and no others.
func TestTrustIsExtendedOnlyToTheSameConfiguration(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	const ports = vmtest.NoWorktreeCheck + "[network]\nports = [\"auto:3000\"]\n"
	from, same, other := vmtest.Repo(t, ports), vmtest.Repo(t, ports), vmtest.Repo(t, ports+"dns = \"1.1.1.1\"\n")
	approved := func(dir string) bool {
		t.Helper()
		st, err := CheckTrust(dir, dir)
		if err != nil {
			t.Fatal(err)
		}
		return st.Approved
	}
	extend := func() {
		t.Helper()
		for _, to := range []string{same, other} {
			if err := ExtendTrust(from, to); err != nil {
				t.Fatal(err)
			}
		}
	}
	if extend(); approved(same) {
		t.Error("an approval nobody gave")
	}
	st, err := CheckTrust(from, from)
	if err != nil {
		t.Fatal(err)
	}
	if err := Trust(from, st.Config.HostDigest()); err != nil {
		t.Fatal(err)
	}
	if extend(); !approved(same) || approved(other) {
		t.Errorf("the same settings %v, others %v", approved(same), approved(other))
	}
}
