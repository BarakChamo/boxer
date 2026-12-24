// Package mcp is a minimal stdio MCP server exposing boxer_run and boxer_status (R-PKG-3).
// It speaks newline-delimited JSON-RPC 2.0 and nothing beyond what those two tools need.
//
// The MCP lifecycle is also a session signal every harness emits (R-SIG, "MCP initialize" and
// "MCP EOF"): initialize warms the server's own scope when create_on lists "mcp", and stdin EOF
// records the last use, so a harness with no hooks still provisions at session start.
package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/decide"
	"github.com/BarakChamo/boxer/internal/hook"
	"github.com/BarakChamo/boxer/internal/obs"
	"github.com/BarakChamo/boxer/internal/scope"
)

const protocolVersion = "2025-06-18"

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Server serves one client over r/w.
type Server struct {
	Harness string
	Resolve func(cwd, harness string, id scope.Identity) (*box.Env, error)
	Version string
	// heldShown is set once a tool result has carried the held-back keys warning. The CLI prints
	// it on stderr, which an MCP client never shows the model, so it goes in a result, once a
	// session rather than on every call.
	heldShown atomic.Bool

	mu         sync.Mutex // the calls run side by side
	client     string     // the harness on the other end, "" when it is not one boxer knows
	began      time.Time
	quietShown bool
}

// quiet is a warning for the model, once, when the harness's hooks have not run in this session. A tool
// call proves the session is under way.
func (s *Server) quiet(e *box.Env) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quietShown || s.client == "" || s.began.IsZero() {
		return ""
	}
	q := hook.Quiet(e, s.client, s.began)
	if s.quietShown = true; q == "" {
		return ""
	}
	return "boxer: warning: " + q + ". Run every command with this tool, and tell the person.\nboxer: fix: " + hook.QuietFix(s.client) + "\n"
}

// briefURI serves the same brief the hooks inject and `boxer brief` prints, so published content
// never has to carry a rendered copy of anyone's configuration.
const briefURI = "boxer://brief"

var resources = []map[string]any{{
	"uri":         briefURI,
	"name":        "boxer brief",
	"description": "How commands run in this repository: the sandbox, where the worktree is mounted, which programs are intercepted, and which run on the host.",
	"mimeType":    "text/markdown",
}}

var cwdSchema = map[string]any{"type": "string", "description": "Directory to run in: a host path in this repository " +
	"(relative to its worktree) or a path under the guest mount. Defaults to the server's working directory"}

var tools = []map[string]any{
	{
		"name":        "boxer_run",
		"description": "Run a shell command inside this repository's boxer sandbox (a microVM or container with the worktree mounted). Use this instead of the shell tool for build, test, install, and script commands. Returns stdout, stderr, and the exit code.",
		// Claude Code lists MCP tools by name only until the model searches for them. The brief tells
		// it to use this one from the first command, so it asks to be listed whole.
		"_meta": map[string]any{"anthropic/alwaysLoad": true},
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "POSIX shell command line, executed with sh -c"},
				"task":    map[string]any{"type": "string", "description": "Name of a task boxer.toml declares, run instead of a command line; the brief lists them"},
				"cwd":     cwdSchema,
			},
		},
	},
	{
		"name":        "boxer_status",
		"description": "Report the sandbox for the current scope: whether it exists, is running, its image, and the mount path.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"cwd": cwdSchema}},
	},
}

