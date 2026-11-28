package install

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/BarakChamo/boxer/internal/shim"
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
	// Two blocks, because TOML puts every key after a [table] header inside that table: the
	// top-level keys go before the user's first table, boxer's own tables after everything. One
	// block appended to the end put the executable paths inside whatever table the user's file
	// ended with, where Conductor never looks.
	lines := []string{conductorStart}
	var bins []string
	for _, k := range conductorKeys {
		lines = append(lines, fmt.Sprintf("%s = %q", k[0], filepath.Join(shimDir, k[1])))
		bins = append(bins, k[1])
	}
	top := strings.Join(append(lines, conductorEnd, ""), "\n")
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
	cur, err := readFile(path, "boxer install conductor")
	if err != nil && !os.IsNotExist(err) {
		return Result{}, err
	}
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
	// boxer's lines take the file's line endings, as replaceBlock's do.
	nl := lineEnding(cur)
	top, tables = strings.ReplaceAll(top, "\n", nl), strings.ReplaceAll(tables, "\n", nl)
	out := top + user
	if len(user) > 0 {
		if !strings.HasSuffix(user, "\n") {
			out += nl
			tables = strings.TrimSuffix(tables, nl) // a file without a final newline keeps none
		}
		out += nl
	}
	out += tables
	var probe map[string]any
	if _, err := toml.Decode(out, &probe); err != nil {
		return Result{}, fmt.Errorf("%s: adding boxer's settings would not be valid TOML (%v); not touching it\nfix: add these to %s by hand:\n%s%s", path, err, path, top, tables)
	}
	r := &Result{again: "boxer install conductor"}
	r.plan(path, []byte(out), 0o644)
	// The paths have to exist: on a machine where `boxer shim install --harness` had not run,
	// Conductor was pointed at files that were not there and `integrations` said it was installed.
	// They are boxer's own files in boxer's own directory, so they stay if the settings write
	// fails; the shim installer refuses a file there it did not write.
	shims, err := shim.InstallHarness(shimDir, bins)
	if err != nil {
		return Result{}, fmt.Errorf("cannot write the harness shims Conductor is to run: %s", strings.TrimPrefix(err.Error(), "boxer: "))
	}
	if err := r.commit(); err != nil {
		return *r, err
	}
	r.Written = append(r.Written, shims...)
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

// conductorKeys are the executable settings boxer writes, each with the harness shim it names.
// Conductor documents claude_code_executable_path and codex_executable_path as repository
// settings; OpenCode's path is set in the app's own preferences and its key is not in the
// published table. It is written anyway because an unknown key is inert.
var conductorKeys = [][2]string{
	{"claude_code_executable_path", "claude"},
	{"codex_executable_path", "codex"},
	{"opencode_executable_path", "opencode"},
}

// ConductorStatus reports whether root's Conductor settings carry boxer's block: "installed" when
// they do and every executable it names is there, "partial" when one is missing, and "no".
func ConductorStatus(root string) string {
	s := string(peek(filepath.Join(root, ".conductor", "settings.toml")))
	i := strings.Index(s, conductorStart)
	if i < 0 {
		return "no"
	}
	block := s[i:]
	if j := strings.Index(block, conductorEnd); j >= 0 {
		block = block[:j]
	}
	var keys map[string]any
	if _, err := toml.Decode(block, &keys); err != nil {
		return "partial"
	}
	for _, k := range conductorKeys {
		p, _ := keys[k[0]].(string)
		if fi, err := os.Stat(p); p == "" || err != nil || fi.Mode()&0o111 == 0 {
			return "partial"
		}
	}
	return "installed"
}
