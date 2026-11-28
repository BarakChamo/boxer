package install

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/config"
)

// The JSON files boxer merges into come back byte for byte after install and uninstall, whatever
// their indent, line endings, key order, duplicate keys or integers past 2^53, and install keeps
// those things while boxer's entries are in.
func TestInstallAndUninstallKeepJSONFilesAsWritten(t *testing.T) {
	files := map[string]string{
		"two spaces":  "{\n  \"zeta\": 1,\n  \"alpha\": {\"compact\": [1,2]},\n  \"big\": 9007199254740993\n}\n",
		"four spaces": "{\n    \"zeta\": true,\n    \"hooks\": {\n        \"PreToolUse\": [\n            {\n                \"matcher\": \"Write\",\n                \"hooks\": [{\"type\": \"command\", \"command\": \"fmt\"}]\n            }\n        ]\n    },\n    \"mcpServers\": {\n        \"other\": {\"command\": \"x\"}\n    }\n}\n",
		"tabs":        "{\n\t\"b\": 1,\n\t\"a\": [\n\t\t1.50,\n\t\t2\n\t]\n}\n",
		"crlf":        "{\r\n  \"z\": \"a & <b>\",\r\n  \"a\": 1e3\r\n}\r\n",
		"duplicates":  "{\n  \"k\": 1,\n  \"k\": 2,\n  \"m\": {}\n}",
		"bom":         bom + "{\n  \"y\": 1,\n  \"x\": 2\n}\n",
		// Elements boxer does not own stay, a null and an http hook with boxer's text among them,
		// and a number past float64's range is JSON like any other.
		// The indent is a member line's, not the space before the opening brace.
		"leading space": " {\n    \"model\": \"x\"\n}\n",
		// Mixed line endings: boxer's lines get LF, the user's keep theirs.
		"mixed":       "{\n  \"a\": 1,\n  \"b\": {\r\n    \"c\": 2\r\n  }\n}\n",
		"not boxer's": "{\n  \"hooks\": {\n    \"PreToolUse\": [\n      null,\n      {\"hooks\": [{\"type\": \"http\", \"command\": \"boxer hook claude-code\"}]}\n    ]\n  },\n  \"huge\": 1e400\n}\n",
	}
	targets := []struct {
		harness string
		files   []string
	}{
		{"claude-code", []string{".claude/settings.json", ".mcp.json"}},
		{"gemini-cli", []string{".gemini/settings.json"}},
		{"opencode", []string{"opencode.json"}},
		{"grok", []string{".grok/hooks/boxer.json"}},
		{"kimi", []string{".kimi-code/mcp.json"}},
		{"codex", []string{".codex/hooks.json"}},
		{"dsh", []string{".dsh/hooks.json"}},
	}
	for name, body := range files {
		for _, tg := range targets {
			t.Run(name+"/"+tg.harness, func(t *testing.T) {
				root := t.TempDir()
				os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# notes\n\n"), 0o644)
				os.WriteFile(filepath.Join(root, "GEMINI.md"), []byte("no final newline"), 0o644)
				for _, f := range tg.files {
					os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o755)
					os.WriteFile(filepath.Join(root, f), []byte(body), 0o644)
				}
				before := tree(t, root)
				if _, err := Install(tg.harness, config.Defaults(), "t", root); err != nil {
					t.Fatal(err)
				}
				installed := tree(t, root)
				for _, f := range tg.files {
					got := installed[f]
					if got == body {
						t.Fatalf("%s: install did not change it", f)
					}
					for _, keep := range []string{"9007199254740993", "1.50", "1e3", `"k": 1`, "a & <b>"} {
						if strings.Contains(body, keep) && !strings.Contains(got, keep) {
							t.Errorf("%s lost %q:\n%s", f, keep, got)
						}
					}
					if lineEnding([]byte(body)) == "\r\n" && strings.Count(got, "\n") != strings.Count(got, "\r\n") {
						t.Errorf("%s: line endings mixed:\n%q", f, got)
					}
					if lineEnding([]byte(body)) == "\n" && strings.Count(got, "\r\n") != strings.Count(body, "\r\n") {
						t.Errorf("%s: CRLF added to a file that was not all CRLF:\n%q", f, got)
					}
					if strings.HasPrefix(body, bom) != strings.HasPrefix(got, bom) {
						t.Errorf("%s: byte order mark changed", f)
					}
				}
				// A second install changes nothing.
				if _, err := Install(tg.harness, config.Defaults(), "t", root); err != nil {
					t.Fatal(err)
				}
				if again := tree(t, root); !reflect.DeepEqual(again, installed) {
					t.Errorf("a second install changed the files")
				}
				if _, err := Uninstall(tg.harness, root); err != nil {
					t.Fatal(err)
				}
				after := tree(t, root)
				for f, b := range before {
					if after[f] != b {
						t.Errorf("%s not restored:\nwant %q\ngot  %q", f, b, after[f])
					}
				}
			})
		}
	}
}

