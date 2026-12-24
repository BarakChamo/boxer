package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/shim"
	"github.com/BarakChamo/boxer/internal/vmtest"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func call(t *testing.T, harness string, in map[string]any) (map[string]any, string, int) {
	t.Helper()
	b, _ := json.Marshal(in)
	var out, errb bytes.Buffer
	code := Run(harness, bytes.NewReader(b), &out, &errb, func(cwd, h string, id scope.Identity) (*box.Env, error) {
		e, err := box.Resolve(cwd, h, id)
		if e != nil {
			e.Stderr = &errb
		}
		return e, err
	})
	var parsed map[string]any
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("stdout not JSON: %q", out.String())
		}
	}
	return parsed, errb.String(), code
}

func hso(m map[string]any) map[string]any {
	h, _ := m["hookSpecificOutput"].(map[string]any)
	return h
}

func TestClaudeFamilyRewrite(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	for _, h := range []string{"claude-code", "codex", "grok"} {
		tool := Dialects[h].ShellTool
		out, _, code := call(t, h, map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": map[string]any{"command": "bun test", "description": "tests"}, "cwd": dir, "session_id": "s"})
		u, _ := hso(out)["updatedInput"].(map[string]any)
		if code != 0 || hso(out)["permissionDecision"] != "allow" || u["command"] != "boxer run -c 'bun test'" || u["description"] != "tests" {
			t.Fatalf("%s: %v", h, out)
		}
	}
	out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "git status"}, "cwd": dir})
	if out != nil {
		t.Fatalf("passthrough must be silent: %v", out)
	}
	out, _, _ = call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Read", "tool_input": map[string]any{"file_path": "x"}, "cwd": dir})
	if out != nil {
		t.Fatalf("other tools must be silent: %v", out)
	}
}

func TestGeminiDialect(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	out, _, _ := call(t, "gemini-cli", map[string]any{"hook_event_name": "BeforeTool", "tool_name": "run_shell_command", "tool_input": map[string]any{"command": "npm ci"}, "cwd": dir})
	ti, _ := hso(out)["tool_input"].(map[string]any)
	if ti["command"] != "boxer run -c 'npm ci'" {
		t.Fatalf("gemini rewrite: %v", out)
	}
	// Bash is not gemini's shell tool name; must be ignored.
	out, _, _ = call(t, "gemini-cli", map[string]any{"hook_event_name": "BeforeTool", "tool_name": "Bash", "tool_input": map[string]any{"command": "npm ci"}, "cwd": dir})
	if out != nil {
		t.Fatal("wrong tool name must be silent")
	}
}

func TestOpenCodeDialect(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	out, _, _ := call(t, "opencode", map[string]any{"hook_event_name": "tool.execute.before", "tool_name": "bash", "tool_input": map[string]any{"command": "go test ./..."}, "cwd": dir, "session_id": "s"})
	if out["command"] != "boxer run -c 'go test ./...'" {
		t.Fatalf("opencode rewrite: %v", out)
	}
	dir = vmtest.Repo(t, vmtest.NoWorktreeCheck+"mode = \"tool\"\n")
	out, _, _ = call(t, "opencode", map[string]any{"hook_event_name": "tool.execute.before", "tool_name": "bash", "tool_input": map[string]any{"command": "go test"}, "cwd": dir})
	if d, _ := out["deny"].(string); !strings.Contains(d, "boxer run -c 'go test'") {
		t.Fatalf("opencode deny: %v", out)
	}
}

func TestToolModeDenies(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"mode = \"tool\"\n")
	out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "npm test"}, "cwd": dir})
	r, _ := hso(out)["permissionDecisionReason"].(string)
	if hso(out)["permissionDecision"] != "deny" || !strings.Contains(r, "fix: boxer run -c 'npm test'") {
		t.Fatalf("deny: %v", out)
	}
	out, _, _ = call(t, "gemini-cli", map[string]any{"hook_event_name": "BeforeTool", "tool_name": "run_shell_command", "tool_input": map[string]any{"command": "npm test"}, "cwd": dir})
	if out["decision"] != "deny" || !strings.Contains(out["reason"].(string), "boxer_run") {
		t.Fatalf("gemini deny: %v", out)
	}
}

