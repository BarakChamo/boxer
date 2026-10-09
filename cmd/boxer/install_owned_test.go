package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/vmtest"
)

// The block a refused `install all --user` hands over to paste carries boxer's marker, which names
// `boxer install codex --user`. Rewriting the command in it for the whole-command fix line made a
// pasted block one that integrations and uninstall did not recognise.
func TestWholeCommandRewritesOnlyTheFixLine(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	t.Setenv("HOME", t.TempDir())
	for _, env := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "COPILOT_HOME"} {
		t.Setenv(env, t.TempDir())
	}
	os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"), []byte("hooks = {}\n"), 0o644)
	code, out := call(t, nil, "install", "all", "--user")
	if code != 1 || !strings.Contains(out, "managed by `boxer install codex --user`") || strings.Contains(out, "managed by `boxer install all --user`") {
		t.Fatalf("%d %s", code, out)
	}
}

func TestShimInstallRefusesShellWithHarnessAndWarnsOnStar(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck+"intercept = [\"*\"]\n")
	dir := t.TempDir()
	if code, out := call(t, nil, "shim", "install", "--shell", "--harness", "claude", dir); code != 2 || !strings.Contains(out, "fix:") {
		t.Fatalf("--shell with --harness must be refused: %d %s", code, out)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("a refused shim install wrote %v", ents)
	}
	if code, out := call(t, nil, "shim", "install", dir); code != 0 || !strings.Contains(out, `intercept "*"`) {
		t.Fatalf("intercept [\"*\"] must say it shims nothing: %d %s", code, out)
	}
	// A file of the user's in the directory is refused with a fix, and left as it is.
	os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\necho mine\n"), 0o755)
	if code, out := call(t, nil, "shim", "install", "--harness", "claude", dir); code != 1 || !strings.Contains(out, "fix:") {
		t.Fatalf("%d %s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "claude")); string(b) != "#!/bin/sh\necho mine\n" {
		t.Fatal("the user's file was replaced")
	}
}

// install conductor writes the shims its settings name, and integrations reads conductor as
// installed only while they are there.
func TestInstallConductorWritesItsShims(t *testing.T) {
	vmtest.Install(t)
	vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	if code, out := call(t, nil, "install", "conductor"); code != 0 || !strings.Contains(out, filepath.Join(data, "boxer", "shims", "claude")) {
		t.Fatalf("%d %s", code, out)
	}
	state := func() string {
		var rows []map[string]any
		if code, out := call(t, &rows, "integrations", "--json"); code != 0 {
			t.Fatalf("%d %s", code, out)
		}
		for _, r := range rows {
			if r["name"] == "conductor" {
				return r["project"].(string)
			}
		}
		return ""
	}
	if s := state(); s != "installed" {
		t.Fatal(s)
	}
	os.RemoveAll(filepath.Join(data, "boxer", "shims"))
	if s := state(); s != "partial" {
		t.Fatalf("conductor with its shims gone: %s", s)
	}
}
