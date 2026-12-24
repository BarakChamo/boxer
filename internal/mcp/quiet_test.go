package mcp

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/hook"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

// A harness whose hooks have stopped still starts this server, which is how anyone gets to know.
func TestASessionWhoseHooksNeverRanSaysSo(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	session := func(client string) (instructions, first, second string) {
		status := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"boxer_status","arguments":{}}}`
		s := &Server{Resolve: box.Resolve}
		r, w := io.Pipe()
		or, ow := io.Pipe()
		go func() { _ = s.Serve(r, ow); _ = ow.Close() }()
		dec := json.NewDecoder(or)
		ask := func(line string) (m map[string]any) {
			go func() { _, _ = io.WriteString(w, line+"\n") }()
			if err := dec.Decode(&m); err != nil {
				t.Fatal(err)
			}
			return m
		}
		ini := ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"` + client + `"}}}`)
		instructions, _ = ini["result"].(map[string]any)["instructions"].(string)
		first, second = text(ask(status)), text(ask(status))
		_ = w.Close()
		return
	}
	const quiet = "hooks for it have not run"
	ins, first, second := session("codex-mcp-client")
	if strings.Contains(ins, quiet) || !strings.Contains(first, "codex began a session") || !strings.Contains(first, quiet) || strings.Contains(second, quiet) {
		t.Errorf("the first session:\n%s\n--\n%s\n--\n%s", ins, first, second)
	}
	if ins, _, _ = session("codex-mcp-client"); !strings.Contains(ins, quiet) || !strings.Contains(ins, "boxer install codex") {
		t.Errorf("the next session is not told: %s", ins)
	}
	if ins, first, _ = session("copilot"); strings.Contains(ins+first, quiet) {
		t.Errorf("a harness with no session hook: %s", first)
	}
	if _, first, _ = session("some-editor"); strings.Contains(first, quiet) {
		t.Errorf("a client boxer does not know: %s", first)
	}
	hook.Run("codex", strings.NewReader(`{"hook_event_name":"SessionStart","cwd":"`+dir+`"}`), io.Discard, io.Discard, box.Resolve)
	if ins, first, _ = session("codex-mcp-client"); strings.Contains(ins+first, quiet) {
		t.Errorf("once a hook has run: %s", first)
	}
	e, _ := box.Resolve(dir, "", scope.Identity{})
	if q := hook.QuietHarnesses(e); len(q) != 0 {
		t.Errorf("still standing: %v", q)
	}
}
