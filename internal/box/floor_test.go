package box

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// An agent that deleted boxer.toml, or checked out a commit from before it, got the default list back, and
// what `intercept = ["*"]` had kept in the sandbox ran on the host with nothing said.
func TestAWorktreeKeepsItsStrictestSettings(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "")
	const strict = "intercept = [\"*\"]\npassthrough = [\"git\"]\nhook_permission = \"ask\"\n[network]\nmode = \"off\"\n"
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+strict)
	file := filepath.Join(dir, "boxer.toml")
	look := func() (config.Config, string) {
		t.Helper()
		e, err := Resolve(dir, "", scope.Identity{})
		if err != nil {
			t.Fatal(err)
		}
		return e.Cfg, e.HeldBack
	}
	check := func(what string) {
		t.Helper()
		c, warn := look()
		if !slices.Equal(c.Intercepted(), []string{"*"}) || !slices.Equal(c.Passthrough, []string{"git"}) || c.Network.Mode != "off" || c.HookPermission != "ask" {
			t.Errorf("%s: %v %v %v %v", what, c.Intercepted(), c.Passthrough, c.Network.Mode, c.HookPermission)
		}
		if !strings.Contains(warn, "less strict than it was (intercept, passthrough, network, hook_permission)") {
			t.Errorf("%s: %q", what, warn)
		}
	}
	if _, warn := look(); warn != "" {
		t.Fatal(warn)
	}
	if err := os.WriteFile(file, []byte(vmtest.NoWorktreeCheck+"intercept_also = [\"rails\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("narrowed")
	t.Setenv("BOXER_REQUIRE_WORKTREE", "off")
	if err := os.Rename(file, filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Fatal(err)
	}
	check("deleted")
	check("deleted, and asked again")

	// A sandbox boxer makes from this one starts as strict.
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", dir, "worktree", "add", "-q", wt, "-b", "wt").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := ExtendTrust(dir, wt); err != nil {
		t.Fatal(err)
	}
	if f := readFloor(wt); !slices.Equal(f.Intercept, []string{"*"}) {
		t.Errorf("a fork's floor: %+v", f)
	}

	// The person's answer for this run, and then their approval.
	t.Setenv("BOXER_NETWORK_MODE", "on")
	if c, _ := look(); c.Network.Mode != "on" {
		t.Error(c.Network.Mode)
	}
	t.Setenv("BOXER_NETWORK_MODE", "")
	st, err := CheckTrust(dir, dir)
	if err != nil || st.Approved || !slices.Contains(st.Held, "intercept") || st.Proposed["intercept"] == "" {
		t.Fatalf("%+v %v", st, err)
	}
	if err := AcceptFloor(dir, st.Config); err != nil {
		t.Fatal(err)
	}
	if c, warn := look(); warn != "" || slices.Contains(c.Intercept, "*") {
		t.Errorf("approved: %v %q", c.Intercept, warn)
	}
}

func TestFloorRecordsGoWithTheirWorktree(t *testing.T) {
	vmtest.Install(t)
	dir := t.TempDir()
	wt := filepath.Join(dir, "wt")
	if err := os.Mkdir(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFloor(wt, config.Floor{Intercept: []string{"*", "a /b"}}); err != nil {
		t.Fatal(err)
	}
	sweepWorktreeRecords()
	if f := readFloor(wt); len(f.Intercept) != 2 {
		t.Fatalf("swept while its worktree is there: %+v", f)
	}
	if err := os.Rename(wt, filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	sweepWorktreeRecords()
	if exists(floorPath(wt)) {
		t.Error("its worktree is gone")
	}
}

func TestOutsideFollowsLinks(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"away": out, "dangling": filepath.Join(out, "none"), "near": "sub"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	e := &Env{CWD: filepath.Join(dir, "sub"), Scope: scope.Scope{Root: dir}}
	for p, want := range map[string]bool{"x": false, "../x": false, "../new/x": false, "../near/x": false, filepath.Join(dir, "x"): false,
		"../../x": true, "../away/x": true, "../dangling": true, "/etc/hosts": true, out: true} {
		if got := e.Outside(p); got != want {
			t.Errorf("%s: %v", p, got)
		}
	}
}