func TestBlockOnlyHarness(t *testing.T) {
	vmtest.Install(t)
	// DSH's shell tool is named `bash`, lowercase (verified 2026-09-18 against 0.1.5-rc.2).
	in := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "bash", "tool_input": map[string]any{"command": "npm test"}}
	in["cwd"] = vmtest.Repo(t, vmtest.NoWorktreeCheck) // enforcement=both
	// No shims on PATH: letting the command through would run it on the host.
	old := LaunchedPATH
	t.Cleanup(func() { LaunchedPATH = old })
	LaunchedPATH = t.TempDir()
	if out, _, _ := call(t, "dsh", in); hso(out)["permissionDecision"] != "deny" {
		t.Fatalf("dsh without shims must deny: %v", out)
	}
	// Shims on PATH cover a bare command, so it is let through to them.
	shims := t.TempDir()
	os.WriteFile(filepath.Join(shims, shim.Marker), nil, 0o644)
	LaunchedPATH = shims
	if out, _, _ := call(t, "dsh", in); out != nil {
		t.Fatalf("dsh with shims must allow: %v", out)
	}
	// But not a program named by path, which no shim sees.
	in["tool_input"] = map[string]any{"command": "/opt/homebrew/bin/npm i"}
	if out, _, _ := call(t, "dsh", in); hso(out)["permissionDecision"] != "deny" {
		t.Fatalf("an absolute path must be denied even with shims: %v", out)
	}
	in["tool_input"] = map[string]any{"command": "npm test"}
	in["cwd"] = vmtest.Repo(t, vmtest.NoWorktreeCheck+"enforcement = \"hook\"\n")
	out, _, _ := call(t, "dsh", in)
	r, _ := hso(out)["permissionDecisionReason"].(string)
	if hso(out)["permissionDecision"] != "deny" || !strings.Contains(r, "boxer run -c 'npm test'") {
		t.Fatalf("dsh hook-only must deny with fix: %v", out)
	}
}

func TestSessionStartProvisionsAndInstructs(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	out, errs, code := call(t, "claude-code", map[string]any{"hook_event_name": "SessionStart", "source": "startup", "cwd": dir, "session_id": "s1"})
	ctx, _ := hso(out)["additionalContext"].(string)
	if code != 0 || !strings.Contains(ctx, "boxer sandbox") || hso(out)["hookEventName"] != "SessionStart" {
		t.Fatalf("instruct: %v %s", out, errs)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "machine create") || !strings.Contains(string(b), "machine start") {
		t.Fatalf("session start must provision:\n%s", b)
	}
	out, _, _ = call(t, "gemini-cli", map[string]any{"hook_event_name": "SessionStart", "cwd": dir})
	if _, has := hso(out)["hookEventName"]; has {
		t.Fatal("gemini context carries no hookEventName")
	}
}

func TestSessionEndReclaimsOnlyWhenConfigured(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"destroy_on = [\"session_end\"]\n")
	call(t, "codex", map[string]any{"hook_event_name": "SessionStart", "cwd": dir, "session_id": "s1"})
	e, _ := box.Resolve(dir, "codex", scope.Identity{SessionID: "s1"})
	if _, ok, _ := e.Exists(); !ok {
		t.Fatal("provisioned")
	}
	call(t, "codex", map[string]any{"hook_event_name": "SessionEnd", "reason": "other", "cwd": dir, "session_id": "s1"})
	if _, ok, _ := e.Exists(); ok {
		t.Fatal("session_end should have reclaimed")
	}
}

func TestSubagentIsolation(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"isolation = \"subagent\"\ncreate_on = [\"subagent_start\"]\n")
	call(t, "claude-code", map[string]any{"hook_event_name": "SubagentStart", "cwd": dir, "session_id": "s1", "agent_id": "a1", "agent_type": "Explore"})
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "--label boxer.isolation=subagent") {
		t.Fatalf("subagent VM:\n%s", b)
	}
}

func TestOutsideRepoIsSilentForIntercept(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	out, errs, code := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "npm test"}, "cwd": t.TempDir()})
	// Default on_sandbox_unavailable=fail: refuse rather than silently run on host.
	if code != 0 || hso(out)["permissionDecision"] != "deny" {
		t.Fatalf("outside repo under fail policy: %v %s", out, errs)
	}
}

func TestInsideGuestIsSilent(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	t.Setenv("BOXER_INSIDE", "1")
	out, _, code := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "npm test"}, "cwd": dir})
	if code != 0 || out != nil {
		t.Fatalf("inside a guest the hook must not wrap again: %v", out)
	}
	out, _, _ = call(t, "claude-code", map[string]any{"hook_event_name": "SessionStart", "cwd": dir})
	if out != nil {
		t.Fatal("inside a guest session start must not provision")
	}
}

