package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BarakChamo/boxer/internal/box"
)

// A harness that updates, or that a person has not told to trust the project, stops calling boxer's
// hooks and says nothing: every command then runs on this machine as if boxer were not there. OpenCode 2
// did that for weeks. But the same harness still starts boxer's MCP server, so the server can tell: a
// session began and its hooks were never heard from.

// quietAfter is how long after a session's MCP server started its hooks may still be on their way.
var quietAfter = 2 * time.Minute

// heardPath is touched whenever one of the harness's hooks runs in the repository. It is the
// repository's, not the worktree's, because a harness that makes its own worktree starts the server
// outside it. The same path with .quiet holds what a server found missing.
func heardPath(e *box.Env, harness string) string {
	sum := sha256.Sum256([]byte(e.Git.CommonDir))
	return filepath.Join(filepath.Dir(box.LastUsedDir()), "heard", hex.EncodeToString(sum[:6])+"-"+harness)
}

func heard(e *box.Env, harness string) {
	p, now := heardPath(e, harness), time.Now()
	if os.Chtimes(p, now, now) != nil {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, nil, 0o644)
	}
	_ = os.Remove(p + ".quiet")
}

// ClientHarness is the harness an MCP client's name belongs to, or "".
func ClientHarness(client string) string {
	for name := range Dialects {
		if client = strings.ToLower(client); client == name || strings.HasPrefix(client, name+"-") {
			return name
		}
	}
	return ""
}

// startsSessions reports a harness whose hooks run at the start of every session.
func startsSessions(harness string) bool {
	for _, purpose := range Dialects[harness].Events {
		if purpose == "session_start" {
			return true
		}
	}
	return false
}

// Quiet says that harness began a session at began and none of its hooks have run since, or returns "".
// Ask once the model has called a tool, or quietAfter began.
func Quiet(e *box.Env, harness string, began time.Time) string {
	if e == nil || e.Cfg.Mode == "off" || e.Inside() || !startsSessions(harness) {
		return ""
	}
	p, last := heardPath(e, harness), "at all"
	if st, err := os.Stat(p); err == nil {
		// The hook and the server start together, in either order.
		if st.ModTime().After(began.Add(-time.Minute)) {
			return ""
		}
		last = "since " + st.ModTime().Format("2006-01-02 15:04")
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	text := fmt.Sprintf("%s began a session here at %s, and boxer's hooks for it have not run %s: commands typed in its shell may be running on this machine and not in the sandbox",
		harness, began.Format("2006-01-02 15:04"), last)
	_ = os.WriteFile(p+".quiet", []byte(text), 0o644)
	return text
}

// WatchForQuiet notes it when a session that lasts has had no hook.
func WatchForQuiet(resolve func() *box.Env, harness string, began time.Time) {
	time.AfterFunc(quietAfter, func() { Quiet(resolve(), harness, began) })
}

// QuietHarnesses are the warnings that stand: no hook of that harness has run here since.
func QuietHarnesses(e *box.Env) (out []string) {
	for _, name := range names() {
		if b, err := os.ReadFile(heardPath(e, name) + ".quiet"); err == nil {
			out = append(out, string(b))
		}
	}
	return out
}

// QuietFix is what a person can do about it.
func QuietFix(harness string) string {
	return "restart " + harness + " and trust this project if it asks; if it stays quiet, run `boxer install " + harness + "` again and see `boxer doctor`"
}