// Serve runs until r is exhausted. EOF is the session's end.
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	defer s.sessionEnd()
	br := bufio.NewReaderSize(r, 1<<20)
	enc := json.NewEncoder(w)
	var mu sync.Mutex
	var werr error
	send := func(r response) {
		mu.Lock()
		defer mu.Unlock()
		if err := enc.Encode(r); err != nil && werr == nil {
			werr = err
		}
	}
	// A tool call runs beside the others: boxer_run can take minutes, and run one at a time it
	// left ping, and every other call, unanswered until it finished.
	var calls sync.WaitGroup
	defer calls.Wait()
	for {
		line, tooLong, rerr := readLine(br, maxRequest)
		if tooLong {
			// One oversized request is the client's mistake, not the end of the session: a
			// bufio.Scanner stopped the server on it, and every later call went unanswered.
			send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "request larger than 16 MB"}})
		}
		if rerr != nil {
			if rerr == io.EOF {
				return nil
			}
			return rerr
		}
		line = bytes.TrimSpace(line)
		if tooLong || len(line) == 0 {
			continue
		}
		// A batch is valid JSON this server does not take: say so, rather than call it unparseable.
		if line[0] == '[' {
			send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "batch requests are not supported; send one request per line"}})
			continue
		}
		if !json.Valid(line) {
			send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		// Valid JSON that is not a request object (`null`, `{}`, `5`) is an invalid request. Read
		// as a notification, `null` and `{}` went unanswered and left a blocking client waiting.
		var req request
		if err := json.Unmarshal(line, &req); line[0] != '{' || err != nil || req.Method == "" {
			id := req.ID
			if id == nil {
				id = json.RawMessage("null")
			}
			send(response{JSONRPC: "2.0", ID: id, Error: &rpcError{-32600, "invalid request: want a JSON-RPC object with a method"}})
			continue
		}
		if req.ID == nil { // notification
			continue
		}
		if req.Method == "tools/call" && bytes.Contains(req.Params, []byte(`"boxer_run"`)) {
			calls.Add(1)
			go func() { defer calls.Done(); send(s.handle(req)) }()
			continue
		}
		send(s.handle(req))
		mu.Lock()
		err := werr
		mu.Unlock()
		if err != nil {
			return err
		}
	}
}

// maxRequest bounds one request line, which the server holds in memory whole.
const maxRequest = 16 << 20

// readLine reads one newline-terminated line of at most max bytes. A longer line is read to its
// end and discarded, and tooLong says so. A last line without a newline is returned with io.EOF.
func readLine(br *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
	for {
		chunk, err := br.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(chunk) > max {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case err == bufio.ErrBufferFull:
			continue
		case err == io.EOF && len(line) > 0:
			return line, tooLong, nil // the next read reports the EOF
		default:
			return line, tooLong, err
		}
	}
}

func (s *Server) handle(req request) response {
	res := response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		s.sessionStart()
		// The client's version when boxer speaks it, as the protocol asks; boxer's own otherwise.
		version := protocolVersion
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		}
		if json.Unmarshal(req.Params, &p) == nil && slices.Contains([]string{"2025-06-18", "2025-03-26", "2024-11-05"}, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		result := map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}},
			"serverInfo":      map[string]any{"name": "boxer", "version": s.Version},
		}
		// The brief, as the server's instructions: a client that shows them to the model gives it
		// the rules before its first command, which is the only time they prevent a denial. Copilot
		// has no session-start hook to inject them, so this is where it can learn them.
		if e, err := s.Resolve("", s.Harness, scope.Identity{}); err == nil {
			ins := box.InstructionsFor(e.Cfg, "")
			s.mu.Lock()
			if s.client = s.Harness; s.client == "" {
				s.client = hook.ClientHarness(p.ClientInfo.Name)
			}
			s.began = time.Now()
			client, began := s.client, s.began
			s.mu.Unlock()
			for _, q := range hook.QuietHarnesses(e) {
				if strings.HasPrefix(q, client+" ") {
					ins += "\nWarning: last time, " + q + ". Until `uname -s` in your shell says Linux, run every command with boxer_run, and tell the person: " + hook.QuietFix(client) + "."
				}
			}
			result["instructions"] = ins
			hook.WatchForQuiet(func() *box.Env { e, _ := s.Resolve("", s.Harness, scope.Identity{}); return e }, client, began)
		}
		res.Result = result
	case "ping":
		res.Result = map[string]any{}
	case "resources/list":
		res.Result = map[string]any{"resources": resources}
	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.URI != briefURI {
			res.Error = &rpcError{-32602, "unknown resource; the only resource is " + briefURI}
			return res
		}
		e, err := s.Resolve("", s.Harness, scope.Identity{})
		if err != nil {
			res.Error = &rpcError{-32603, err.Error()}
			return res
		}
		res.Result = map[string]any{"contents": []map[string]any{
			{"uri": briefURI, "mimeType": "text/markdown", "text": box.InstructionsFor(e.Cfg, "")},
		}}
	case "tools/list":
		res.Result = map[string]any{"tools": s.toolList()}
	case "tools/call":
		var p struct {
			Name string         `json:"name"`
			Args map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			res.Error = &rpcError{-32602, "invalid params"}
			return res
		}
		text, isErr := s.call(p.Name, p.Args)
		res.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}
	default:
		res.Error = &rpcError{-32601, "method not found: " + req.Method}
	}
	return res
}

