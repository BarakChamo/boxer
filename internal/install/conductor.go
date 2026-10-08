package install

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// Conductor writes `.conductor/settings.toml`, the file Conductor's local Mac app reads for a
// repository (with `settings.local.toml` beside it and `~/.conductor/settings.{toml,managed.toml}`
// above it). The overrides that matter to boxer are the per-harness executable paths: Conductor
// spawns the binary they name, so pointing them at the shims `boxer shim install --harness` writes
// puts the harness itself inside the sandbox. `scripts.setup` warms the sandbox as the workspace is
// created, so the harness does not start against a cold VM.
//
// `conductor.json` is the legacy name and is not written.
func Conductor(root, shimDir string) (Result, error) {
	if shimDir == "" {
		return Result{}, fmt.Errorf("conductor: no shim directory\nfix: boxer shim install --harness claude,codex,opencode, then run `boxer install conductor` again")
	}
	path := filepath.Join(root, ".conductor", "settings.toml")
	q := func(bin string) string { return fmt.Sprintf("%q", filepath.Join(shimDir, bin)) }
	// Two blocks, because TOML puts every key after a [table] header inside that table: the
	// top-level keys go before the user's first table, boxer's own tables after everything. One
	// block appended to the end put the executable paths inside whatever table the user's file
	// ended with, where Conductor never looks.
	top := strings.Join([]string{
		conductorStart,
		"claude_code_executable_path = " + q("claude"),
		"codex_executable_path = " + q("codex"),
		// Conductor documents claude_code_executable_path and codex_executable_path as repository
		// settings; OpenCode's path is set in the app's own preferences and this key is not in the
		// published table. It is written anyway because an unknown key is inert.
		"opencode_executable_path = " + q("opencode"),
		conductorEnd,
		"",
	}, "\n")
	tables := strings.Join([]string{
		conductorTablesStart,
		"[environment_variables]",
		"BOXER_HARNESS_SHIMS = " + fmt.Sprintf("%q", shimDir),
		"",
		"[scripts]",
		`setup = "boxer up --detach && boxer doctor"`,
		`run = "boxer run -- bash"`,
		conductorTablesEnd,
		"",
	}, "\n")
	cur, _ := os.ReadFile(path)
	// The user's bytes are kept exactly as they are, so uninstall can give them back: boxer's
	// top-level keys go first in the file, above anything of the user's, and its tables after a
	// blank line at the end, the way replaceBlock appends.
	user := string(cur)
	for _, b := range [][2]string{{conductorTablesStart, conductorTablesEnd}, {conductorStart, conductorEnd}} {
		var err error
		if user, _, err = cutBlock(user, b[0], b[1]); err != nil {
			return Result{}, fmt.Errorf("%s %v; not touching it\nfix: remove boxer's block from %s by hand, then run `boxer install conductor` again", path, err, path)
		}
	}
	for _, t := range []string{"environment_variables", "scripts"} {
		if regexp.MustCompile(`(?m)^\s*\[` + t + `\]`).MatchString(user) {
			return Result{}, fmt.Errorf("%s already has a [%s] table, and boxer's would be a second one; not touching it\nfix: add these to %s by hand, merging boxer's [%s] lines into yours:\n%s%s", path, t, path, t, top, tables)
		}
	}
	out := top + user
	if len(user) > 0 {
		if !strings.HasSuffix(user, "\n") {
			out += "\n"
			tables = strings.TrimSuffix(tables, "\n") // a file without a final newline keeps none
		}
		out += "\n"
	}
	out += tables
	var probe map[string]any
	if _, err := toml.Decode(out, &probe); err != nil {
		return Result{}, fmt.Errorf("%s: adding boxer's settings would not be valid TOML (%v); not touching it\nfix: add these to %s by hand:\n%s%s", path, err, path, top, tables)
	}
	r := &Result{again: "boxer install conductor"}
	r.plan(path, []byte(out), 0o644)
	if err := r.commit(); err != nil {
		return *r, err
	}
	r.Notes = append(r.Notes,
		"Conductor spawns the executable each *_executable_path names: those are boxer's harness shims, so the harness runs in the sandbox (`boxer shell <harness>`).",
		"Conductor's public API drives cloud workspaces only; a local workspace is still verified by hand (docs/orchestrators.md).")
	return *r, nil
}

const (
	conductorStart       = "# >>> boxer (managed by `boxer install conductor`; do not edit inside)"
	conductorEnd         = "# <<< boxer"
	conductorTablesStart = "# >>> boxer tables (managed by `boxer install conductor`; do not edit inside)"
	conductorTablesEnd   = "# <<< boxer tables"
)

// ConductorInstalled reports whether root's Conductor settings carry boxer's block.
func ConductorInstalled(root string) bool {
	b, err := os.ReadFile(filepath.Join(root, ".conductor", "settings.toml"))
	return err == nil && strings.Contains(string(b), conductorStart)
}
