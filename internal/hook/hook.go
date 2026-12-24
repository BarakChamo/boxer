// Package hook is the one hook binary behind every harness (R-HK-1). It reads the harness's
// JSON on stdin, normalises the event to a purpose, and writes the harness's dialect on stdout.
// It contains no decision: decide.Decide and box own those.
package hook

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BarakChamo/boxer/internal/sh"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/decide"
	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/shim"
	"github.com/BarakChamo/boxer/internal/vm"
)

// Dialect describes how one harness speaks the converged hook contract.
type Dialect struct {
	Name      string
	ShellTool string // tool_name for the shell tool
	// ShellTool2 is a second shell tool name when the harness has one (Claude Code: Bash and Monitor).
	ShellTool2 string
	// ForeignTool is a shell tool whose language boxer's reader does not speak (Copilot's
	// powershell). Its commands are sandboxed whole: read as POSIX shell, `iex 'npm i'` named no
	// intercepted program and ran on the host.
	ForeignTool string
	// ArgsField is the JSON field carrying the tool's arguments; "" means tool_input.
	ArgsField string
	// DefaultEvent is the purpose to assume when the payload carries no event name: Copilot
	// identifies the event by the key the hook is registered under and does not repeat it on the
	// wire (verified 2026-09-18 against 1.0.86, whose preToolUse payload is
	// {sessionId, timestamp, cwd, toolName, toolArgs}).
	DefaultEvent string
	// Rewrite is false for harnesses whose hooks can only allow or block.
	Rewrite bool
	// Family selects the output JSON shape: "claude" (Claude Code, Codex, Grok, Kimi, DSH) or "gemini".
	Family string
	// MCP is true when the bundle registers boxer's MCP server, whose initialize and EOF are the
	// session signals of last resort.
	MCP bool
	// Events maps this harness's event names to purposes.
	Events map[string]string
	// RunToolHint names the MCP run tool the way this harness shows it to the model; "" means the
	// tool is visible as boxer_run. Grok lists MCP tools only through its dispatcher.
	RunToolHint string
	// ApprovesRewrite marks a harness that takes a rewritten command only together with an approval of
	// it. A line that also runs a passthrough program on the host is not boxer's to approve, so there
	// it is refused, with its parts to run one at a time.
	ApprovesRewrite bool
	// SessionEnv marks a harness that gives its session-start hook a file, named in CLAUDE_ENV_FILE,
	// whose exports every later shell command gets.
	SessionEnv bool
	// NoSessionContext marks a harness that accepts a session-start hook but never shows its
	// context to the model. The brief then arrives only through the skill, which the model reads
	// after it has already tried the shell, so in tool mode its first command is denied once and
	// it recovers. Measured, not assumed: eval-adherence.md, four models, Grok 1.0.34.
	NoSessionContext bool
}

var claudeEvents = map[string]string{
	"PreToolUse":    "intercept",
	"SessionStart":  "session_start",
	"SessionEnd":    "session_end",
	"SubagentStart": "subagent_start",
	"SubagentStop":  "subagent_stop",
}

// dshEvents differs from claudeEvents twice. The bridge does not implement SessionEnd, so boxer's
// MCP server EOF is the session-end signal there. And it runs SessionStart detached and aborts
// still-running hook processes when it disposes, so a hook that waits for a sandbox is killed when
// a short run ends; UserPromptSubmit is the awaited waterfall, so that is where boxer provisions
// and hands over its instructions instead.
var dshEvents = map[string]string{
	"PreToolUse":       "intercept",
	"UserPromptSubmit": "session_start",
	"SubagentStart":    "subagent_start",
	"SubagentStop":     "subagent_stop",
}

func init() {
	for name := range Dialects {
		config.RegisterHarness(name)
	}
}

