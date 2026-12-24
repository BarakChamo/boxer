package install

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/hook"
)

// A teammate without boxer cloned a repository whose hooks ran `boxer hook <harness>`: the shell
// answered 127, the harness read that as a failed hook and ran every command on the host.
func TestACommittedHookBlocksWhereBoxerIsMissing(t *testing.T) {
	files := map[string]string{"claude-code": ".claude/settings.json", "codex": ".codex/hooks.json",
		"gemini-cli": ".gemini/settings.json", "grok": ".grok/hooks/boxer.json", "dsh": ".dsh/hooks.json"}
	bare := t.TempDir() // what a hook needs, and no boxer
	for _, tool := range []string{"env", "grep", "cat"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(bare, tool)); err != nil {
			t.Fatal(err)
		}
	}
	with := t.TempDir()
	if err := os.WriteFile(filepath.Join(with, "boxer"), []byte("#!/bin/sh\necho \"$*\"; cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var shells []string // a harness runs its hooks in sh, bash or the person's own shell
	for _, s := range []string{"sh", "bash", "dash", "zsh", "fish"} {
		if p, err := exec.LookPath(s); err == nil {
			shells = append(shells, p)
		}
	}
	for h, file := range files {
		root := t.TempDir()
		if _, err := Install(h, config.Defaults(), "t", root); err != nil {
			t.Fatal(err)
		}
		var m struct {
			Hooks map[string][]struct{ Hooks []struct{ Command string } }
		}
		if err := json.Unmarshal([]byte(readT(t, filepath.Join(root, file))), &m); err != nil {
			t.Fatal(err)
		}
		for event, groups := range m.Hooks {
			cmd, purpose := groups[0].Hooks[0].Command, hook.Dialects[h].Events[event]
			// Grok does not run a hook whose command names a variable that is not set.
			if strings.Contains(cmd, "$") {
				t.Errorf("%s %s: a hook command must name no variable: %s", h, event, cmd)
			}
			for _, sh := range shells {
				run := func(path string, env ...string) (int, string, string) {
					c := exec.Command(sh, "-c", cmd)
					c.Env = append([]string{"PATH=" + path, "HOME=" + bare}, env...)
					c.Stdin = strings.NewReader("payload")
					var out, errb bytes.Buffer
					c.Stdout, c.Stderr = &out, &errb
					_ = c.Run()
					return c.ProcessState.ExitCode(), out.String(), errb.String()
				}
				if code, out, _ := run(with + ":" + bare); code != 0 || out != "hook "+h+"\npayload" {
					t.Errorf("%s %s in %s, with boxer: %d %q", h, event, sh, code, out)
				}
				code, out, errs := run(bare)
				switch purpose {
				case "intercept":
					// Grok shows the first line of stderr, up to 256 characters.
					if code != 2 || len(errs) > 256 || strings.Count(errs, "\n") != 1 || !strings.Contains(errs, "BOXER_MODE=off") || !strings.Contains(errs, "install") {
						t.Errorf("%s %s in %s, no boxer: want exit 2 and one line, got %d %q", h, event, sh, code, errs)
					}
				case "session_start":
					if code != 0 || !strings.Contains(out, "BOXER_MODE=off") {
						t.Errorf("%s %s in %s, no boxer: want exit 0 and the sentence, got %d %q", h, event, sh, code, out)
					}
				default:
					if code == 2 {
						t.Errorf("%s %s in %s: exit 2 keeps a subagent from stopping", h, event, sh)
					}
					continue
				}
				// The opt-out, and a harness that already runs in the sandbox, where there is no boxer.
				for _, off := range []string{"BOXER_MODE=off", "BOXER_INSIDE=1"} {
					if code, out, errs := run(bare, off); code != 0 || out+errs != "" {
						t.Errorf("%s %s in %s, %s: %d %q", h, event, sh, off, code, out+errs)
					}
				}
			}
		}
	}
}
