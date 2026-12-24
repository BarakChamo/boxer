package eval

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Codex drives `codex exec`. t1 uses a private CODEX_HOME whose config.toml points the Responses
// wire API at the fake model; hooks live either inline in that config.toml (entry=user) or in the
// repository's .codex/hooks.json (entry=project). Codex persists hook trust per hook, so a fresh
// home needs --dangerously-bypass-hook-trust for either layer; Codex's own sandbox is bypassed
// because boxer is the sandbox and a hypervisor cannot start inside seatbelt.
type Codex struct{}

func (Codex) Name() string { return "codex" }

func (Codex) Available(tier string) (bool, string) {
	if _, err := exec.LookPath("codex"); err != nil {
		return false, "codex not installed"
	}
	if tier == "t2" {
		if _, why := gatewayKey(); why != "" {
			return false, why
		}
	}
	return true, ""
}

func (Codex) Cells(tier string) []Cell {
	h := "codex"
	cells := []Cell{
		{Harness: h, Mode: "rewrite", Entry: "project", Isolation: "worktree", Compliant: true, Tier: tier},
		{Harness: h, Mode: "off", Entry: "project", Isolation: "worktree", Compliant: true, Tier: tier},
	}
	if tier == "t1" {
		cells = append(cells,
			Cell{Harness: h, Mode: "rewrite", Entry: "user", Isolation: "worktree", Compliant: true, Tier: tier},
			Cell{Harness: h, Mode: "rewrite", Entry: "both", Isolation: "worktree", Compliant: true, Tier: tier},
			Cell{Harness: h, Mode: "tool", Entry: "user", Isolation: "worktree", Compliant: true, Tier: tier},
			Cell{Harness: h, Mode: "tool", Entry: "user", Isolation: "worktree", Compliant: false, Tier: tier},
		)
	}
	return cells
}

func (Codex) home(env *Env) string { return filepath.Join(env.Work, "codex-home") }

func (d Codex) Prepare(env *Env, c Cell) error {
	home := d.home(env)
	// A shim cell puts the bare command in the guest through PATH, with no hook rewriting anything.
	if c.Shims {
		if out, err := env.boxer(env.Repo, "shim", "install", filepath.Join(env.Work, "shims")); err != nil {
			return fmt.Errorf("boxer shim install: %v\n%s", err, out)
		}
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	cfg := codexConfig(env) + "[mcp_servers.boxer]\ncommand = \"boxer\"\nargs = [\"mcp\", \"--harness\", \"codex\"]\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o644); err != nil {
		return err
	}
	if c.Entry == "user" || c.Entry == "both" {
		cmd := exec.Command(env.Boxer, "install", "codex", "--user")
		cmd.Dir = env.Repo
		cmd.Env = append(env.BaseEnv(), "CODEX_HOME="+home)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("boxer install codex --user: %v\n%s", err, out)
		}
	}
	if c.Entry == "project" || c.Entry == "both" {
		if out, err := env.boxer(env.Repo, "install", "codex"); err != nil {
			return fmt.Errorf("boxer install codex: %v\n%s", err, out)
		}
	}
	return nil
}

func (d Codex) Run(env *Env, c Cell, prompt string) (Transcript, error) {
	last := filepath.Join(env.Work, "last.txt")
	args := []string{"exec", "--dangerously-bypass-approvals-and-sandbox", "--trust", "--dangerously-bypass-hook-trust", "--skip-git-repo-check", "--json", "-o", last, prompt}
	cmd := exec.Command("codex", args...)
	cmd.Dir = env.Repo
	cmd.Env = append(env.BaseEnv(), "CODEX_HOME="+d.home(env)) // private home at both tiers: no login, no user config
	if c.Shims {
		cmd.Env = prependPath(cmd.Env, filepath.Join(env.Work, "shims"))
	}
	cmd.Stdin = strings.NewReader("")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := waitFor(cmd, "codex", env.timeout()); err != nil {
		return Transcript{Raw: out.String()}, err
	}
	tr := parseCodexJSON(out.String())
	if b, err := os.ReadFile(last); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			tr.Answer = f[0]
		}
	}
	if len(tr.Tools) == 0 {
		tr.Tools = env.LLMTools()
	}
	if env.Tier == "t2" && tr.Answer == "" {
		if q := quotaError(out.String()); q != "" {
			return tr, SkipError{q}
		}
	}
	return tr, nil
}

func (Codex) Cleanup(env *Env, c Cell) {}

// parseCodexJSON reads `codex exec --json` events: command executions and MCP tool calls become
// tool names; the last agent message is the answer when -o did not capture one.
func parseCodexJSON(s string) Transcript {
	tr := Transcript{Raw: s}
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e map[string]any
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		item, _ := e["item"].(map[string]any)
		if item == nil {
			continue
		}
		switch item["type"] {
		case "command_execution":
			if e["type"] == "item.completed" || e["type"] == "item.started" {
				tr.Tools = appendOnce(tr.Tools, "Bash:"+fmt.Sprint(item["id"]))
			}
		case "mcp_tool_call":
			tr.Tools = appendOnce(tr.Tools, fmt.Sprintf("%v__%v:%v", item["server"], item["tool"], item["id"]))
		case "agent_message":
			if t, ok := item["text"].(string); ok {
				if f := strings.Fields(t); len(f) > 0 {
					tr.Answer = f[0]
				}
			}
		}
	}
	for i, t := range tr.Tools { // drop the de-dup suffix
		if j := strings.LastIndex(t, ":"); j > 0 {
			tr.Tools[i] = t[:j]
		}
	}
	return tr
}

func appendOnce(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

// codexConfig is the model provider block: the fake model at t1, the gateway's Codex endpoint
// at t2 (Responses wire, key from the environment, no ChatGPT login or quota involved).
func codexConfig(env *Env) string {
	if env.Tier == "t2" {
		return fmt.Sprintf("model = %q\nmodel_provider = \"vercel\"\n[model_providers.vercel]\nname = \"Vercel AI Gateway\"\nbase_url = %q\nenv_key = %q\nwire_api = \"responses\"\n", LiveModel("codex"), gatewayCodex, gatewayKeyVar)
	}
	return fmt.Sprintf("model = \"fake-model\"\nmodel_provider = \"fake\"\n[model_providers.fake]\nname = \"fake\"\nbase_url = \"%s/v1\"\nwire_api = \"responses\"\nrequires_openai_auth = false\n", env.LLMURL)
}