func TestUnknownHarnessAndBadJSON(t *testing.T) {
	var out, errb bytes.Buffer
	if Run("nope", strings.NewReader("{}"), &out, &errb, box.Resolve) != 1 {
		t.Fatal("unknown harness is exit 1")
	}
	if n := names(); !slices.IsSorted(n) || !strings.Contains(errb.String(), strings.Join(n, ", ")) {
		t.Fatalf("the known harnesses are listed in order: %q", errb.String())
	}
	// Exit 0 still: a non-zero exit is a hook error to some harnesses. The refusal is in the output.
	if Run("claude-code", strings.NewReader("not json"), &out, &errb, box.Resolve) != 0 || !strings.Contains(out.String(), `"deny"`) {
		t.Fatalf("bad json must be refused, not allowed: %q", out.String())
	}
}

// Input the hook cannot read is refused wherever it could be a command, and read leniently where
// a wrong type cannot change what runs. Every refused body here once returned nothing, which the
// harness takes as allow, and ran npm on the host.
func TestHookFailsClosedOnUnreadableInput(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	run := func(harness, body string) string {
		var out bytes.Buffer
		if code := Run(harness, strings.NewReader(body), &out, io.Discard, box.Resolve); code != 0 {
			t.Fatalf("%s: exit %d", body, code)
		}
		return out.String()
	}
	cwd := fmt.Sprintf("%q", dir)
	for _, body := range []string{
		"",
		"{",
		"null",
		`["npm i"]`,
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":` + cwd + `,"tool_input":{"command":"npm i"`,
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":7,"tool_input":{"command":"npm i"}}`,
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":` + cwd + `,"tool_input":"npm i"}`,
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":` + cwd + `,"tool_input":{"command":["npm","i"]}}`,
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":` + cwd + `,"tool_input":{}}`,
		`{"hook_event_name":"PreToolUse","tool_name":["Bash"],"cwd":` + cwd + `,"tool_input":{"command":"npm i"}}`,
		`{"hook_event_name":{},"tool_name":"Bash","cwd":` + cwd + `,"tool_input":{"command":"npm i"}}`,
		`{"tool_name":"Bash","cwd":` + cwd + `,"tool_input":"npm i"}`,
	} {
		if out := run("claude-code", body); !strings.Contains(out, `"permissionDecision":"deny"`) || !strings.Contains(out, "fix: ") {
			t.Errorf("%s: must be refused with a fix, got %q", body, out)
		}
	}
	// Each output family refuses in its own form.
	if out := run("gemini-cli", ""); !strings.Contains(out, `"decision":"deny"`) {
		t.Errorf("gemini: %q", out)
	}
	if out := run("opencode", "{"); !strings.Contains(out, `"deny"`) {
		t.Errorf("opencode: %q", out)
	}
	if out := run("copilot", `{"toolName":"bash","cwd":`+cwd+`,"toolArgs":7}`); !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Errorf("copilot: %q", out)
	}
	// A wrong type the decision does not depend on is read, not refused: a numeric session id, and
	// a payload that names no event and no tool but the shell.
	for _, body := range []string{
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","session_id":123,"agent_id":false,"cwd":` + cwd + `,"tool_input":{"command":"npm i"}}`,
		`{"tool_name":"Bash","cwd":` + cwd + `,"tool_input":{"command":"npm i"}}`,
		`{"cwd":` + cwd + `,"tool_input":{"command":"npm i"}}`,
	} {
		if out := run("claude-code", body); !strings.Contains(out, "boxer run -c 'npm i'") {
			t.Errorf("%s: must be sandboxed, got %q", body, out)
		}
	}
	// Where nothing would run, a malformed field is not a refusal.
	for _, body := range []string{
		`{"hook_event_name":"PreToolUse","tool_name":"Read","cwd":` + cwd + `,"tool_input":"x"}`,
		`{"hook_event_name":"PostToolUse","tool_name":"Bash","cwd":` + cwd + `,"tool_input":"npm i"}`,
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":` + cwd + `,"tool_input":{"command":"ls"}}`,
	} {
		if out := run("claude-code", body); out != "" {
			t.Errorf("%s: must be silent, got %q", body, out)
		}
	}
	if out := run("claude-code", `{"hook_event_name":"SessionStart","session_id":42,"cwd":`+cwd+`}`); !strings.Contains(out, "additionalContext") {
		t.Errorf("a numeric session id must not stop session start: %q", out)
	}
	t.Setenv("BOXER_MODE", "off")
	if out := run("claude-code", "{"); out != "" {
		t.Errorf("BOXER_MODE=off: %q", out)
	}
}

