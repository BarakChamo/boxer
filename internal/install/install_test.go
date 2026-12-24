package install

import (
	"encoding/json"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BurntSushi/toml"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readJSONT(t *testing.T, p string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return m
}

func TestClaudeProjectInstallMergesAndIsIdempotent(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".claude"), 0o755)
	os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte(`{"permissions":{"allow":["Read"]},"hooks":{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"fmt"}]}]}}`), 0o644)
	os.WriteFile(filepath.Join(root, ".mcp.json"), []byte(`{"mcpServers":{"other":{"command":"x"}}}`), 0o644)

	cfg := config.Defaults()
	for i := 0; i < 2; i++ {
		if _, err := Install("claude-code", cfg, "t", root); err != nil {
			t.Fatal(err)
		}
	}
	s := readJSONT(t, filepath.Join(root, ".claude", "settings.json"))
	if s["permissions"] == nil {
		t.Fatal("existing keys must survive")
	}
	pre := s["hooks"].(map[string]any)["PreToolUse"].([]any)
	if len(pre) != 2 {
		t.Fatalf("PreToolUse should have the existing group plus one boxer group, got %d", len(pre))
	}
	if _, ok := s["hooks"].(map[string]any)["SessionStart"]; !ok {
		t.Fatal("SessionStart hook missing")
	}
	m := readJSONT(t, filepath.Join(root, ".mcp.json"))
	servers := m["mcpServers"].(map[string]any)
	if servers["other"] == nil || servers["boxer"] == nil {
		t.Fatalf("mcp merge: %v", servers)
	}
	for _, p := range []string{".claude/skills/boxer/SKILL.md", ".claude/agents/boxed.md"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Fatalf("%s not written", p)
		}
	}
}

func TestGeminiToolModeExcludesShell(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "GEMINI.md"), []byte("# Project\n"), 0o644)
	cfg := config.Defaults()
	cfg.Mode = "tool"
	for i := 0; i < 2; i++ {
		if _, err := Install("gemini-cli", cfg, "t", root); err != nil {
			t.Fatal(err)
		}
	}
	s := readJSONT(t, filepath.Join(root, ".gemini", "settings.json"))
	ex := s["tools"].(map[string]any)["exclude"].([]any)
	if len(ex) != 1 || ex[0] != "run_shell_command" {
		t.Fatalf("exclude: %v", ex)
	}
	if s["mcpServers"].(map[string]any)["boxer"] == nil {
		t.Fatal("mcp missing")
	}
	g, _ := os.ReadFile(filepath.Join(root, "GEMINI.md"))
	if strings.Count(string(g), "# boxer sandbox") != 1 || !strings.HasPrefix(string(g), "# Project") {
		t.Fatalf("GEMINI.md append once:\n%s", g)
	}
}

func TestOpenCodeAndCodex(t *testing.T) {
	root := t.TempDir()
	if _, err := Install("opencode", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	oc := readJSONT(t, filepath.Join(root, "opencode.json"))
	if oc["mcp"].(map[string]any)["boxer"] == nil {
		t.Fatal("opencode mcp missing")
	}
	if _, err := os.Stat(filepath.Join(root, ".opencode", "plugins", "boxer.ts")); err != nil {
		t.Fatal(err)
	}
	r, err := Install("codex", config.Defaults(), "t", root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".codex", "hooks.json")); err != nil {
		t.Fatal(err)
	}
	if len(r.Notes) == 0 || !strings.Contains(strings.Join(r.Notes, "\n"), "trust") {
		t.Fatal("codex install must explain hook trust")
	}
}

func TestRefusesNonObjectJSON(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".claude"), 0o755)
	os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte("[1,2]"), 0o644)
	if _, err := Install("claude-code", config.Defaults(), "t", root); err == nil {
		t.Fatal("must not clobber a non-object settings file")
	}
}