// toolList is the tool set with boxer_run's description naming what this repository's shell tool
// refuses. Under tool mode a model reads the description before choosing a tool, and a generic
// "use this for build and test commands" sent it to the shell for anything that did not sound like
// one — `uname` under intercept = ["*"] — to be denied and corrected every time.
func (s *Server) toolList() []map[string]any {
	e, err := s.Resolve("", s.Harness, scope.Identity{})
	if err != nil || e.Cfg.Mode != "tool" {
		return tools
	}
	which := "commands that run " + strings.Join(e.Cfg.Intercepted(), ", ")
	if in := e.Cfg.Intercepted(); len(in) == 1 && in[0] == "*" {
		which = "every command except " + strings.Join(e.Cfg.Passthrough, ", ")
	}
	out := make([]map[string]any, len(tools))
	for i, t := range tools {
		c := map[string]any{}
		for k, v := range t {
			c[k] = v
		}
		if c["name"] == "boxer_run" {
			c["description"] = c["description"].(string) + " In this repository the shell tool refuses " + which +
				": run those with this tool from the start, not the shell."
		}
		out[i] = c
	}
	return out
}

// sessionStart warms the server's own scope in the background when configuration allows; the
// initialize response is never delayed by it, and Ensure's per-scope lock makes it a no-op when
// a hook or a first tool call gets there first (R-SIG-1).
func (s *Server) sessionStart() {
	e, err := s.Resolve("", s.Harness, scope.Identity{})
	if err != nil || !config.Has(e.Cfg.CreateOn, "mcp") {
		return
	}
	// MCP carries no session or agent id, so under those isolations the server cannot name the
	// session's VM; warming here would create a second, worktree-keyed one. The hooks own it.
	if e.Cfg.Isolation == "session" || e.Cfg.Isolation == "subagent" {
		return
	}
	// Detached: a client that exits right after initialize must not abort a half-made VM.
	if err := e.UpDetached(); err != nil {
		fmt.Fprintln(e.Stderr, err)
	}
}

// sessionEnd records the last use of the scope, so gc's idle
// clock starts at the session's end rather than its last command.
func (s *Server) sessionEnd() {
	e, err := s.Resolve("", s.Harness, scope.Identity{})
	if err != nil || !config.Has(e.Cfg.CreateOn, "mcp") {
		return
	}
	p := filepath.Join(box.LastUsedDir(), e.Scope.Key)
	now := time.Now()
	if os.Chtimes(p, now, now) != nil {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, nil, 0o644)
	}
}

// resolve maps the tool's cwd to a scope. A live model reads the guest mount path from its brief
// and passes that back; a path under the mount maps to the host worktree. Any other path with no
// worktree falls back to the server's own directory, with a note in the result.
func (s *Server) resolve(cwd string) (*box.Env, string, error) {
	// A relative cwd is relative to the server's worktree, as the tool's schema says; resolved
	// against the process's own directory it was not recognised as this repository and refused.
	if cwd != "" && !filepath.IsAbs(cwd) {
		base, err := s.Resolve("", s.Harness, scope.Identity{})
		if err != nil {
			return nil, "", err
		}
		cwd = filepath.Join(base.Scope.Root, cwd)
	}
	if cwd != "" && otherRepository(cwd) {
		// The server belongs to the repository it was started in. Another repository's
		// sandbox, mounted read-write under that repository's boxer.toml, is not this tool's to
		// run in, and was a way past a harness's own path restrictions. Checked before resolving:
		// when that repository's configuration did not load, the call fell through to running in
		// this one.
		return nil, "", fmt.Errorf("cwd %q is in another repository than this server's; run boxer there instead", cwd)
	}
	e, err := s.Resolve(cwd, s.Harness, scope.Identity{})
	if err == nil || cwd == "" {
		return e, "", err
	}
	base, berr := s.Resolve("", s.Harness, scope.Identity{})
	if berr != nil {
		return nil, "", err
	}
	if mount := base.MountAt(); cwd == mount || strings.HasPrefix(cwd, mount+"/") {
		host := filepath.Join(base.Scope.Root, strings.TrimPrefix(cwd, mount))
		// filepath.Join cleaned any `..`, so a cwd like `<mount>/../other` now points outside the
		// worktree. It must still be this repository: the same check as above, which the mount
		// mapping used to skip.
		if sameRepository(host) {
			if m, merr := s.Resolve(host, s.Harness, scope.Identity{}); merr == nil {
				return m, "", nil
			}
		}
	}
	return base, fmt.Sprintf("note: cwd %q is not inside a git worktree; ran in %s\n", cwd, base.CWD), nil
}

