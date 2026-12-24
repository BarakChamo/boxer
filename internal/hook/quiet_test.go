package hook

import (
	"strings"
	"testing"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
	"github.com/BarakChamo/boxer/internal/scope"
	"github.com/BarakChamo/boxer/internal/vmtest"
)

func TestClientHarness(t *testing.T) {
	for client, want := range map[string]string{"claude-code": "claude-code", "codex-mcp-client": "codex", "Codex-MCP-Client": "codex", "codexium": "", "cursor": "", "": ""} {
		if got := ClientHarness(client); got != want {
			t.Errorf("%q: %q, want %q", client, got, want)
		}
	}
}

// A session whose hooks have not run is a warning that stands until one does; one that has just begun,
// or whose harness has no hook for it, is not.
func TestAQuietHarnessIsNoticedUntilAHookRuns(t *testing.T) {
	vmtest.Install(t)
	dir := vmtest.RepoIn(t, vmtest.NoWorktreeCheck)
	e, err := box.Resolve(dir, "", scope.Identity{})
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if Quiet(nil, "codex", began) != "" || Quiet(e, "copilot", began) != "" || len(QuietHarnesses(e)) != 0 {
		t.Error("a warning with nothing to warn of")
	}
	if got := Quiet(e, "codex", began); !strings.Contains(got, "have not run at all") {
		t.Errorf("never heard: %q", got)
	}
	if got := QuietHarnesses(e); len(got) != 1 {
		t.Errorf("standing: %v", got)
	}
	heard(e, "codex")
	if got := QuietHarnesses(e); len(got) != 0 {
		t.Errorf("after a hook ran: %v", got)
	}
	if got := Quiet(e, "codex", began.Add(30*time.Second)); got != "" {
		t.Errorf("the hook and the server start in either order: %q", got)
	}
	if got := Quiet(e, "codex", began.Add(time.Hour)); !strings.Contains(got, "have not run since") {
		t.Errorf("heard an hour before the session: %q", got)
	}
	if fix := QuietFix("codex"); !strings.Contains(fix, "boxer install codex") {
		t.Error(fix)
	}
	heard(e, "codex")
	old := quietAfter
	quietAfter = time.Millisecond
	defer func() { quietAfter = old }()
	WatchForQuiet(func() *box.Env { return e }, "codex", began.Add(time.Hour))
	for i := 0; len(QuietHarnesses(e)) == 0; i++ {
		if i > 200 {
			t.Fatal("a session that lasts is not watched")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.Cfg.Mode = "off"
	if Quiet(e, "codex", began.Add(time.Hour)) != "" {
		t.Error("boxer is off here, and hooks have nothing to do")
	}
}