// The user-level JSON files round-trip the same way.
func TestUserInstallKeepsJSONFilesAsWritten(t *testing.T) {
	for _, tc := range []struct{ harness, env, file string }{
		{"claude-code", "CLAUDE_CONFIG_DIR", "settings.json"},
		{"copilot", "COPILOT_HOME", "mcp-config.json"},
	} {
		home := t.TempDir()
		t.Setenv(tc.env, home)
		body := "{\r\n    \"theme\": \"dark\",\r\n    \"big\": 12345678901234567890,\r\n    \"another\": [1, 2]\r\n}\r\n"
		p := filepath.Join(home, tc.file)
		os.WriteFile(p, []byte(body), 0o644)
		if _, err := User(tc.harness, config.Defaults(), "t"); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); !strings.Contains(string(b), "12345678901234567890") || !strings.Contains(string(b), "[1, 2]") {
			t.Fatalf("%s: %s", tc.harness, b)
		}
		if _, err := UninstallUser(tc.harness); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); string(b) != body {
			t.Errorf("%s: want %q, got %q", tc.harness, body, b)
		}
	}
}

// JSONC and other non-objects are refused with the reason and a fix line, and nothing is written.
func TestJSONRefusalsSayWhyAndHowToFix(t *testing.T) {
	for _, body := range []string{"{\n  // a comment\n  \"a\": 1,\n}\n", "[1,2]", "{x", "{\"a\": 1,}"} {
		root := t.TempDir()
		p := filepath.Join(root, ".gemini", "settings.json")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
		_, err := Install("gemini-cli", config.Defaults(), "t", root)
		if err == nil || !strings.Contains(err.Error(), "\nfix: ") {
			t.Fatalf("%q: want a refusal with a fix line, got %v", body, err)
		}
		if strings.Contains(body, "//") && !strings.Contains(err.Error(), "JSONC") {
			t.Errorf("a JSONC file must be named as such: %v", err)
		}
		// Malformed JSON is not JSONC: the fix sent the reader looking for comments it did not have.
		if body == "{x" && (strings.Contains(err.Error(), "JSONC") || !strings.Contains(err.Error(), "not valid JSON") || !strings.Contains(err.Error(), "line 1")) {
			t.Errorf("malformed JSON must be called that, with its line: %v", err)
		}
		if body == "{\"a\": 1,}" && !strings.Contains(err.Error(), "JSONC") {
			t.Errorf("a trailing comma is JSONC: %v", err)
		}
		if b, _ := os.ReadFile(p); string(b) != body {
			t.Error("a refused file was changed")
		}
		if _, err := os.Stat(filepath.Join(root, "GEMINI.md")); !os.IsNotExist(err) {
			t.Error("a refused install wrote GEMINI.md")
		}
	}
}

// A directory where boxer reads or writes a file is named as one, with a fix that removes it:
// "make it writable" did nothing for it. So is every Conductor refusal given a fix line.
func TestRefusalsForDirectoriesAndConductorHaveFitFixes(t *testing.T) {
	for _, rel := range []string{".claude/settings.json", ".claude/agents/boxed.md"} {
		root := t.TempDir()
		os.MkdirAll(filepath.Join(root, rel, "x"), 0o755)
		_, err := Install("claude-code", config.Defaults(), "t", root)
		if err == nil || !strings.Contains(err.Error(), "is a directory") || !strings.Contains(err.Error(), "\nfix: remove or rename the directory at "+filepath.Join(root, rel)) {
			t.Errorf("%s: %v", rel, err)
		}
	}
	for _, body := range []string{"[scripts]\nx = 1\n", "a = 1\na = 2\n"} {
		root := t.TempDir()
		os.MkdirAll(filepath.Join(root, ".conductor"), 0o755)
		os.WriteFile(filepath.Join(root, ".conductor", "settings.toml"), []byte(body), 0o644)
		if _, err := Conductor(root, shimsDir(t)); err == nil || !strings.Contains(err.Error(), "\nfix: ") {
			t.Errorf("%q: want a refusal with a fix line, got %v", body, err)
		}
	}
	if _, err := Conductor(t.TempDir(), ""); err == nil || !strings.Contains(err.Error(), "\nfix: ") {
		t.Errorf("no shim directory: want a fix line, got %v", err)
	}
}