func TestSessionIsolationRewriteCarriesIdentity(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"isolation = \"subagent\"\n")
	out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "bun test"}, "cwd": dir, "session_id": "s1", "agent_id": "a1"})
	u, _ := hso(out)["updatedInput"].(map[string]any)
	if u["command"] != "boxer run --session s1 --agent a1 -c 'bun test'" {
		t.Fatalf("identity not threaded: %v", u["command"])
	}
	dir = vmtest.Repo(t, vmtest.NoWorktreeCheck)
	out, _, _ = call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "bun test"}, "cwd": dir, "session_id": "s1"})
	u, _ = hso(out)["updatedInput"].(map[string]any)
	if u["command"] != "boxer run -c 'bun test'" {
		t.Fatalf("worktree isolation must not add flags: %v", u["command"])
	}
}

func TestWarmOnSessionStartDoesNotBlock(t *testing.T) {
	_, log := vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"warm_on_session_start = true\nisolation = \"session\"\n")
	marker := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "boxer")
	os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" > "+marker+"\n"), 0o755)
	box.Executable = func() (string, error) { return script, nil }
	t.Cleanup(func() { box.Executable = os.Executable })
	out, _, code := call(t, "claude-code", map[string]any{"hook_event_name": "SessionStart", "cwd": dir, "session_id": "s1"})
	if code != 0 || hso(out)["additionalContext"] == nil {
		t.Fatalf("session start must still brief the agent: %v", out)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "machine create") {
		t.Fatal("the hook itself must not create the VM when warming in the background")
	}
	// Generous on purpose: this waits for a detached process to be scheduled, and the machine may
	// be busy running the eval suite. A short deadline here fails for load, not for behaviour.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if b, err := os.ReadFile(marker); err == nil {
			if strings.TrimSpace(string(b)) != "up --harness claude-code --session s1" {
				t.Fatalf("detached up args: %q", b)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no detached boxer up")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestGrokBriefNamesTheDispatcher(t *testing.T) {
	cfg := config.Defaults()
	cfg.Mode = "tool"
	brief := box.InstructionsFor(cfg, Dialects["grok"].RunToolHint)
	if !strings.Contains(brief, "search_tool") || !strings.Contains(brief, "use_tool") {
		t.Fatalf("grok brief must say how to reach the run tool:\n%s", brief)
	}
	if plain := box.Instructions(cfg); !strings.Contains(plain, "Use the boxer_run tool") {
		t.Fatalf("default brief changed:\n%s", plain)
	}
}

// Grok accepts a session-start hook but never shows its context to the model, so tool mode there
// costs one denial. The fact lives in the dialect, and only there.
func TestOnlyGrokLacksSessionContext(t *testing.T) {
	for name, d := range Dialects {
		if d.NoSessionContext != (name == "grok") {
			t.Errorf("%s: NoSessionContext=%v", name, d.NoSessionContext)
		}
	}
}

// internal/eval's oracle parses BOXER_TRACE line by line: a stamp, the harness, an arrow, and the
// JSON. The event stream shares the file, so this pins the shape the oracle needs.
func TestTraceFileKeepsItsFormat(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	trace := filepath.Join(t.TempDir(), "trace.log")
	t.Setenv("BOXER_TRACE", trace)
	call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash",
		"tool_input": map[string]any{"command": "bun test"}, "cwd": dir, "session_id": "s"})
	b, _ := os.ReadFile(trace)
	var in, out int
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, " claude-code <- ") && strings.Contains(line, `"tool_name":"Bash"`) {
			in++
		}
		if strings.Contains(line, " claude-code -> ") && strings.Contains(line, `"command":"boxer run`) {
			out++
		}
	}
	if in != 1 || out != 1 {
		t.Fatalf("want one input and one output line, got %d/%d:\n%s", in, out, b)
	}
	// The rewrite is also an event, and the command it carries is elided.
	if !strings.Contains(string(b), `"event":"rewrite"`) || strings.Contains(string(b), `"command":"boxer run -c 'bun test'","tool"`) {
		t.Fatalf("event line: %s", b)
	}
}

