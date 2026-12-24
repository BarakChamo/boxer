package install

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/bundle"
	"github.com/BarakChamo/boxer/internal/config"
)

var shimDirs sync.Map

// shimsDir is one temporary shim directory per test, so a test can name it twice.
func shimsDir(t *testing.T) string {
	if d, ok := shimDirs.Load(t); ok {
		return d.(string)
	}
	d := filepath.Join(t.TempDir(), "shims")
	shimDirs.Store(t, d)
	return d
}

// within fails the test instead of hanging it when f blocks.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s hung", what)
	}
}

// A FIFO where boxer reads or writes a file hung install, uninstall and the status checks behind
// `integrations --json`. Each now refuses at once, with the fix, and writes nothing.
func TestAFIFOIsRefusedNotWaitedOn(t *testing.T) {
	for _, rel := range []string{".claude/settings.json", ".mcp.json", ".claude/agents/boxed.md", ".claude/skills/boxer/SKILL.md"} {
		root := t.TempDir()
		os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755)
		if err := syscall.Mkfifo(filepath.Join(root, rel), 0o644); err != nil {
			t.Fatal(err)
		}
		within(t, "install with a FIFO at "+rel, func() {
			_, err := Install("claude-code", config.Defaults(), "t", root)
			if err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "\nfix: remove or rename "+filepath.Join(root, rel)) {
				t.Errorf("%s: %v", rel, err)
			}
		})
		if _, err := os.Stat(filepath.Join(root, ".claude", "settings.json")); rel != ".claude/settings.json" && err == nil {
			t.Errorf("%s: settings.json was written although the install was refused", rel)
		}
		within(t, "status with a FIFO at "+rel, func() { Status("claude-code", root); Drift(root, "t") })
	}
	for _, rel := range []string{"AGENTS.md", ".gemini/settings.json"} {
		root := t.TempDir()
		os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755)
		syscall.Mkfifo(filepath.Join(root, rel), 0o644)
		within(t, "uninstall with a FIFO at "+rel, func() {
			h := map[string]string{"AGENTS.md": "pi", ".gemini/settings.json": "gemini-cli"}[rel]
			if _, err := Uninstall(h, root); err == nil || !strings.Contains(err.Error(), "\nfix: ") {
				t.Errorf("%s: %v", rel, err)
			}
		})
	}
}

// The temporary directory the bundle is rendered into goes when the process is interrupted, not
// only when Install returns.
func TestRenderDirGoesOnInterrupt(t *testing.T) {
	if os.Getenv("BOXER_TEST_RENDER_CHILD") != "" {
		tmp, _, err := render("claude-code", "t", "boxer-install-")
		if err != nil {
			os.Exit(3)
		}
		fmt.Println(tmp)
		time.Sleep(time.Minute)
		os.Exit(4)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRenderDirGoesOnInterrupt$")
	cmd.Env = append(os.Environ(), "BOXER_TEST_RENDER_CHILD=1", "TMPDIR="+t.TempDir())
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	tmp := strings.TrimSpace(line)
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("not rendered: %v", err)
	}
	cmd.Process.Signal(os.Interrupt)
	err = cmd.Wait()
	if st, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !st.Signaled() || st.Signal() != syscall.SIGINT {
		t.Fatalf("the process should end by the interrupt as it would have: %v", err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("%s left behind", tmp)
	}
}

// A value of a type boxer does not write into was dropped without a word. It is refused, with the
// key and what it holds, and the file is untouched.
func TestAValueOfTheWrongTypeIsRefused(t *testing.T) {
	cfg := config.Defaults()
	tool := config.Defaults()
	tool.Mode = "tool"
	for _, c := range []struct{ harness, rel, body, key string }{
		{"gemini-cli", ".gemini/settings.json", `{"hooks": {"BeforeTool": {"note": "keep me"}}}`, `"hooks.BeforeTool" is an object`},
		{"gemini-cli", ".gemini/settings.json", `{"mcpServers": ["legacy"]}`, `"mcpServers" is a list`},
		{"gemini-cli", ".gemini/settings.json", `{"hooks": null}`, `"hooks" is null`},
		{"gemini-cli", ".gemini/settings.json", `{"hooks": []}`, `"hooks" is a list`},
		{"gemini-cli", ".gemini/settings.json", `{"hooks": "x"}`, `"hooks" is a string`},
		{"gemini-cli", ".gemini/settings.json", `{"tools": {"exclude": "x"}}`, `"tools.exclude" is a string`},
		{"gemini-cli", ".gemini/settings.json", `{"tools": {"exclude": [1]}}`, `"tools.exclude" is a list`},
		{"claude-code", ".mcp.json", `{"mcpServers": 7}`, `"mcpServers" is a number`},
		{"opencode", "opencode.json", `{"mcp": true}`, `"mcp" is true or false`},
	} {
		root := t.TempDir()
		p := filepath.Join(root, c.rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(c.body), 0o644)
		_, err := Install(c.harness, tool, "t", root)
		if err == nil || !strings.Contains(err.Error(), c.key) || !strings.Contains(err.Error(), "\nfix: ") {
			t.Errorf("%s: want a refusal naming %s, got %v", c.body, c.key, err)
		}
		if b, _ := os.ReadFile(p); string(b) != c.body {
			t.Errorf("%s: the file changed to %s", c.body, b)
		}
	}
	// An object, and an event that is a list, are still merged into.
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".gemini"), 0o755)
	os.WriteFile(filepath.Join(root, ".gemini", "settings.json"), []byte(`{"hooks": {"AfterTool": "theirs", "BeforeTool": []}}`), 0o644)
	if _, err := Install("gemini-cli", cfg, "t", root); err != nil {
		t.Fatalf("an event boxer does not hook is not boxer's to judge: %v", err)
	}
}

