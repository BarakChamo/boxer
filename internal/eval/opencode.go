package eval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// OpenCode drives `opencode run`. t1 adds an OpenAI-compatible provider pointed at the fake model
// to the repository's opencode.json and pre-allows bash so the headless run never waits on a
// prompt. stdin must be closed: `opencode run` otherwise reads it as more prompt.
type OpenCode struct{}

func (OpenCode) Name() string { return "opencode" }

func (OpenCode) Available(tier string) (bool, string) {
	if _, err := exec.LookPath("opencode"); err != nil {
		return false, "opencode not installed"
	}
	if tier == "t2" {
		if _, why := gateway("opencode"); why != "" {
			return false, why
		}
	}
	return true, ""
}

func (OpenCode) Cells(tier string) []Cell {
	h := "opencode"
	mk := func(mode string, compliant bool) Cell {
		return Cell{Harness: h, Mode: mode, Entry: "project", Isolation: "worktree", Compliant: compliant, Tier: tier}
	}
	return []Cell{mk("rewrite", true), mk("tool", true), mk("tool", false), mk("off", true)}
}

func (OpenCode) Prepare(env *Env, c Cell) error {
	// A shim cell puts the bare command in the guest through PATH, with no hook rewriting anything.
	if c.Shims {
		if out, err := env.boxer(env.Repo, "shim", "install", filepath.Join(env.Work, "shims")); err != nil {
			return fmt.Errorf("boxer shim install: %v\n%s", err, out)
		}
	}
	if out, err := env.boxer(env.Repo, "install", "opencode"); err != nil {
		return fmt.Errorf("boxer install opencode: %v\n%s", err, out)
	}
	path := filepath.Join(env.Repo, "opencode.json")
	cfg := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &cfg)
	}
	cfg["permission"] = map[string]any{"bash": "allow", "edit": "allow", "webfetch": "allow", "external_directory": "allow"}
	// One OpenAI-compatible provider named "eval": the fake model at t1, the gateway (or OpenAI) at t2.
	p := openAICompatible{BaseURL: env.LLMURL + "/v1", Model: "fake-model"}
	key := "fake"
	if env.Tier == "t2" {
		p, _ = gateway("opencode")
		key = os.Getenv(p.KeyVar)
	}
	cfg["provider"] = map[string]any{"eval": map[string]any{
		"npm": "@ai-sdk/openai-compatible", "name": "eval",
		"options": map[string]any{"baseURL": p.BaseURL, "apiKey": key},
		"models":  map[string]any{p.Model: map[string]any{"name": p.Model, "tool_call": true}},
	}}
	cfg["model"] = "eval/" + p.Model
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func (OpenCode) Run(env *Env, c Cell, prompt string) (Transcript, error) {
	model := "eval/fake-model"
	if env.Tier == "t2" {
		p, _ := gateway("opencode")
		model = "eval/" + p.Model
	}
	// On Linux smolvm keeps its list of machines in the data directory too, and the oracle reads the
	// real one.
	data := filepath.Join(env.Work, "xdg-data")
	if home, err := os.UserHomeDir(); err == nil && runtime.GOOS == "linux" && os.Getenv("XDG_DATA_HOME") == "" {
		// smolvm cannot create its directory through a link to nothing.
		real := filepath.Join(home, ".local", "share", "smolvm")
		if err := errors.Join(os.MkdirAll(data, 0o755), os.MkdirAll(real, 0o755)); err != nil {
			return Transcript{}, err
		}
		if err := os.Symlink(real, filepath.Join(data, "smolvm")); err != nil && !os.IsExist(err) {
			return Transcript{}, err
		}
	}
	cmd := exec.Command("opencode", "run", "--print-logs", "-m", model, prompt)
	cmd.Dir = env.Repo
	// Its own data directory: OpenCode 1 refuses a database that OpenCode 2 has made.
	cmd.Env = append(env.BaseEnv(), "XDG_DATA_HOME="+data)
	if c.Shims {
		cmd.Env = prependPath(cmd.Env, filepath.Join(env.Work, "shims"))
	}
	cmd.Stdin = strings.NewReader("")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := waitFor(cmd, "opencode", env.timeout()); err != nil {
		return Transcript{Raw: out.String()}, err
	}
	waitForHook("boxer hook opencode")
	tr := Transcript{Raw: out.String(), Tools: env.LLMTools()}
	tr.Answer = lastAnswer(out.String(), "$ ", "timestamp=", ">", "|")
	return tr, nil
}

func (OpenCode) Cleanup(env *Env, c Cell) {}

// waitForHook waits for a lingering hook process. OpenCode delivers `session.created` to plugins
// as a fire-and-forget event, so when the only tool call is denied the turn can end and `opencode
// run` exit while `boxer hook opencode` is still provisioning the VM; the oracle then finds no VM.
// The hook process outlives its parent, so waiting for it is enough. The eval lock guarantees no
// other harness run owns a hook process at the same time.
func waitForHook(pattern string) {
	for i := 0; i < 120; i++ {
		if exec.Command("pgrep", "-f", pattern).Run() != nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// stripANSI removes terminal colour codes from harness output.
func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';') {
				j++
			}
			i = j // skip the final letter
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