func (s *Server) call(name string, args map[string]any) (text string, isErr bool) {
	// A number where a string belongs was read as empty, and `command: 5` came back as "command
	// (or task) is required".
	for _, k := range []string{"cwd", "command", "task"} {
		if v, ok := args[k]; ok && v != nil {
			if _, isStr := v.(string); !isStr {
				return k + " must be a string", true
			}
		}
	}
	cwd, _ := args["cwd"].(string)
	cmd, _ := args["command"].(string)
	start := time.Now()
	defer func() {
		outcome := obs.OK
		if isErr {
			outcome = obs.Failed
		}
		obs.Emit(obs.Event{Name: obs.MCP, Harness: s.Harness, Outcome: outcome, Duration: time.Since(start),
			Payload: map[string]any{"tool": name, "command": cmd}})
	}()
	e, note, err := s.resolve(cwd)
	if err != nil {
		return err.Error(), true
	}
	if e.HeldBack != "" {
		defer func() {
			if s.heldShown.CompareAndSwap(false, true) {
				text = "boxer: warning: " + e.HeldBack + "\n" + text
			}
		}()
	}
	note = s.quiet(e) + note
	switch name {
	case "boxer_status":
		m, ok, err := e.Exists()
		if err != nil {
			return err.Error(), true
		}
		img, why := e.Image()
		if !ok {
			return note + fmt.Sprintf("scope %s (%s): no sandbox yet; image would be %s (%s); mount %s", e.Scope.Key, e.Scope.Isolation, img, why, e.Cfg.MountAt), false
		}
		out := note + fmt.Sprintf("scope %s (%s): %s, image %s, worktree %s mounted at %s", e.Scope.Key, e.Scope.Isolation, m.State, m.Image, e.Scope.Root, e.Cfg.MountAt)
		// Where a server is reachable is the question an agent asks status most, and the answer
		// differs in every worktree: say it here rather than send the agent to the CLI.
		urls := e.URLs(m)
		ports := box.PortsOf(m)
		for _, g := range sortedKeys(ports) {
			if u, ok := urls[g]; ok {
				out += fmt.Sprintf("\nguest port %s: %s", g, u)
			} else {
				out += fmt.Sprintf("\nguest port %s: %s", g, box.PortURL(m, e.Cfg.Network.Ports, g, ports[g]))
			}
		}
		for _, g := range sortedKeys(urls) {
			if _, ok := ports[g]; !ok {
				out += fmt.Sprintf("\nguest port %s: %s", g, urls[g])
			}
		}
		return out, false
	case "boxer_run":
		// A task by name, as `boxer run --task` runs it: there is no boxer in the guest, so an
		// agent told to run `boxer run --task test` through this tool had no way to.
		taskName, _ := args["task"].(string)
		argv := []string{"sh", "-c", cmd}
		var timeout time.Duration
		var task config.Task
		switch {
		case taskName != "" && strings.TrimSpace(cmd) != "":
			return "give command or task, not both", true
		case taskName != "":
			t, ok := e.Cfg.Tasks[taskName]
			if !ok {
				// The refusal `boxer run --task` prints, with a fix this tool can act on.
				reason, fix := fmt.Sprintf("no task named %q in boxer.toml", taskName), "none declared; add a [tasks] table to boxer.toml"
				if names := e.Cfg.TaskNames(); len(names) > 0 {
					reason += "; it declares " + strings.Join(names, ", ")
					fix = "call boxer_run with task set to one of: " + strings.Join(names, ", ")
				}
				return (&box.Error{Reason: reason, Cause: "NO_SUCH_TASK", Scope: e.Scope, Fix: fix}).Error(), true
			}
			task = t
			argv = []string{"sh", "-c", t.Cmd}
			if len(t.Env) > 0 {
				pre := []string{"env"}
				for _, k := range slices.Sorted(maps.Keys(t.Env)) {
					pre = append(pre, k+"="+t.Env[k])
				}
				argv = append(pre, argv...)
			}
			timeout, _ = time.ParseDuration(t.Timeout) // validated at load
		case strings.TrimSpace(cmd) == "":
			return "command (or task) is required", true
		}
		out := &headTail{max: outputCap}
		e.Stderr = out
		started := time.Now()
		code, err := e.Run(argv, box.RunOpts{Stdin: strings.NewReader(""), Stdout: out, Stderr: out, Timeout: timeout, Task: taskName})
		if err != nil {
			return err.Error(), true
		}
		// The JUnit summary `boxer run` prints, from the task's reports or [results] auto.
		code = e.WithTestResults(task, "", false, started, code, out)
		// The sandbox has none of the person's logins, and git there says only that it could not read one.
		if on := decide.NeedsHost(cmd, e.Cfg.Passthrough); code != 0 && len(on) > 0 {
			fmt.Fprintf(out, "\nboxer: %s ran in the sandbox, without this machine's logins\nboxer: fix: run it with your shell tool, on a line of its own", strings.Join(on, ", "))
		}
		return fmt.Sprintf("%s%s\n[exit %d]", note, strings.TrimRight(out.String(), "\n"), code), code != 0
	default:
		return "unknown tool " + name, true
	}
}