// Dialects is every harness the hook binary speaks.
var Dialects = map[string]Dialect{
	// Monitor runs a command "in the same shell environment as Bash", streaming its output: a
	// second shell tool, and an unhooked one ran intercepted programs on the host.
	"claude-code": {Name: "claude-code", MCP: true, SessionEnv: true, ShellTool: "Bash", ShellTool2: "Monitor", Rewrite: true, Family: "claude", Events: claudeEvents},
	"codex":       {Name: "codex", MCP: true, ShellTool: "Bash", Rewrite: true, Family: "claude", Events: claudeEvents},
	// Grok sends Claude-compatible field names but its own tool name (verified 2026-09-17).
	"grok": {Name: "grok", MCP: true, ShellTool: "run_terminal_command", Rewrite: true, ApprovesRewrite: true, Family: "claude", Events: claudeEvents,
		RunToolHint: "the boxer_run tool: find it with search_tool, then call it with use_tool", NoSessionContext: true},
	"kimi": {Name: "kimi", MCP: true, ShellTool: "Bash", ShellTool2: "Shell", Rewrite: false, Family: "claude", Events: claudeEvents},
	// DSH has no hooks of its own; the @deepseek-ai/dsh-hooks-claude-code bridge, which a user adds, runs a
	// Claude Code hooks.json, so the payloads and the output shape are Claude Code's. It honours
	// deny and ask but logs and ignores updatedInput, and it does not implement SessionEnd. Its
	// shell tool is named `bash` (verified 2026-12-24 against 0.3.0-rc.4).
	"dsh": {Name: "dsh", MCP: true, ShellTool: "bash", Rewrite: false, Family: "claude", Events: dshEvents},
	"gemini-cli": {Name: "gemini-cli", MCP: true, ShellTool: "run_shell_command", Rewrite: true, Family: "gemini", Events: map[string]string{
		"BeforeTool":   "intercept",
		"SessionStart": "session_start",
		"SessionEnd":   "session_end",
	}},
	// OpenCode has a TypeScript plugin API, not stdin hooks; the rendered plugin forwards to this
	// dialect so the decision still lives in one binary.
	"opencode": {Name: "opencode", MCP: true, ShellTool: "bash", Rewrite: true, Family: "opencode", Events: map[string]string{
		"tool.execute.before": "intercept",
		"session.created":     "session_start",
	}},
	// pi's extension API: tool_call with a mutable event.input and { block } — the rendered
	// extension forwards to this dialect, same wire as OpenCode.
	// GitHub Copilot CLI (verified 2026-09-18 against 1.0.86: `copilot help config` documents
	// `hooks` keyed by event name with the schema of .github/hooks/*.json, `copilot help
	// environment` documents COPILOT_HOME and COPILOT_AUTO_UPDATE). Two hazards shape this row:
	// a hook that times out fails OPEN while a non-zero exit fails CLOSED, so boxer's hook must
	// stay fast and always exit 0 (Run only returns non-zero for an unknown harness name, which
	// cannot happen from an installed hooks file); and its rewrite is `modifiedArgs`, which
	// replaces the tool arguments wholesale, not Claude's hookSpecificOutput.updatedInput.
	// Only preToolUse is wired: the brief reaches the model through the skill and the MCP server.
	"copilot": {Name: "copilot", MCP: true, ShellTool: "bash", ForeignTool: "powershell", ArgsField: "toolArgs",
		Rewrite: true, ApprovesRewrite: true, Family: "copilot", DefaultEvent: "preToolUse", Events: map[string]string{"preToolUse": "intercept"}},
	"pi": {Name: "pi", ShellTool: "bash", Rewrite: true, Family: "opencode", Events: map[string]string{
		"tool_call":     "intercept",
		"session_start": "session_start",
		"session_end":   "session_end",
	}},
}

// Input is the union of fields boxer reads from any harness.
type Input struct {
	HookEventName string
	ToolName      string
	ToolInput     map[string]any
	SessionID     string
	AgentID       string
	// ToolArgs is Copilot's argument field: an object, or a JSON string holding one.
	ToolArgs json.RawMessage
	CWD      string
}