func TestKimiAndDSH(t *testing.T) {
	root := t.TempDir()
	r, err := Install("kimi", config.Defaults(), "t", root)
	if err != nil {
		t.Fatal(err)
	}
	m := readJSONT(t, filepath.Join(root, ".kimi-code", "mcp.json"))
	if m["mcpServers"].(map[string]any)["boxer"] == nil {
		t.Fatal("kimi mcp missing")
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "[[hooks]]") {
		t.Fatal("kimi install must hand over the TOML hooks snippet")
	}
	// DSH reads no project plugin config, so the patch layer carries boxer's MCP row and mounts
	// the Claude Code hook bridge over .dsh/hooks.json.
	if _, err := Install("dsh", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	patch := readT(t, filepath.Join(root, ".dsh", "cordis.patch.yml"))
	for _, want := range []string{"@deepseek-ai/dsh-mcp-client", "serverName: boxer", "@deepseek-ai/dsh-hooks-claude-code", "configPath: ./.dsh/hooks.json"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("dsh patch missing %q:\n%s", want, patch)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".dsh", "hooks.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "skills", "boxer", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
}

func readT(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUserLevelInstall(t *testing.T) {
	claude := t.TempDir()
	codex := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	os.WriteFile(filepath.Join(codex, "config.toml"), []byte("model = \"gpt-5\"\n[features]\nhooks = true\n"), 0o644)
	cfg := config.Defaults()
	for i := 0; i < 2; i++ {
		if _, err := User("claude-code", cfg, "t"); err != nil {
			t.Fatal(err)
		}
		if _, err := User("codex", cfg, "t"); err != nil {
			t.Fatal(err)
		}
	}
	s := readJSONT(t, filepath.Join(claude, "settings.json"))
	if len(s["hooks"].(map[string]any)["PreToolUse"].([]any)) != 1 {
		t.Fatal("claude user hooks must be added once")
	}
	b, _ := os.ReadFile(filepath.Join(codex, "config.toml"))
	var parsed map[string]any
	if _, err := toml.Decode(string(b), &parsed); err != nil {
		t.Fatalf("config.toml must stay valid TOML: %v\n%s", err, b)
	}
	if parsed["model"] != "gpt-5" {
		t.Fatal("existing config must survive")
	}
	pre := parsed["hooks"].(map[string]any)["PreToolUse"].([]map[string]any)
	if len(pre) != 1 || pre[0]["matcher"] != "Bash" {
		t.Fatalf("inline hooks: %v", parsed["hooks"])
	}
	if strings.Count(string(b), blockStart) != 1 {
		t.Fatal("block must be replaced, not appended twice")
	}
	if _, err := User("gemini-cli", cfg, "t"); err == nil {
		t.Fatal("no user layer for gemini")
	}
}

func TestUnknownHarness(t *testing.T) {
	if _, err := Install("emacs", config.Defaults(), "t", t.TempDir()); err == nil {
		t.Fatal("unknown harness must error with guidance")
	}
}

func TestInstalledContentIsVerbatimAndDriftIsDetected(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults()
	for _, h := range []string{"claude-code", "gemini-cli", "pi"} {
		if _, err := Install(h, cfg, "0.1.0", root); err != nil {
			t.Fatal(err)
		}
	}
	// The skill is the whole spec directory, scripts included, and the scripts stay runnable.
	script := filepath.Join(root, ".claude", "skills", "boxer", "scripts", "task")
	st, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&0o111 == 0 {
		t.Fatal("the skill's scripts must be installed executable")
	}
	if d := Drift(root, "0.1.0"); len(d) != 0 {
		t.Fatalf("a fresh install drifts: %v", d)
	}
	// A second install changes nothing, and the appended context section is not duplicated.
	for _, h := range []string{"claude-code", "gemini-cli", "pi"} {
		if _, err := Install(h, cfg, "0.1.0", root); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(string(mustRead(t, filepath.Join(root, "AGENTS.md"))), sectionMarker); n != 1 {
		t.Fatalf("AGENTS.md section appended %d times", n)
	}
	// Another release wrote it, or a hand edit did: both are drift, because nothing rewrites
	// installed content in place any more.
	if d := Drift(root, "9.9.9"); len(d) == 0 {
		t.Fatal("content from another version must be reported as drift")
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if d := Drift(root, "0.1.0"); len(d) != 1 || d[0] != ".claude/skills/boxer/scripts/task" {
		t.Fatalf("edited script not reported: %v", d)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// `boxer install` used to report success having written nothing: copy and appendSection returned
// silently. An unwritable destination must now be an error.
func TestInstallReportsWriteFailure(t *testing.T) {
	root := t.TempDir()
	blocked := filepath.Join(root, ".claude", "skills")
	if err := os.MkdirAll(filepath.Dir(blocked), 0o755); err != nil {
		t.Fatal(err)
	}
	// A file where the skill directory has to go: the copy cannot create the tree under it.
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Install("claude-code", config.Defaults(), "test", root); err == nil {
		t.Fatal("an install that cannot write its skill must not report success")
	}
	// The same for the instruction section: a directory where AGENTS.md belongs.
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "AGENTS.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := Install("pi", config.Defaults(), "test", other)
	if err == nil {
		t.Fatalf("an install that cannot write AGENTS.md must not report success: %v", r.Written)
	}
}

func TestCopilotUserInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("COPILOT_HOME", home)
	cfg := config.Defaults()
	for i := 0; i < 2; i++ { // idempotent: a second install adds no second hook group
		if _, err := User("copilot", cfg, "t"); err != nil {
			t.Fatal(err)
		}
	}
	h := readJSONT(t, filepath.Join(home, "hooks", "boxer.json"))
	pre, _ := h["hooks"].(map[string]any)["preToolUse"].([]any)
	if len(pre) != 2 {
		t.Fatalf("expected one group per shell tool, got %v", h)
	}
	m := readJSONT(t, filepath.Join(home, "mcp-config.json"))
	// The cwd keeps the server in the session's repository where GITHUB_WORKSPACE names another.
	if s, _ := m["mcpServers"].(map[string]any)["boxer"].(map[string]any); s["cwd"] != "." {
		t.Fatalf("mcp entry missing, or without its cwd: %v", m)
	}
	if _, err := os.Stat(filepath.Join(home, "skills", "boxer", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	// Copilot has no project layer, and the error says why.
	if _, err := Install("copilot", cfg, "t", t.TempDir()); err == nil || !strings.Contains(err.Error(), "--user") {
		t.Fatalf("project install should refuse and point at --user: %v", err)
	}
}

func TestConductorSettings(t *testing.T) {
	root := t.TempDir()
	r, err := Conductor(root, shimsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Written) != 4 || ConductorStatus(root) != "installed" {
		t.Fatalf("written: %v", r.Written)
	}
	var cfg struct {
		Claude  string `toml:"claude_code_executable_path"`
		Codex   string `toml:"codex_executable_path"`
		Scripts struct{ Setup, Run string }
	}
	if _, err := toml.DecodeFile(filepath.Join(root, ".conductor", "settings.toml"), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Claude != filepath.Join(shimsDir(t), "claude") || cfg.Codex != filepath.Join(shimsDir(t), "codex") || !strings.Contains(cfg.Scripts.Setup, "boxer up") {
		t.Fatalf("%+v", cfg)
	}
	if _, err := Conductor(root, ""); err == nil {
		t.Fatal("no shim directory must be an error")
	}
}

// Codex reads project configuration from the main repository, so hooks installed only in a linked
// worktree are never loaded and every command runs on the host, unsandboxed and without a word.
// Orchestrators work almost entirely in linked worktrees, so this is the ordinary case.
func TestCodexHooksReachTheMainRepositoryFromAWorktree(t *testing.T) {
	main := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(main, "init", "-q", "-b", "main")
	run(main, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "base")
	wt := filepath.Join(t.TempDir(), "wt")
	run(main, "worktree", "add", "-q", wt, "-b", "task")

	if _, err := Install("codex", config.Defaults(), "t", wt); err != nil {
		t.Fatalf("install: %v", err)
	}
	for _, p := range []string{
		filepath.Join(wt, ".codex", "hooks.json"),
		filepath.Join(main, ".codex", "hooks.json"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("codex hooks are missing at %s: %v", p, err)
		}
	}
	// Status counts the hooks Codex reads: the main repository's. It read the worktree's, so hooks
	// only in the main repository showed "no" and hooks only in the worktree "installed".
	os.Remove(filepath.Join(wt, ".codex", "hooks.json"))
	if s := Status("codex", wt); s != "installed" {
		t.Errorf("hooks in the main repository only: status %s", s)
	}
	os.Rename(filepath.Join(main, ".codex", "hooks.json"), filepath.Join(wt, ".codex", "hooks.json"))
	if s := Status("codex", wt); s != "no" {
		t.Errorf("hooks in the worktree only: status %s", s)
	}

	// In an ordinary checkout there is no second place to write, and nothing outside it is touched.
	plain := t.TempDir()
	run(plain, "init", "-q", "-b", "main")
	if _, err := Install("codex", config.Defaults(), "t", plain); err != nil {
		t.Fatalf("install in a plain checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(plain, ".codex", "hooks.json")); err != nil {
		t.Errorf("codex hooks are missing in a plain checkout: %v", err)
	}
}

// A user's own hooks in a harness's hooks file survive boxer's install, and a second install adds
// nothing. install once copied its bundled file over .codex/hooks.json and .dsh/hooks.json.
func TestInstallKeepsTheUsersOwnHooks(t *testing.T) {
	for _, h := range []struct{ harness, file string }{{"codex", ".codex/hooks.json"}, {"dsh", ".dsh/hooks.json"}} {
		root := t.TempDir()
		path := filepath.Join(root, filepath.FromSlash(h.file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		mine := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"my-own-hook"}]}]}}`
		if err := os.WriteFile(path, []byte(mine), 0o644); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if _, err := Install(h.harness, config.Defaults(), "t", root); err != nil {
				t.Fatal(err)
			}
		}
		b, _ := os.ReadFile(path)
		got := string(b)
		if !strings.Contains(got, "my-own-hook") {
			t.Errorf("%s: install removed the user's hook:\n%s", h.file, got)
		}
		if !strings.Contains(got, "boxer hook "+h.harness) {
			t.Errorf("%s: no boxer hook:\n%s", h.file, got)
		}
		var once map[string]any
		_ = json.Unmarshal(b, &once)
		groups, _ := once["hooks"].(map[string]any)["PreToolUse"].([]any)
		if len(groups) != 2 {
			t.Errorf("%s: want the user's PreToolUse group and boxer's, once each; got %d:\n%s", h.file, len(groups), got)
		}
	}
}

// A block whose end marker was deleted by hand is refused, not taken to run to the end of the file:
// everything after the start marker would have gone.
func TestABlockWithoutItsEndMarkerIsLeftAlone(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	body := "# >>> boxer hooks\nold = 1\n\n[user]\nmine = true\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Result{}
	if err := r.replaceBlock(p, "# >>> boxer hooks", "# <<< boxer hooks", "# >>> boxer hooks\nnew = 1\n# <<< boxer hooks\n"); err == nil {
		t.Fatal("install must refuse")
	}
	r.removeBlock(p, "# >>> boxer hooks", "# <<< boxer hooks")
	if b, _ := os.ReadFile(p); string(b) != body {
		t.Fatalf("the file was changed:\n%s", b)
	}
}

// With no home directory, a user-level install is refused rather than written relative to the
// current directory, where it edited the repository's own settings.
func TestUserInstallNeedsAHomeDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if _, err := User("claude-code", config.Defaults(), "test"); err == nil {
		t.Fatal("install --user with no home must be refused")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "relative/dir")
	if _, err := UninstallUser("claude-code"); err == nil {
		t.Fatal("a relative CLAUDE_CONFIG_DIR must be refused")
	}
	if _, err := os.Stat(".claude"); !os.IsNotExist(err) {
		t.Fatal("nothing may be written in the current directory")
	}
}

// An install over an older one replaces boxer's group, keeping the user's hook beside it: the
// matcher changed from "Bash" to "Bash|Monitor", and a second group ran the hook twice per command.
func TestInstallReplacesAnOlderBoxerHook(t *testing.T) {
	root := t.TempDir()
	settings := filepath.Join(root, ".claude", "settings.json")
	_ = os.MkdirAll(filepath.Dir(settings), 0o755)
	old := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"boxer hook claude-code"},{"type":"command","command":"./my-check.sh"}]}]}}`
	if err := os.WriteFile(settings, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := Install("claude-code", config.Defaults(), "test", root); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(settings)
	var m struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
		} `json:"hooks"`
	}
	_ = json.Unmarshal(b, &m)
	if n := strings.Count(string(b), "boxer hook claude-code"); n != len(m.Hooks) {
		t.Fatalf("one boxer hook per event, found %d across %d events:\n%s", n, len(m.Hooks), b)
	}
	if !strings.Contains(string(b), "./my-check.sh") || !strings.Contains(string(b), `"Bash|Monitor"`) {
		t.Fatalf("the user's hook stays and the new matcher is in:\n%s", b)
	}
}

// An install refused part-way writes nothing: every file is read and accepted before any is
// written. A malformed .mcp.json left Claude Code's hooks in .claude/settings.json, and a JSONC
// opencode.json left the OpenCode plugin in place.
func TestARefusedInstallWritesNothing(t *testing.T) {
	for _, tc := range []struct{ harness, file, body string }{
		{"claude-code", ".mcp.json", "{not json"},
		{"opencode", "opencode.json", "{\n  // mine\n  \"a\": 1\n}\n"},
		{"grok", ".mcp.json", "[]"},
	} {
		root := t.TempDir()
		os.WriteFile(filepath.Join(root, tc.file), []byte(tc.body), 0o644)
		before := tree(t, root)
		if _, err := Install(tc.harness, config.Defaults(), "t", root); err == nil {
			t.Fatalf("%s: must refuse", tc.harness)
		}
		if got := tree(t, root); !reflect.DeepEqual(got, before) {
			t.Errorf("%s: a refused install wrote %v", tc.harness, keys(got))
		}
	}
}

// Status reads boxer's own entries per harness: a file another harness shares, or a hand-written
// AGENTS.md that mentions boxer, does not make a harness look installed.
func TestStatusCountsOnlyAHarnesssOwnEntries(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# notes\n\n## boxer sandbox tips\nRun boxer up first.\n"), 0o644)
	if _, err := Install("grok", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"grok": "installed", "claude-code": "no", "codex": "no", "kimi": "no", "dsh": "no", "opencode": "no", "pi": "no", "gemini-cli": "no", "copilot": "n/a"}
	for h, w := range want {
		if got := Status(h, root); got != w {
			t.Errorf("%s: %s, want %s", h, got, w)
		}
	}
	// A user heading that starts like boxer's is not boxer's section.
	if _, err := Install("pi", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "AGENTS.md")); !strings.Contains(string(b), sectionMarker) {
		t.Fatalf("the section was skipped:\n%s", b)
	}
	if Status("pi", root) != "installed" || Status("opencode", root) != "no" {
		t.Errorf("pi %s, opencode %s", Status("pi", root), Status("opencode", root))
	}
	os.Remove(filepath.Join(root, ".agents", "skills", "boxer", "SKILL.md"))
	if Status("grok", root) != "partial" {
		t.Errorf("grok without its skill: %s", Status("grok", root))
	}
}

// boxer's [[hooks.<Event>]] tables cannot join a user's own hooks table, and an install that would
// leave config.toml unparseable is refused instead of reported as done. So is a block whose start
// marker was deleted, which appended a second block.
func TestCodexUserInstallKeepsConfigValid(t *testing.T) {
	for _, body := range []string{
		"model = \"o3\"\nhooks = {}\n",
		"[hooks.PreToolUse]\nmatcher = \"x\"\n",
		"model = \"o3\"\nold = 1\n" + blockEnd + "\n",
	} {
		home := t.TempDir()
		t.Setenv("CODEX_HOME", home)
		p := filepath.Join(home, "config.toml")
		os.WriteFile(p, []byte(body), 0o644)
		_, err := User("codex", config.Defaults(), "t")
		if err == nil || !strings.Contains(err.Error(), "\nfix: ") {
			t.Fatalf("%q: want a refusal with a fix line, got %v", body, err)
		}
		if b, _ := os.ReadFile(p); string(b) != body {
			t.Errorf("config.toml changed:\n%s", b)
		}
	}
}

// A symlinked settings file is edited where it points, and uninstall leaves the link.
func TestSymlinkedSettingsAreEditedThroughTheLink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "shared-settings.json")
	os.WriteFile(target, []byte("{}\n"), 0o644)
	link := filepath.Join(root, ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(link), 0o755)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Install("claude-code", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	if !hasBoxerHook(target) {
		t.Fatal("install must edit the link's target")
	}
	if _, err := Uninstall("claude-code", root); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was removed: %v", err)
	}
	if hasBoxerHook(target) {
		t.Fatal("boxer's hooks were left in the target")
	}
}

// Every boxer group goes, not only those on the events this release hooks: an older DSH install
// hooked SessionStart and SessionEnd, and those groups outlived the upgrade.
func TestInstallDropsBoxerGroupsFromEventsNoLongerHooked(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, ".dsh", "hooks.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	old := `{"hooks":{"RetiredEvent":[{"hooks":[{"type":"command","command":"boxer hook dsh"}]}],"Mine":[{"hooks":[{"type":"command","command":"mine"}]}]}}`
	os.WriteFile(p, []byte(old), 0o644)
	if _, err := Install("dsh", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	h := readJSONT(t, p)["hooks"].(map[string]any)
	if _, ok := h["RetiredEvent"]; ok || h["Mine"] == nil {
		t.Fatalf("hooks after install: %v", h)
	}
}

// An opencode.jsonc is the config OpenCode reads; boxer edits it rather than adding an
// opencode.json beside it.
func TestOpenCodeUsesAnExistingJSONC(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "opencode.jsonc")
	body := "{\n  \"model\": \"x\"\n}\n"
	os.WriteFile(p, []byte(body), 0o644)
	if _, err := Install("opencode", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "opencode.json")); !os.IsNotExist(err) {
		t.Fatal("a second config file was created")
	}
	if Status("opencode", root) != "installed" {
		t.Fatalf("status %s", Status("opencode", root))
	}
	if _, err := Uninstall("opencode", root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != body {
		t.Fatalf("not restored: %q", b)
	}
}

// A write that fails part-way puts back what the install had already written, and says what to
// do: a read-only .claude/agents left eight files and a bare "permission denied".
func TestAFailedWritePutsBackEveryFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only directory")
	}
	root := t.TempDir()
	agents := filepath.Join(root, ".claude", "agents")
	os.MkdirAll(agents, 0o755)
	os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte("{\"model\": \"x\"}\n"), 0o600)
	os.Chmod(agents, 0o555)
	t.Cleanup(func() { os.Chmod(agents, 0o755) })
	before, beforeDirs := tree(t, root), dirs(t, root)
	_, err := Install("claude-code", config.Defaults(), "t", root)
	if err == nil || !strings.Contains(err.Error(), "\nfix: ") || !strings.Contains(err.Error(), "boxer install claude-code") {
		t.Fatalf("want a write failure with a fix line, got %v", err)
	}
	if got := tree(t, root); !reflect.DeepEqual(got, before) {
		t.Fatalf("a failed install left files: %v", keys(got))
	}
	if got := dirs(t, root); !reflect.DeepEqual(got, beforeDirs) {
		t.Fatalf("a failed install left directories: %v", got)
	}
	if st, _ := os.Stat(filepath.Join(root, ".claude", "settings.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("a restored file lost its mode: %v", st.Mode().Perm())
	}
}

// Rollback undoes a whole install, which is how `boxer install a b` puts a back when b is refused.
func TestRollbackUndoesAnInstall(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, ".mcp.json"), []byte("{\"mcpServers\": {\"mine\": {}}}\n"), 0o644)
	before, beforeDirs := tree(t, root), dirs(t, root)
	r, err := Install("claude-code", config.Defaults(), "t", root)
	if err != nil {
		t.Fatal(err)
	}
	r.Rollback()
	if got := tree(t, root); !reflect.DeepEqual(got, before) {
		t.Fatalf("rollback left %v", keys(got))
	}
	if got := dirs(t, root); !reflect.DeepEqual(got, beforeDirs) {
		t.Fatalf("rollback left directories %v", got)
	}
}