// outputCap bounds what one boxer_run returns: the start and the end of the output, which is where
// a command says what it is doing and how it failed. Unbounded, a chatty command filled the
// server's memory and then the agent's context.
const outputCap = 64 << 10

// headTail keeps the first and the last max bytes written to it and counts what it drops between.
type headTail struct {
	max        int
	head, tail []byte
	dropped    int
}

func (h *headTail) Write(p []byte) (int, error) {
	n := len(p)
	if room := h.max - len(h.head); room > 0 {
		k := min(room, len(p))
		h.head = append(h.head, p[:k]...)
		p = p[k:]
	}
	h.tail = append(h.tail, p...)
	if over := len(h.tail) - h.max; over > 0 {
		h.dropped += over
		h.tail = append(h.tail[:0], h.tail[over:]...)
	}
	return n, nil
}

func (h *headTail) String() string {
	if h.dropped == 0 {
		return string(h.head) + string(h.tail)
	}
	return fmt.Sprintf("%s\n[boxer: %d bytes of output omitted]\n%s", h.head, h.dropped, h.tail)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// otherRepository reports whether dir is inside a git repository other than the one this process
// runs in. A path in no repository (a guest path, a plain directory) is not another repository.
func otherRepository(dir string) bool {
	g, err := scope.Detect(dir)
	return err == nil && g.CommonDir != "" && !sameRepository(dir)
}

// sameRepository reports whether dir is in the repository this process runs in: the same git
// common directory, so any worktree of it counts. Outside a repository there is nothing to keep
// to, and anything is allowed.
func sameRepository(dir string) bool {
	here, err := os.Getwd()
	if err != nil {
		return true
	}
	g0, err0 := scope.Detect(here)
	g1, err1 := scope.Detect(dir)
	if err0 != nil || g0.CommonDir == "" {
		return true
	}
	if err1 != nil || g1.CommonDir == "" {
		return false
	}
	a, _ := filepath.EvalSymlinks(g0.CommonDir)
	b, _ := filepath.EvalSymlinks(g1.CommonDir)
	return a == b
}