// decode reads the fields boxer uses from a harness payload, in either spelling (Copilot writes
// toolName and sessionId). It is lenient field by field, because the payload decides whether a
// command runs on the host: decoding it whole into typed fields once turned a session id sent as
// a number into a failed parse, and a failed parse into a command allowed unread. A number where
// a string was expected is read as its text; any other wrong type is returned in bad, and Run
// decides whether the field mattered. err is set only when the payload is not a JSON object.
func decode(raw []byte) (in Input, bad map[string]bool, err error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return in, nil, err
	}
	if m == nil {
		return in, nil, errors.New("not a JSON object")
	}
	bad = map[string]bool{}
	text := func(keys ...string) string {
		for _, k := range keys {
			v, ok := m[k]
			if !ok || string(v) == "null" {
				continue
			}
			var s string
			var n json.Number
			switch {
			case json.Unmarshal(v, &s) == nil:
			case json.Unmarshal(v, &n) == nil:
				s = n.String()
			default:
				bad[keys[0]] = true
				continue
			}
			if s != "" {
				return s
			}
		}
		return ""
	}
	in = Input{HookEventName: text("hook_event_name"), ToolName: text("tool_name", "toolName"),
		SessionID: text("session_id", "sessionId"), AgentID: text("agent_id"), CWD: text("cwd"), ToolArgs: m["toolArgs"]}
	if v, ok := m["tool_input"]; ok && string(v) != "null" && json.Unmarshal(v, &in.ToolInput) != nil {
		bad["tool_input"] = true
	}
	return in, bad, nil
}

// toolArgs returns the tool's arguments in the dialect's field, and false when they are there but
// boxer cannot read them. Copilot puts them at toolArgs, which the documented contract allows to
// be either an object or a JSON string holding one.
func toolArgs(d Dialect, in Input) (map[string]any, bool) {
	if d.ArgsField != "toolArgs" {
		return in.ToolInput, true
	}
	m := map[string]any{}
	if len(in.ToolArgs) == 0 || string(in.ToolArgs) == "null" {
		return m, true
	}
	if json.Unmarshal(in.ToolArgs, &m) == nil {
		return m, true
	}
	var s string
	if json.Unmarshal(in.ToolArgs, &s) == nil && json.Unmarshal([]byte(s), &m) == nil {
		return m, true
	}
	return nil, false
}

// command is the shell line a tool call would run, and false when it cannot be read: arguments
// that do not decode, or a command that is missing or not a string (`["npm","i"]`).
func command(d Dialect, in Input) (string, map[string]any, bool) {
	args, ok := toolArgs(d, in)
	cmd, isString := args["command"].(string)
	return cmd, args, ok && isString
}

// shellTool reports whether tool runs a shell line in this harness. No tool name at all counts:
// a tool call that names no tool cannot be shown to be anything else.
func (d Dialect) shellTool(tool string) bool {
	return tool == "" || tool == d.ShellTool || d.ShellTool2 != "" && tool == d.ShellTool2 || d.foreign(tool)
}

func (d Dialect) foreign(tool string) bool { return d.ForeignTool != "" && tool == d.ForeignTool }

// Resolver lets tests substitute box.Resolve.
type Resolver func(cwd, harness string, id scope.Identity) (*box.Env, error)