// Only the command boxer writes is boxer's hook. A substring search for "boxer hook" took a
// user's `./tools/unboxer hook-audit` for boxer's, deleted it on install, and on uninstall deleted
// the settings file it was in.
func TestAHookThatMentionsBoxerIsNotBoxers(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	mine := "{\n  \"hooks\": {\n    \"Stop\": [\n      {\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"./tools/unboxer hook-audit\"\n          }\n        ]\n      }\n    ]\n  }\n}\n"
	os.WriteFile(p, []byte(mine), 0o644)
	if hasBoxerHook(p) {
		t.Fatal("a user's hook was taken for boxer's")
	}
	if _, err := Install("claude-code", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); !strings.Contains(string(b), "unboxer hook-audit") {
		t.Fatalf("install deleted the user's hook:\n%s", b)
	}
	if _, err := Uninstall("claude-code", root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != mine {
		t.Fatalf("uninstall did not give the file back:\n%s", b)
	}
}

// A section an older release wrote is replaced by install and removed by uninstall, found by its
// markers. 1.3.0's could not be refreshed at all: install skipped it, uninstall asked for it to be
// removed by hand, and integrations pointed at the install that skipped it.
func TestAnOlderSectionIsReplacedAndRemoved(t *testing.T) {
	old := "# boxer sandbox\n<!-- boxer_version: 1.3.0 -->\n\nHow this checkout is configured — which always run on the host.\n\n" +
		"Any line beginning `boxer:` on stderr is an instruction, not a transient error: its `fix:` line is\nthe exact command to run next.\n"
	for _, h := range []string{"pi", "gemini-cli"} {
		root := t.TempDir()
		p := filepath.Join(root, map[string]string{"pi": "AGENTS.md", "gemini-cli": "GEMINI.md"}[h])
		mine := "# My project\n\nRules.\n"
		os.WriteFile(p, []byte(mine+"\n\n"+old+"\n## After\n"), 0o644)
		if _, err := Install(h, config.Defaults(), "t", root); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "1.3.0") || strings.Count(string(b), sectionMarker) != 1 || !strings.Contains(string(b), "<!-- boxer_version: t -->") {
			t.Fatalf("%s: the old section was not replaced:\n%s", h, b)
		}
		if !strings.HasPrefix(string(b), mine) || !strings.HasSuffix(string(b), "\n## After\n") {
			t.Fatalf("%s: the user's text moved:\n%s", h, b)
		}
		if d := Drift(root, "t"); len(d) != 0 {
			t.Fatalf("%s: still stale after install: %v", h, d)
		}
		os.WriteFile(p, []byte(mine+"\n\n"+old), 0o644)
		if _, err := Uninstall(h, root); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); string(b) != mine {
			t.Fatalf("%s: uninstall left %q", h, b)
		}
	}
	// The rendered section must end on the line findSection looks for, or every release from this
	// one on would be one it cannot find.
	root := t.TempDir()
	if _, err := Install("pi", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	body := mustRead(t, filepath.Join(root, "AGENTS.md"))
	if i, end := findSection(string(body)); i != 0 || end != len(body) {
		t.Fatalf("findSection does not cover the rendered section: %d..%d of %d", i, end, len(body))
	}
}