// TestCopilotDialect covers the three things unique to Copilot's contract: arguments at toolArgs
// (as an object and as a JSON string), a second shell tool name, and modifiedArgs as the rewrite.
func TestCopilotDialect(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	args := map[string]any{"command": "bun test", "description": "tests"}
	asString, _ := json.Marshal(args)
	for name, toolArgs := range map[string]any{"object": args, "json string": string(asString)} {
		for _, tool := range []string{"bash", "powershell"} {
			// No hook_event_name and no tool_name: Copilot names the event by the key the hook is
			// registered under and spells the tool field toolName.
			out, _, code := call(t, "copilot", map[string]any{"toolName": tool, "toolArgs": toolArgs, "cwd": dir, "sessionId": "s"})
			m, _ := out["modifiedArgs"].(map[string]any)
			if code != 0 || out["permissionDecision"] != "allow" || m["command"] != "boxer run -c 'bun test'" || m["description"] != "tests" {
				t.Fatalf("%s/%s: %v", name, tool, out)
			}
		}
	}
	// PowerShell is not a language the reader speaks, so a powershell command is sandboxed whole:
	// read as POSIX shell, `iex 'npm i'` named no intercepted program.
	for _, cmd := range []string{"iex 'npm i'", "Start-Process npm -ArgumentList i", "ls"} {
		out, _, _ := call(t, "copilot", map[string]any{"toolName": "powershell", "toolArgs": map[string]any{"command": cmd}, "cwd": dir})
		if m, _ := out["modifiedArgs"].(map[string]any); m == nil || !strings.HasPrefix(fmt.Sprint(m["command"]), "boxer run -c ") {
			t.Errorf("powershell %q must be sandboxed: %v", cmd, out)
		}
	}
	if out, _, _ := call(t, "copilot", map[string]any{"toolName": "bash", "toolArgs": map[string]any{"command": "ls"}, "cwd": dir}); out != nil {
		t.Errorf("the bash tool is still read: %v", out)
	}
	// Tool mode denies, and the reason carries the fix; the exit code is 0 either way, because a
	// non-zero exit fails closed in Copilot and would break the session.
	t.Setenv("BOXER_MODE", "tool")
	out, _, code := call(t, "copilot", map[string]any{"toolName": "bash", "toolArgs": args, "cwd": dir})
	if code != 0 || out["permissionDecision"] != "deny" || !strings.Contains(out["permissionDecisionReason"].(string), "boxer run") {
		t.Fatalf("tool mode: %v (code %d)", out, code)
	}
	// An unknown event and a non-shell tool are silent.
	for _, in := range []map[string]any{
		{"hook_event_name": "postToolUse", "toolName": "bash", "toolArgs": args, "cwd": dir},
		{"toolName": "str_replace_editor", "toolArgs": args, "cwd": dir},
	} {
		if out, _, code := call(t, "copilot", in); out != nil || code != 0 {
			t.Fatalf("expected silence: %v %d", out, code)
		}
	}
}

// A boxer.toml that does not load must not turn the sandbox off. The hook once allowed everything
// in that case, so a TOML mistake ran every intercepted command on the host without a word.
func TestBrokenConfigRefusesWhatWouldBeSandboxed(t *testing.T) {
	vmtest.Install(t)
	// env_passthrough after [env] is a nested key TOML cannot decode into a string map: the exact
	// mistake the docs once printed.
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"[env]\nNODE_ENV = \"dev\"\nenv_passthrough = [\"CI\"]\n")
	ask := func(cmd string) (map[string]any, int) {
		out, _, code := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": cmd}, "cwd": dir})
		return out, code
	}
	out, _ := ask("npm test")
	if r := hso(out)["permissionDecisionReason"].(string); hso(out)["permissionDecision"] != "deny" || !strings.Contains(r, "could not be loaded") ||
		strings.Contains(r, "BOXER_MODE") || !strings.Contains(r, "ask the person") {
		// The hook refuses a line that sets BOXER_MODE, so the fix must not tell the agent to.
		t.Fatalf("an intercepted command must be refused, naming the config error and the person: %v", out)
	}
	if out, _ := ask("git status"); out != nil {
		t.Fatalf("a passthrough command is still allowed: %v", out)
	}
	t.Setenv("BOXER_MODE", "off")
	if out, _ := ask("npm test"); out != nil {
		t.Fatalf("BOXER_MODE=off lets it through: %v", out)
	}
}