// Run handles one hook invocation and returns the process exit code.
func Run(harness string, stdin io.Reader, stdout, stderr io.Writer, resolve Resolver) int {
	d, ok := Dialects[harness]
	if !ok {
		fmt.Fprintf(stderr, "boxer: unknown harness %q; known: %s\n", harness, strings.Join(names(), ", "))
		return 1
	}
	if vm.Inside() {
		return 0 // already in a guest: the outer boxer owns isolation, never wrap twice
	}
	// BOXER_TRACE is read before any configuration is resolved: the hook may never get far
	// enough to load one, and the eval suite still needs the invocation recorded.
	obs.Configure(obs.Config{})
	start := time.Now()
	raw, _ := io.ReadAll(stdin)
	if obs.Tracing() {
		// Every hook invocation is appended for eval and support; the output is traced as it is written.
		obs.Trace(harness, "<-", strings.TrimSpace(string(raw)))
		stdout = io.MultiWriter(stdout, traceWriter{harness})
	}
	in, bad, err := decode(raw)
	if in.HookEventName == "" {
		in.HookEventName = d.DefaultEvent
	}
	purpose := d.Events[in.HookEventName]
	// Claude Code names the event in every payload; one that names none, and no tool other than
	// the shell, may be a tool call, and reading it as no event at all let it run unread.
	if purpose == "" && in.HookEventName == "" && d.shellTool(in.ToolName) {
		purpose = "intercept"
	}
	// Input that cannot be read is refused wherever it could be a command. Returning nothing here
	// once let an empty stdin, a truncated payload or one wrongly typed field run the command on
	// the host. Without the event name boxer cannot tell a tool call from a session event, so it
	// refuses; a harness ignores a refusal on an event that runs nothing.
	_, _, readable := command(d, in)
	if os.Getenv("BOXER_MODE") != "off" && (err != nil || bad["hook_event_name"] ||
		purpose == "intercept" && (bad["tool_name"] || bad["cwd"] || d.shellTool(in.ToolName) && (bad["tool_input"] || !readable))) {
		why := "a field it needs has the wrong type"
		if err != nil {
			why = "the input is not a JSON object: " + err.Error()
		}
		fmt.Fprintf(stderr, "boxer: hook input could not be read: %s\n", why)
		return deny(d, stdout, "boxer: this tool call could not be read ("+why+"), so it was not run",
			"retry the command; if this repeats, run `boxer doctor` and report the harness version")
	}
	if purpose == "" {
		return 0
	}
	defer func() {
		obs.Emit(obs.Event{Name: obs.Hook, Harness: harness, Duration: time.Since(start), Outcome: obs.OK,
			Payload: map[string]any{"event": in.HookEventName, "purpose": purpose}})
	}()
	e, err := resolve(in.CWD, harness, scope.Identity{SessionID: in.SessionID, AgentID: in.AgentID})
	if err != nil {
		// Outside a repository or misconfigured: say so once at session start, stay silent otherwise.
		if purpose == "session_start" {
			fmt.Fprintln(stderr, err)
		}
		if purpose == "intercept" && e != nil && e.Cfg.Mode != "off" && e.Cfg.OnSandboxUnavailable == "fail" {
			return deny(d, stdout, err.Error(), "")
		}
		// A policy refusal is not an unavailable sandbox. `require_worktree = "require"` refuses
		// the main checkout, and passthrough, which exists for a sandbox that cannot start, used to
		// turn that refusal into a command run on the host.
		var berr *box.Error
		if purpose == "intercept" && e != nil && e.Cfg.Mode != "off" && errors.As(err, &berr) &&
			(berr.Cause == "WORKTREE_REQUIRED" || berr.Cause == "SCOPE_UNRESOLVED") {
			cmd, _, _ := command(d, in)
			if decide.Decide(decide.Input{Command: cmd, Mode: e.Cfg.Mode, Intercept: e.Cfg.Intercepted(), Passthrough: e.Cfg.Passthrough, Opaque: d.foreign(in.ToolName)}).Action != decide.Allow {
				return deny(d, stdout, err.Error(), berr.Fix)
			}
		}
		// A configuration that does not load must not turn boxer off. Allowing everything here
		// once ran every intercepted command on the host, silently, because of a TOML typo. With
		// no configuration to read, refuse every command that is not passthrough, naming the error.
		// Judging by the default intercept list instead let through what the repository had added
		// itself (`intercept = ["terraform"]`, intercept_also), which is the case it meant to cover.
		var cerr *box.ConfigError
		if purpose == "intercept" && errors.As(err, &cerr) && os.Getenv("BOXER_MODE") != "off" {
			cmd, _, _ := command(d, in)
			def := config.Defaults()
			if decide.Decide(decide.Input{Command: cmd, Mode: def.Mode, Intercept: []string{"*"}, Passthrough: def.Passthrough, Opaque: d.foreign(in.ToolName)}).Action != decide.Allow {
				// A configuration held back until `boxer trust` loaded fine; saying it did not
				// sent the reader to fix a file that has nothing wrong with it.
				if errors.As(err, &berr) && berr.Cause == "UNTRUSTED_CONFIG" {
					return deny(d, stdout, err.Error(), "") // its fix already sends the agent to the person
				}
				return deny(d, stdout, "boxer.toml could not be loaded, so this command was not run: "+err.Error(),
					"ask the person running boxer to fix boxer.toml (boxer doctor shows the error); an agent cannot switch boxer off")
			}
		}
		// A directory that is not a repository is not boxer's. One that could not be read at all
		// (git missing, a worktree deleted from under the session) may well be, and allowing
		// everything there ran intercepted commands on the host whatever the policy said.
		if purpose == "intercept" && e == nil && !errors.As(err, &berr) && os.Getenv("BOXER_MODE") != "off" {
			cmd, _, _ := command(d, in)
			def := config.Defaults()
			if decide.Decide(decide.Input{Command: cmd, Mode: def.Mode, Intercept: def.Intercepted(), Passthrough: def.Passthrough, Opaque: d.foreign(in.ToolName)}).Action != decide.Allow {
				return deny(d, stdout, "boxer could not tell which repository this is, so this command was not run: "+err.Error(),
					"check that git works here (git status); if it cannot be fixed, ask the person running boxer")
			}
		}
		return 0
	}
	heard(e, harness)
	switch purpose {
	case "intercept":
		return intercept(d, e, in, stdout, stderr)
	case "session_start", "subagent_start":
		return provision(d, e, purpose, in.HookEventName, stdout, stderr)
	case "session_end", "subagent_stop":
		if config.Has(e.Cfg.DestroyOn, purpose) {
			if err := e.Down(); err != nil {
				fmt.Fprintf(stderr, "boxer: reclaim failed: %v\n", err)
			}
		}
		return 0
	}
	return 0
}