// A CRLF AGENTS.md or GEMINI.md: an older section is refreshed and removed, and a new one is
// added in CRLF and taken back out exactly. Matching only "\n" left such a section in place for good.
func TestACRLFSectionIsReplacedAndRemoved(t *testing.T) {
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	old := crlf("# boxer sandbox\n<!-- boxer_version: 1.3.0 -->\n\nOld text.\n\n" +
		"Any line beginning `boxer:` on stderr is an instruction, not a transient error: its `fix:` line is\nthe exact command to run next.\n")
	mine := crlf("# My project\n\nRules.\n")
	for _, h := range []string{"pi", "gemini-cli"} {
		root := t.TempDir()
		p := filepath.Join(root, map[string]string{"pi": "AGENTS.md", "gemini-cli": "GEMINI.md"}[h])
		os.WriteFile(p, []byte(mine+"\r\n\r\n"+old+crlf("\n## After\n")), 0o644)
		if _, err := Install(h, config.Defaults(), "t", root); err != nil {
			t.Fatal(err)
		}
		b := string(mustRead(t, p))
		if strings.Contains(b, "1.3.0") || strings.Count(b, sectionMarker) != 1 || strings.Count(b, "\n") != strings.Count(b, "\r\n") {
			t.Fatalf("%s: the old section was not replaced in CRLF:\n%q", h, b)
		}
		if !strings.HasPrefix(b, mine) || !strings.HasSuffix(b, crlf("\n## After\n")) {
			t.Fatalf("%s: the user's text moved:\n%q", h, b)
		}
		if d := Drift(root, "t"); len(d) != 0 {
			t.Fatalf("%s: a CRLF section reads as stale: %v", h, d)
		}
		os.WriteFile(p, []byte(mine), 0o644)
		for i := 0; i < 2; i++ {
			if _, err := Install(h, config.Defaults(), "t", root); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Uninstall(h, root); err != nil {
			t.Fatal(err)
		}
		if b := mustRead(t, p); string(b) != mine {
			t.Fatalf("%s: uninstall left %q", h, b)
		}
	}
}

// What the user had before install is there after uninstall: an empty event, an empty group, a
// tracked empty file, and an empty opencode.json without the schema line.
func TestUninstallKeepsTheUsersEmptyContainers(t *testing.T) {
	for _, tc := range []struct{ harness, file, body string }{
		{"claude-code", ".claude/settings.json", "{\n  \"model\": \"x\",\n  \"hooks\": {\n    \"Stop\": []\n  }\n}\n"},
		{"claude-code", ".claude/settings.json", "{\n  \"hooks\": {\n    \"PreToolUse\": [\n      {\n        \"matcher\": \"Bash\",\n        \"hooks\": []\n      }\n    ]\n  }\n}\n"},
	} {
		root := t.TempDir()
		p := filepath.Join(root, tc.file)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(tc.body), 0o644)
		if _, err := Install(tc.harness, config.Defaults(), "t", root); err != nil {
			t.Fatal(err)
		}
		if _, err := Uninstall(tc.harness, root); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); string(b) != tc.body {
			t.Errorf("%s %q: got %q", tc.harness, tc.body, b)
		}
	}
	// A file git tracks is the repository's: emptied, it is kept rather than deleted.
	root := gitRepo(t)
	p := filepath.Join(root, ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("{}\n"), 0o644)
	if out, err := exec.Command("git", "-C", root, "add", ".claude/settings.json").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := Install("claude-code", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	r, err := Uninstall("claude-code", root)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "{}\n" {
		t.Fatalf("a tracked {} must be kept: %q", b)
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "git tracks it") {
		t.Fatalf("keeping it must be said: %v", r.Notes)
	}
	// The user's empty opencode.json does not gain the schema line boxer puts in a file it starts.
	oc := filepath.Join(root, "opencode.json")
	os.WriteFile(oc, []byte("{}\n"), 0o644)
	exec.Command("git", "-C", root, "add", "opencode.json").Run()
	if _, err := Install("opencode", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(oc); strings.Contains(string(b), "$schema") {
		t.Fatalf("the user's opencode.json gained $schema:\n%s", b)
	}
	if _, err := Uninstall("opencode", root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(oc); string(b) != "{}\n" {
		t.Fatalf("opencode.json: got %q", b)
	}
}

// Conductor's settings come back byte for byte, however the user's file is laid out.
func TestConductorKeepsTheUsersBytes(t *testing.T) {
	for _, body := range []string{
		"[env]\nA = \"1\"\n",
		"a = 1\r\n[t]\r\nb = 2\r\n",
		"\n\n# mine\nmodel = \"x\"\n\n\n",
		"[env]\nA = \"1\"", // no final newline, and none added
	} {
		root := t.TempDir()
		p := filepath.Join(root, ".conductor", "settings.toml")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
		for i := 0; i < 2; i++ {
			if _, err := Conductor(root, shimsDir(t)); err != nil {
				t.Fatal(err)
			}
		}
		var probe map[string]any
		b, _ := os.ReadFile(p)
		if _, err := toml.Decode(string(b), &probe); err != nil || probe["claude_code_executable_path"] == nil {
			t.Fatalf("%q: not valid, or the key is not top-level: %v\n%s", body, err, b)
		}
		if _, err := UninstallConductor(root); err != nil {
			t.Fatal(err)
		}
		if lineEnding([]byte(body)) == "\r\n" && strings.Count(string(b), "\n") != strings.Count(string(b), "\r\n") {
			t.Errorf("%q: boxer's lines did not take the file's CRLF:\n%q", body, b)
		}
		if b, _ := os.ReadFile(p); string(b) != body {
			t.Errorf("want %q, got %q", body, b)
		}
	}
}

// A CRLF config.toml gets boxer's block in CRLF too, and uninstall gives back its bytes.
func TestCodexUserBlockTakesTheFilesLineEndings(t *testing.T) {
	for _, body := range []string{"model = \"x\"\r\n", "model = \"x\"\r\n\r\n", "model = \"x\"", "a = 1\nb = 2\r\n"} {
		home := t.TempDir()
		t.Setenv("CODEX_HOME", home)
		p := filepath.Join(home, "config.toml")
		os.WriteFile(p, []byte(body), 0o644)
		for i := 0; i < 2; i++ {
			if _, err := User("codex", config.Defaults(), "t"); err != nil {
				t.Fatal(err)
			}
		}
		got := string(mustRead(t, p))
		if lineEnding([]byte(body)) == "\r\n" && strings.Count(got, "\n") != strings.Count(got, "\r\n") {
			t.Errorf("%q: the block is not CRLF:\n%q", body, got)
		}
		if _, err := UninstallUser("codex"); err != nil {
			t.Fatal(err)
		}
		if b := mustRead(t, p); string(b) != body {
			t.Errorf("want %q, got %q", body, b)
		}
	}
}

// A rollback through a symlinked AGENTS.md gives the file it names back its own bytes and mode,
// and a link uninstall removed comes back as the link. It used to chmod the target to the link's
// mode, and write a regular file where a link had been.
func TestRollbackKeepsSymlinksAndTheirTargets(t *testing.T) {
	root := t.TempDir()
	claude := filepath.Join(root, "CLAUDE.md")
	os.WriteFile(claude, []byte("# mine\n"), 0o600)
	agents := filepath.Join(root, "AGENTS.md")
	if err := os.Symlink("CLAUDE.md", agents); err != nil {
		t.Fatal(err)
	}
	check := func(when, want string) {
		t.Helper()
		if fi, err := os.Lstat(agents); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s: AGENTS.md is no longer a link: %v", when, err)
		}
		if b := mustRead(t, claude); string(b) != want {
			t.Fatalf("%s: CLAUDE.md is %q", when, b)
		}
		if st, _ := os.Stat(claude); st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: CLAUDE.md's mode is %v", when, st.Mode().Perm())
		}
	}
	// Install, then a later harness refused: `boxer install pi opencode` rolls pi back.
	r, err := Install("pi", config.Defaults(), "t", root)
	if err != nil {
		t.Fatal(err)
	}
	r.Rollback()
	check("install rolled back", "# mine\n")

	// Uninstall, rolled back the same way, with the section all CLAUDE.md holds and the
	// extension itself a link.
	os.WriteFile(claude, nil, 0o600)
	if _, err := Install("pi", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	section := string(mustRead(t, claude))
	ext := filepath.Join(root, ".pi", "extensions", "boxer.ts")
	os.Rename(ext, filepath.Join(root, "boxer.ts"))
	if err := os.Symlink(filepath.Join(root, "boxer.ts"), ext); err != nil {
		t.Fatal(err)
	}
	r, err = Uninstall("pi", root)
	if err != nil {
		t.Fatal(err)
	}
	check("uninstalled", "")
	r.Rollback()
	check("uninstall rolled back", section)
	if fi, err := os.Lstat(ext); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the extension link was not put back as a link: %v", err)
	}
}