// What the third review found reaching the host through the hook itself.
func TestHookPathsReviewThree(t *testing.T) {
	vmtest.Install(t)
	pre := func(tool, cmd, cwd string) map[string]any {
		return map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": map[string]any{"command": cmd}, "cwd": cwd}
	}
	// Claude Code's Monitor tool runs a command like Bash does, so it is rewritten like Bash.
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	out, _, _ := call(t, "claude-code", pre("Monitor", "npm test", dir))
	if in, _ := hso(out)["updatedInput"].(map[string]any); in == nil || in["command"] != "boxer run -c 'npm test'" {
		t.Fatalf("Monitor must be rewritten into the sandbox: %v", out)
	}
	// Kimi's other shell tool name is refused like Bash.
	dir = vmtest.Repo(t, vmtest.NoWorktreeCheck+"enforcement = \"hook\"\n")
	if out, _, _ := call(t, "kimi", pre("Shell", "npm test", dir)); hso(out)["permissionDecision"] != "deny" {
		t.Fatalf("kimi's Shell tool must be refused: %v", out)
	}
	// A worktree requirement is a refusal even under passthrough, which is for a sandbox that
	// cannot start, not for a policy.
	dir = vmtest.Repo(t, "require_worktree = \"require\"\non_sandbox_unavailable = \"passthrough\"\n")
	if out, _, _ := call(t, "claude-code", pre("Bash", "npm test", dir)); hso(out)["permissionDecision"] != "deny" {
		t.Fatalf("require_worktree must refuse under passthrough: %v", out)
	}
	// A configuration that fails to load refuses what the repository itself intercepted, not only
	// the default list.
	dir = vmtest.Repo(t, "intercept = [\"terraform\"]\nbogus = 1\n")
	if out, _, _ := call(t, "claude-code", pre("Bash", "terraform apply", dir)); hso(out)["permissionDecision"] != "deny" {
		t.Fatalf("a broken boxer.toml must not let the repository's own programs through: %v", out)
	}
	if out, _, _ := call(t, "claude-code", pre("Bash", "git status", dir)); out != nil {
		t.Fatalf("passthrough still runs while the config is broken: %v", out)
	}
}

// Every harness the hook speaks for may be configured by name.
func TestEveryDialectIsAKnownHarnessName(t *testing.T) {
	for name := range Dialects {
		if !slices.Contains(config.HarnessNames, name) {
			t.Errorf("[harness.%s] would be refused", name)
		}
	}
}

// An ID with shell syntax in it is quoted in the rewritten line, and a harness with its own table
// is named so the run resolves the same scope the hook decided for.
func TestRewriteQuotesIdentityAndNamesTheHarness(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"isolation = \"session\"\n[harness.claude-code]\nmode = \"rewrite\"\n")
	in := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Bash","session_id":"s 1; rm -rf x","cwd":%q,"tool_input":{"command":"npm test"}}`, dir)
	var out bytes.Buffer
	if code := Run("claude-code", strings.NewReader(in), &out, io.Discard, box.Resolve); code != 0 {
		t.Fatal(code)
	}
	if !strings.Contains(out.String(), `--harness claude-code`) || !strings.Contains(out.String(), `--session 's 1; rm -rf x'`) {
		t.Fatalf("%s", out.String())
	}
	// A value that starts with -- is quoted too, not taken for a flag.
	in2 := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Bash","session_id":"--x;touch /tmp/p","cwd":%q,"tool_input":{"command":"npm test"}}`, dir)
	var out2 bytes.Buffer
	if code := Run("claude-code", strings.NewReader(in2), &out2, io.Discard, box.Resolve); code != 0 {
		t.Fatal(code)
	}
	if !strings.Contains(out2.String(), `--session '--x;touch /tmp/p'`) {
		t.Fatalf("a value starting with -- must be quoted: %s", out2.String())
	}
}

// Three ways the hook let an intercepted command through on input it could not read.
func TestHookFailsClosedOnWhatItCannotRead(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	pre := func(harness, body string, resolve Resolver) string {
		var out bytes.Buffer
		Run(harness, strings.NewReader(body), &out, io.Discard, resolve)
		return out.String()
	}
	claude := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":%q,"tool_input":{"command":"npm test"}}`, dir)
	// An inherited BOXER_INSIDE that is not boxer's own value does not turn the hook off.
	t.Setenv("BOXER_INSIDE", "0")
	if out := pre("claude-code", claude, box.Resolve); !strings.Contains(out, "boxer run") {
		t.Fatalf("BOXER_INSIDE=0 silenced the hook: %q", out)
	}
	t.Setenv("BOXER_INSIDE", "")
	// A directory boxer cannot read is not a directory with no repository.
	broken := func(string, string, scope.Identity) (*box.Env, error) { return nil, errors.New("git: not found") }
	if out := pre("claude-code", claude, broken); !strings.Contains(out, "deny") {
		t.Fatalf("an unreadable directory allowed npm: %q", out)
	}
	// Copilot arguments that are not JSON are not an empty command.
	copilot := fmt.Sprintf(`{"hook_event_name":"preToolUse","toolName":"bash","cwd":%q,"toolArgs":"{not json"}`, dir)
	if out := pre("copilot", copilot, box.Resolve); !strings.Contains(out, "deny") && !strings.Contains(out, "boxer run") {
		t.Fatalf("unreadable toolArgs were allowed to run as they are: %q", out)
	}
}