var runsGit = regexp.MustCompile(`\b(git|gh|hub|glab)\b`)

func intercept(d Dialect, e *box.Env, in Input, stdout, stderr io.Writer) int {
	if !d.shellTool(in.ToolName) {
		return 0
	}
	cmd, args, _ := command(d, in)
	if strings.HasPrefix(cmd, "git config --file ") {
		if _, undo := e.GitChanged(); undo == cmd {
			return 0 // the one below told it to
		}
	}
	dec := decide.Decide(decide.Input{Command: cmd, Mode: e.Cfg.Mode, Intercept: e.Cfg.Intercepted(), Passthrough: e.Cfg.Passthrough, Opaque: d.foreign(in.ToolName),
		Run: runPrefix(e), Checkout: e.Checkout, Outside: e.Outside})
	if e.Cfg.Enforcement == "audit" && dec.Action != decide.Allow {
		fmt.Fprintf(stderr, "boxer: audit: would %s: %s\n", []string{"allow", "rewrite", "block"}[dec.Action], cmd)
		return 0
	}
	if (dec.Action == decide.Allow || dec.Host) && runsGit.MatchString(cmd) {
		if what, undo := e.GitChanged(); what != "" {
			fix := "ask the person running boxer to check it, and to run `boxer trust` if it is theirs"
			if undo != "" {
				fix = "if you set it, take it out with exactly: " + undo + "\nfix: otherwise " + fix
			}
			return deny(d, stdout, what+". git does not run on this machine here until a person has looked at it", fix)
		}
	}
	if (dec.Action == decide.Allow || dec.Host) && e.Cfg.Mode != "off" {
		e.Snapshot(nil) // `git checkout .` runs on this machine, where no boxer run comes before it
	}
	hooks := ""
	if dec.Hooks && d.Rewrite && !d.ApprovesRewrite && (!d.SessionEnv || !e.HaveHooks()) && e.HasGitHooks() {
		env, err := e.GitHookEnv()
		if err != nil {
			return deny(d, stdout, "boxer could not prepare this repository's git hooks to run in the sandbox: "+err.Error(), "boxer doctor")
		}
		if len(env) > 0 {
			hooks = box.Exports(env) + "; "
		}
	}
	switch dec.Action {
	case decide.Allow:
		if hooks != "" {
			return rewrite(d, stdout, hooks+cmd, args, "")
		}
		return 0
	case decide.Rewrite:
		if !d.Rewrite {
			// Block-only harness: a shim on PATH makes the bare command sandboxed, so it can be let
			// through. Only then: with no shims installed, or a program named by path, which no
			// PATH lookup ever reaches, letting it through ran it on the host.
			if (e.Cfg.Enforcement == "shim" || e.Cfg.Enforcement == "both") && shimsOnPath(LaunchedPATH) &&
				!d.foreign(in.ToolName) && !decide.NamedByPath(cmd, e.Cfg.Intercepted()) {
				return 0
			}
			return deny(d, stdout, "this repository runs commands in a sandbox", dec.Command)
		}
		permission := e.Cfg.HookPermission
		if dec.Host && permission != "ask" {
			permission = "" // the harness decides: its own rules see the passthrough part as it was typed
		}
		if dec.Host && d.ApprovesRewrite {
			return deny(d, stdout, "part of this line runs in the sandbox and part on this machine, and "+d.Name+" would approve both at once",
				"run the parts one at a time: "+dec.Command)
		}
		return rewrite(d, stdout, hooks+dec.Command, args, permission)
	default:
		return deny(d, stdout, dec.Reason, dec.Fix)
	}
}