// A directory uninstall pruned comes back from a rollback with the mode it had: a 0700
// .claude/agents was recreated 0755.
func TestRollbackRestoresPrunedDirectoryModes(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{".claude/agents", ".claude/skills"} {
		os.MkdirAll(filepath.Join(root, d), 0o700)
		os.Chmod(filepath.Join(root, d), 0o700)
	}
	if _, err := Install("claude-code", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	before, beforeDirs := tree(t, root), dirs(t, root)
	r, err := Uninstall("claude-code", root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".claude", "agents")); !os.IsNotExist(err) {
		t.Fatal(".claude/agents was not pruned; the test proves nothing")
	}
	r.Rollback()
	if got := tree(t, root); !reflect.DeepEqual(got, before) {
		t.Fatalf("rollback left %v", keys(got))
	}
	if got := dirs(t, root); !reflect.DeepEqual(got, beforeDirs) {
		t.Fatalf("rollback left directories %v", got)
	}
	for _, d := range []string{".claude/agents", ".claude/skills"} {
		if st, _ := os.Stat(filepath.Join(root, d)); st.Mode().Perm() != 0o700 {
			t.Errorf("%s came back %v", d, st.Mode().Perm())
		}
	}
}

// The plugin an older release installed is one OpenCode 2 ignores, so doctor has to notice it.
func TestDriftCoversTheOpenCodePlugin(t *testing.T) {
	root := t.TempDir()
	if _, err := Install("opencode", config.Defaults(), "t", root); err != nil {
		t.Fatal(err)
	}
	if d := Drift(root, "t"); len(d) != 0 {
		t.Fatalf("a fresh install drifts: %v", d)
	}
	if err := os.WriteFile(filepath.Join(root, ".opencode", "plugins", "boxer.ts"), []byte("export const BoxerPlugin = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := Drift(root, "t"); len(d) != 1 || d[0] != ".opencode/plugins/boxer.ts" {
		t.Fatalf("drift: %v", d)
	}
}