// hook_permission = "ask" leaves the prompt to the person on Claude Code. A harness that does not
// take "ask" with a rewrite may drop the pair and run the command as typed, so the others keep allow.
func TestHookPermissionAskIsClaudeCodesAlone(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"hook_permission = \"ask\"\n")
	for h, want := range map[string]string{"claude-code": "ask", "codex": "allow", "grok": "allow"} {
		out, _, _ := call(t, h, map[string]any{"hook_event_name": "PreToolUse", "tool_name": Dialects[h].ShellTool, "tool_input": map[string]any{"command": "bun test"}, "cwd": dir, "session_id": "s"})
		u, _ := hso(out)["updatedInput"].(map[string]any)
		if hso(out)["permissionDecision"] != want || u["command"] != "boxer run -c 'bun test'" {
			t.Errorf("%s: %v", h, out)
		}
	}
}

// An agent is told which of the project's own tools a bare name would run on the host.
func TestSessionStartNamesToolsLeftOnTheHost(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	if err := os.WriteFile(filepath.Join(dir, "composer.json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	start := func() string {
		out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "SessionStart", "source": "startup", "cwd": dir, "session_id": "s"})
		ctx, _ := hso(out)["additionalContext"].(string)
		return ctx
	}
	if ctx := start(); !strings.Contains(ctx, "composer") || !strings.Contains(ctx, "intercept_also") {
		t.Fatalf("composer is not named: %s", ctx)
	}
	if err := os.WriteFile(filepath.Join(dir, "boxer.toml"), []byte(vmtest.NoWorktreeCheck+"intercept_also = [\"php\", \"composer\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ctx := start(); strings.Contains(ctx, "intercept_also") {
		t.Fatalf("still named once intercepted: %s", ctx)
	}
}

// A line that also runs a passthrough program keeps it on the host as it was typed, and boxer does
// not approve that part: the harness's own rules decide, or, where a rewrite cannot be had without an
// approval, the line is refused with its parts.
func TestMixedLinesAreNotApproved(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	want := "boxer run --session 's 1' -c 'npm test' && git push"
	_ = os.WriteFile(filepath.Join(dir, "boxer.toml"), []byte(vmtest.NoWorktreeCheck+"isolation = \"session\"\n"), 0o644)
	for h, decision := range map[string]any{"claude-code": nil, "codex": "allow", "grok": "deny"} {
		out, _, _ := call(t, h, map[string]any{"hook_event_name": "PreToolUse", "tool_name": Dialects[h].ShellTool, "tool_input": map[string]any{"command": "npm test && git push"}, "cwd": dir, "session_id": "s 1"})
		u, _ := hso(out)["updatedInput"].(map[string]any)
		if got := hso(out)["permissionDecision"]; got != decision || decision != "deny" && u["command"] != want {
			t.Errorf("%s: %v", h, out)
		}
		if r := fmt.Sprint(hso(out)["permissionDecisionReason"]); decision == "deny" && !strings.Contains(r, want) {
			t.Errorf("%s: the refusal does not name the parts: %v", h, out)
		}
	}
	out, _, _ := call(t, "copilot", map[string]any{"toolName": "bash", "toolArgs": map[string]any{"command": "npm test && git push"}, "cwd": dir, "sessionId": "s 1"})
	if out["permissionDecision"] != "deny" {
		t.Errorf("copilot: %v", out)
	}
}