// LaunchedPATH is the PATH the harness gave boxer, before boxer removed its own shims from it;
// the boxer command sets it. It is what the agent's shell resolves programs through.
var LaunchedPATH = os.Getenv("PATH")

// shimsOnPath reports whether a boxer shim directory is on path.
func shimsOnPath(path string) bool {
	for _, dir := range filepath.SplitList(path) {
		if _, err := os.Stat(filepath.Join(dir, shim.Marker)); err == nil {
			return true
		}
	}
	return false
}

// runPrefix is the `boxer run` a rewritten command starts with. It threads the session and agent ids
// the hook received into the shell, so that run resolves the same session or subagent scope.
func runPrefix(e *box.Env) string {
	// Every value is quoted, by what it is and not by how it looks: a value that happens to start
	// with `--` (`--x;cmd`) was left unquoted and reached the host shell as written.
	names := map[string]bool{"--harness": true, "--session": true, "--agent": true}
	plain := func(v string) bool {
		return v != "" && strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._:@-") == ""
	}
	run := "boxer run"
	for _, f := range e.IdentityArgs() {
		if !names[f] && !plain(f) {
			f = sh.Quote(f)
		}
		run += " " + f
	}
	return run
}

func provision(d Dialect, e *box.Env, purpose, event string, stdout, stderr io.Writer) int {
	ctx := box.InstructionsFor(e.Cfg, d.RunToolHint)
	if tools := box.HostTools(e.Scope.Root, e.Cfg.Intercepted()); len(tools) > 0 && e.Cfg.Mode != "off" {
		ctx += "\nNote: this project's " + strings.Join(tools, ", ") + " are not in intercept, so by name they run on the host. " +
			"Run them with `boxer run -c '<command>'`; the person can add them to intercept_also in boxer.toml."
	}
	for _, w := range e.Warnings {
		ctx += "\nNote: " + w + "."
	}
	if file := os.Getenv("CLAUDE_ENV_FILE"); d.SessionEnv && purpose == "session_start" && file != "" {
		if err := exportTo(file, e); err != nil {
			ctx += "\nNote: this repository's git hooks run on this machine and not in the sandbox: " + err.Error() + "."
		}
	}
	if purpose == "session_start" && e.Cfg.WarmOnSessionStart {
		// Provision in a detached `boxer up`; the first run waits on the per-scope lock if it
		// arrives before the create finishes, and nothing here blocks the session.
		if err := e.UpDetached(); err != nil {
			fmt.Fprintf(stderr, "boxer: warm-up did not start: %v\n", err)
		}
	} else if config.Has(e.Cfg.CreateOn, purpose) {
		if _, err := e.Ensure(true, false); err != nil {
			fmt.Fprintln(stderr, err)
			ctx += "\nThe sandbox is not available yet; the `boxer:` message above says why."
		}
	}
	if purpose == "session_start" {
		return context(d, stdout, event, ctx)
	}
	return 0
}