// A dangling symlink is not written through. Doing so created the file it names, and uninstall,
// unable to tell that file from the user's, deleted the user's link and left boxer's file behind.
func TestADanglingLinkIsRefused(t *testing.T) {
	root := gitRepo(t)
	settings := filepath.Join(root, ".claude", "settings.json")
	hook := filepath.Join(root, ".git", "hooks", "post-checkout")
	os.MkdirAll(filepath.Dir(settings), 0o755)
	os.MkdirAll(filepath.Dir(hook), 0o755)
	os.Symlink("gone.json", settings)
	os.Symlink("../../nowhere", hook)
	before := tree(t, root)
	for name, install := range map[string]func() error{
		"settings.json": func() error { _, err := Install("claude-code", config.Defaults(), "t", root); return err },
		"post-checkout": func() error { _, err := Git(root); return err },
	} {
		if err := install(); err == nil || !strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), "\nfix: ") {
			t.Errorf("%s: want a refusal with a fix, got %v", name, err)
		}
	}
	if after := tree(t, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused install changed the repository:\n%v\n%v", before, after)
	}
	for _, p := range []string{filepath.Join(root, ".claude", "gone.json"), filepath.Join(root, "nowhere")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("created %s through the link", p)
		}
	}
}

// Failures that came back as a bare system error now carry a fix line.
func TestFailuresCarryAFixLine(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".claude"), 0o755)
	os.Symlink("settings.json", filepath.Join(root, ".claude", "settings.json"))
	if _, err := Install("claude-code", config.Defaults(), "t", root); err == nil || !strings.Contains(err.Error(), "\nfix: ") {
		t.Errorf("a symlink loop: %v", err)
	}
	for _, c := range [][2]string{{"pi", "AGENTS.md"}, {"gemini-cli", "GEMINI.md"}} {
		root := t.TempDir()
		os.MkdirAll(filepath.Join(root, c[1], "x"), 0o755)
		if _, err := Uninstall(c[0], root); err == nil || !strings.Contains(err.Error(), "is a directory") || !strings.Contains(err.Error(), "\nfix: ") {
			t.Errorf("uninstall %s with %s a directory: %v", c[0], c[1], err)
		}
	}
}

func TestHooksPathDevNullSaysHooksAreOff(t *testing.T) {
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "config", "core.hooksPath", os.DevNull).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	_, err := Git(repo)
	if err == nil || !strings.Contains(err.Error(), "core.hooksPath") || !strings.Contains(err.Error(), "\nfix: git config --unset core.hooksPath") {
		t.Fatalf("%v", err)
	}
	if r, err := UninstallGit(repo); err != nil || len(r.Written) != 0 {
		t.Fatalf("nothing to remove where hooks are off: %v %v", r.Written, err)
	}
}

// install conductor names harness shims; they are written, and the status checks they are there.
func TestConductorWritesTheShimsItNames(t *testing.T) {
	root := t.TempDir()
	r, err := Conductor(root, shimsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"claude", "codex", "opencode"} {
		if fi, err := os.Stat(filepath.Join(shimsDir(t), b)); err != nil || fi.Mode()&0o111 == 0 {
			t.Fatalf("%s shim missing: %v (wrote %v)", b, err, r.Written)
		}
	}
	if s := ConductorStatus(root); s != "installed" {
		t.Fatal(s)
	}
	os.Remove(filepath.Join(shimsDir(t), "codex"))
	if s := ConductorStatus(root); s != "partial" {
		t.Fatalf("a missing shim must read partial, got %s", s)
	}
	if s := ConductorStatus(t.TempDir()); s != "no" {
		t.Fatal(s)
	}
	// A file boxer did not write where a shim goes is refused, and the settings are not written.
	other := t.TempDir()
	d := filepath.Join(t.TempDir(), "shims")
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "claude"), []byte("#!/bin/sh\necho mine\n"), 0o755)
	if _, err := Conductor(other, d); err == nil || !strings.Contains(err.Error(), "\nfix: ") {
		t.Fatalf("%v", err)
	}
	if ConductorStatus(other) != "no" {
		t.Fatal("settings written although the shims were refused")
	}
}