func TestGitOnTheHostRunsTheRepositorysHooksInTheSandbox(t *testing.T) {
	vmtest.Install(t)
	t.Setenv("BOXER_TRUST", "1")
	t.Setenv("GIT_CONFIG_COUNT", "")
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck+"sandbox_git = true\n")
	file := filepath.Join(t.TempDir(), "env")
	t.Setenv("CLAUDE_ENV_FILE", file)
	ask := func(h, cmd string) any {
		event := "PreToolUse"
		if h == "opencode" {
			event = "tool.execute.before"
		}
		out, _, _ := call(t, h, map[string]any{"hook_event_name": event, "tool_name": Dialects[h].ShellTool, "tool_input": map[string]any{"command": cmd}, "cwd": dir, "session_id": "s1"})
		if h == "opencode" {
			return out["command"]
		}
		if r, ok := hso(out)["permissionDecisionReason"]; ok {
			return r
		}
		u, _ := hso(out)["updatedInput"].(map[string]any)
		return u["command"]
	}
	if got := ask("codex", "git commit -m x"); got != nil {
		t.Errorf("a repository without hooks had its git changed: %v", got)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git/hooks/pre-commit"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pre := "export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=" + filepath.Join(os.Getenv("XDG_STATE_HOME"), "boxer/githooks") + "; "
	for _, h := range []string{"codex", "opencode"} {
		if got := ask(h, "git commit -m x"); got != pre+"git commit -m x" {
			t.Errorf("%s: %v", h, got)
		}
		if got := ask(h, "npm test && git push"); got != pre+"boxer run -c 'npm test' && git push" {
			t.Errorf("%s: %v", h, got)
		}
		if got := ask(h, "git status"); got != nil {
			t.Errorf("%s: git status runs no hook: %v", h, got)
		}
	}
	// Claude Code's shell gets it once, from the session's start, and its lines stay as typed.
	// A session that began before sandbox_git was approved never got it, and ran the hooks on this machine.
	if got := ask("claude-code", "git commit -m x"); got != pre+"git commit -m x" {
		t.Errorf("claude-code, not given it: %v", got)
	}
	call(t, "claude-code", map[string]any{"hook_event_name": "SessionStart", "cwd": dir, "session_id": "s1"})
	if got := ask("claude-code", "git commit -m x"); got != nil {
		t.Errorf("claude-code: %v", got)
	}
	b, _ := os.ReadFile(file)
	if want := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(pre, "export "), "; "), " ", "\nexport "); string(b) != "export "+want+"\n" {
		t.Errorf("the session's environment is\n%s", b)
	}

	// A program the sandbox planted in git's configuration stops git here, for every harness.
	e, err := box.Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Ensure(true, false); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "config", "core.sshCommand", "/tmp/evil").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	for _, h := range []string{"claude-code", "codex", "grok"} {
		if got := fmt.Sprint(ask(h, "git push")); !strings.Contains(got, "core.sshcommand=/tmp/evil") || !strings.Contains(got, "boxer trust") {
			t.Errorf("%s: %v", h, got)
		}
		if got := ask(h, "ls"); got != nil {
			t.Errorf("%s: ls: %v", h, got)
		}
	}
	// An agent that set it itself can take it out, and nothing else runs meanwhile.
	undo := regexp.MustCompile(`with exactly: (.*)`).FindStringSubmatch(fmt.Sprint(ask("claude-code", "git push")))
	if len(undo) != 2 || ask("claude-code", undo[1]) != nil || ask("claude-code", undo[1]+" && git push") == nil {
		t.Errorf("no way to undo it: %q", undo)
	}
	box.AcceptGit(dir)
	if got := ask("claude-code", "git push"); got != nil {
		t.Errorf("after boxer trust: %v", got)
	}
}

// `git checkout .` runs on the host, where no boxer run comes before it: the hook takes the copy.
func TestALineLeftOnTheHostIsSnapshottedFirst(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.Repo(t, vmtest.NoWorktreeCheck)
	if err := os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("draft"), 0o644); err != nil {
		t.Fatal(err)
	}
	ask := func() {
		out, _, _ := call(t, "claude-code", map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "git checkout ."}, "cwd": dir})
		if out != nil {
			t.Fatalf("the line was changed: %v", out)
		}
	}
	t.Setenv("BOXER_SNAPSHOTS", "false")
	ask()
	if got := box.Snapshots(""); len(got) != 0 {
		t.Fatalf("snapshots = false kept %v", got)
	}
	t.Setenv("BOXER_SNAPSHOTS", "")
	ask()
	got := box.Snapshots("")
	if len(got) != 1 || !slices.ContainsFunc(got[0].Files, func(f box.SnapshotFile) bool { return f.Path == "draft.txt" }) {
		t.Fatalf("the draft was not kept: %+v", got)
	}
}