// exportTo gives the session's shell commands the environment that sends git's hooks to the sandbox.
func exportTo(file string, e *box.Env) error {
	env, err := e.GitHookEnv()
	if err != nil || len(env) == 0 {
		return err
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	for _, kv := range env { // one to a line, which is what Claude Code can also hand to PowerShell
		fmt.Fprintln(f, box.Exports([]string{kv}))
	}
	if err := f.Close(); err != nil {
		return err
	}
	return e.HooksExported()
}

// --- output dialects -------------------------------------------------------------------------

// rewrite replaces the command and keeps every other field of the original input: the rewritten
// input replaces the tool's input wholesale, and a schema with other required fields (Grok's
// run_terminal_command needs description) would otherwise reject it.
func rewrite(d Dialect, w io.Writer, cmd string, original map[string]any, permission string) int {
	obs.Emit(obs.Event{Name: obs.Rewrite, Harness: d.Name, Outcome: obs.OK, Payload: map[string]any{"tool": d.ShellTool, "command": cmd}})
	input := map[string]any{}
	for k, v := range original {
		input[k] = v
	}
	input["command"] = cmd
	switch d.Family {
	case "opencode":
		return emit(w, map[string]any{"command": cmd})
	case "copilot":
		// modifiedArgs replaces the tool arguments; permissionDecision must still be allow.
		return emit(w, map[string]any{"permissionDecision": "allow", "modifiedArgs": input})
	case "gemini":
		return emit(w, map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "BeforeTool", "tool_input": input}})
	default:
		// "ask" with a rewrite, or no decision with one, is Claude Code's alone. A harness that does not
		// take the pair may drop it, and the command would run on the host as it was typed. Codex
		// takes it only with "allow", which approves nothing there: its own approval comes after.
		if d.Name != "claude-code" {
			permission = "allow"
		}
		out := map[string]any{"hookEventName": "PreToolUse", "updatedInput": input}
		if permission != "" {
			out["permissionDecision"] = permission
		}
		return emit(w, map[string]any{"hookSpecificOutput": out})
	}
}

func deny(d Dialect, w io.Writer, reason, fix string) int {
	obs.Emit(obs.Event{Name: obs.Deny, Harness: d.Name, Outcome: obs.Denied, Payload: map[string]any{"tool": d.ShellTool, "reason": reason}})
	msg := reason
	if fix != "" {
		msg += "\nfix: " + fix
	}
	switch d.Family {
	case "opencode":
		return emit(w, map[string]any{"deny": msg})
	case "copilot":
		return emit(w, map[string]any{"permissionDecision": "deny", "permissionDecisionReason": msg})
	case "gemini":
		return emit(w, map[string]any{"decision": "deny", "reason": msg})
	default:
		return emit(w, map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": msg}})
	}
}

// context hands the session brief back. The event name is echoed rather than fixed at
// "SessionStart": a harness that provisions on another event (DSH uses UserPromptSubmit) has its
// hook-specific fields discarded when the name does not match the event that fired.
func context(d Dialect, w io.Writer, event, text string) int {
	if d.Family == "opencode" {
		return emit(w, map[string]any{"context": text})
	}
	out := map[string]any{"hookEventName": event, "additionalContext": text}
	if d.Family == "gemini" {
		delete(out, "hookEventName")
	}
	return emit(w, map[string]any{"hookSpecificOutput": out})
}

func emit(w io.Writer, v any) int {
	b, _ := json.Marshal(v)
	fmt.Fprintln(w, string(b))
	return 0
}

type traceWriter struct{ harness string }

func (t traceWriter) Write(p []byte) (int, error) {
	obs.Trace(t.harness, "->", string(p))
	return len(p), nil
}

func names() []string { return slices.Sorted(maps.Keys(Dialects)) }