// Only boxer's own hook commands are boxer's: `boxer hook audit` is a user's wrapper.
func TestOnlyDialectHooksAreBoxers(t *testing.T) {
	for cmd, want := range map[string]bool{
		"boxer hook claude-code": true, "boxer hook gemini-cli": true, " boxer hook codex ": true,
		"boxer hook audit": false, "boxer hook mylogger": false, "boxer hook claude-code --x": false,
		hookGuard + "boxer hook codex; exit 2": true, "boxer hook codex; ./mine": false, hookGuard + "boxer hook audit; exit 2": false,
	} {
		if got := isBoxerHook(map[string]any{"type": "command", "command": cmd}); got != want {
			t.Errorf("%q: %v", cmd, got)
		}
	}
	// boxer writes command hooks; another type carrying the same text is the user's.
	if isBoxerHook(map[string]any{"type": "http", "command": "boxer hook claude-code"}) {
		t.Error("an http hook was taken for boxer's")
	}
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".claude"), 0o755)
	mine := `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"boxer hook audit"}]}]}}`
	os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte(mine), 0o644)
	if _, err := Install("claude-code", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, ".claude", "settings.json")); !strings.Contains(string(b), "boxer hook audit") {
		t.Fatal("install deleted the user's own hook")
	}
}

// A section placed between two paragraphs comes out with one blank line left between them; an
// appended one comes out leaving the file as it was.
func TestRemoveSectionKeepsTheBlankLineAroundIt(t *testing.T) {
	tmp, cleanup, err := render(bundle.Package, "t", "boxer-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	section, _ := os.ReadFile(filepath.Join(tmp, "AGENTS.md"))
	for _, nl := range []string{"\n", "\r\n"} {
		sec := strings.ReplaceAll(string(section), "\n", nl)
		for before, want := range map[string]string{
			"# Proj" + nl + nl + sec + nl + "## Notes" + nl:      "# Proj" + nl + nl + "## Notes" + nl,
			"# Proj" + nl + nl + nl + sec + nl + "## Notes" + nl: "# Proj" + nl + nl + "## Notes" + nl,
			"# Proj" + nl + nl + nl + sec:                        "# Proj" + nl,
		} {
			root := t.TempDir()
			os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(before), 0o644)
			if _, err := Uninstall("pi", root); err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(filepath.Join(root, "AGENTS.md")); string(b) != want {
				t.Errorf("from %q\n got %q\nwant %q", before[:12], b, want)
			}
		}
	}
}

// Removing the hooks and the MCP server from the same file reports it once.
func TestUninstallReportsAFileOnce(t *testing.T) {
	root := t.TempDir()
	if _, err := Install("gemini-cli", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	r, err := Uninstall("gemini-cli", root)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, w := range r.Written {
		if seen[w] {
			t.Fatalf("%s reported twice: %v", w, r.Written)
		}
		seen[w] = true
	}
}

// A file of the user's that has a name boxer uses is refused by install and kept by uninstall.
// Both used to take it for boxer's: install wrote over it and uninstall deleted it.
func TestAUsersFileOfABoxerNameIsKept(t *testing.T) {
	for _, tc := range []struct{ harness, path string }{
		{"claude-code", ".claude/agents/boxed.md"}, {"claude-code", ".claude/skills/boxer/SKILL.md"},
		{"dsh", ".dsh/cordis.patch.yml"}, {"opencode", ".opencode/plugins/boxer.ts"},
		{"pi", ".pi/extensions/boxer.ts"}, {"codex", ".agents/skills/boxer/SKILL.md"},
	} {
		root := t.TempDir()
		p := filepath.Join(root, tc.path)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("mine\n"), 0o644)
		if _, err := Install(tc.harness, config.Defaults(), "1.0.0", root); err == nil || !strings.Contains(err.Error(), "did not write") || !strings.Contains(err.Error(), "fix:") {
			t.Errorf("%s: install over %s: %v", tc.harness, tc.path, err)
		}
		if _, err := Uninstall(tc.harness, root); err != nil {
			t.Errorf("%s: uninstall: %v", tc.harness, err)
		}
		if b, _ := os.ReadFile(p); string(b) != "mine\n" {
			t.Errorf("%s: %s is now %q", tc.harness, tc.path, b)
		}
	}
	// A file the user put beside boxer's skill stays when the skill goes.
	root := t.TempDir()
	Install("claude-code", config.Defaults(), "1.0.0", root)
	notes := filepath.Join(root, ".claude/skills/boxer/references/notes.md")
	os.WriteFile(notes, []byte("mine\n"), 0o644)
	r, err := Uninstall("claude-code", root)
	if err != nil || !exists(notes) || exists(filepath.Join(root, ".claude/skills/boxer/SKILL.md")) || !strings.Contains(strings.Join(r.Notes, " "), "kept") {
		t.Errorf("uninstall beside a user's file: %v %v", err, r.Notes)
	}
}

// Uninstall removes the skill by name, so a file the skill gains has to be added to skillFiles.
func TestSkillFilesIsWhatTheSkillHolds(t *testing.T) {
	root := t.TempDir()
	if _, err := Install("claude-code", config.Defaults(), "1.0.0", root); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, ".claude/skills/boxer")
	filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dir, p); err == nil && !de.IsDir() && !slices.Contains(skillFiles, rel) {
			t.Errorf("%s is not in skillFiles", rel)
		}
		return nil
	})
}
