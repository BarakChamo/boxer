package install

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BarakChamo/boxer/internal/hook"
)

// Uninstall removes what Install wrote for harness under root, and only that. Merged files keep
// everything that is not boxer's: other hooks, other MCP servers, the rest of AGENTS.md. A file
// or directory boxer's removal leaves empty is deleted, because boxer is what created it, unless
// git tracks it. A failure part-way puts back every file it had changed.
//
// It is the inverse of Install case by case, so the two are kept next to each other in spirit: a
// new write in Install needs its undo here, and TestUninstallUndoesInstall fails until it has one.
func Uninstall(harness, root string) (Result, error) {
	r := &Result{again: "boxer uninstall " + harness}
	switch harness {
	case "claude-code":
		r.unmergeHooks(root, filepath.Join(root, ".claude", "settings.json"))
		r.removeTree(root, filepath.Join(root, ".claude", "skills", "boxer"))
		r.removeFile(root, filepath.Join(root, ".claude", "agents", "boxed.md"))
		r.shared(root, harness, sharedMCP, func() { r.unsetIn(root, filepath.Join(root, ".mcp.json"), "mcpServers", "boxer") })
	case "codex":
		r.unmergeHooks(root, filepath.Join(root, ".codex", "hooks.json"))
		if main := mainRepo(root); main != "" {
			before := len(r.Written)
			r.unmergeHooks(main, filepath.Join(main, ".codex", "hooks.json"))
			if len(r.Written) > before {
				r.Notes = append(r.Notes, "Codex reads hooks from the main checkout for every worktree, so this removed boxer from all of them: "+main)
			}
		}
		r.shared(root, harness, sharedSkill, func() { r.removeTree(root, filepath.Join(root, ".agents", "skills", "boxer")) })
	case "gemini-cli":
		r.unmergeHooks(root, filepath.Join(root, ".gemini", "settings.json"))
		r.unsetIn(root, filepath.Join(root, ".gemini", "settings.json"), "mcpServers", "boxer")
		r.removeSection(root, filepath.Join(root, "GEMINI.md"))
		r.Notes = append(r.Notes, "If tool mode added run_shell_command to tools.exclude in .gemini/settings.json, it was left there: boxer cannot tell it apart from one you added.")
	case "opencode":
		r.removeFile(root, filepath.Join(root, ".opencode", "plugins", "boxer.ts"))
		r.unsetIn(root, opencodeConfig(root), "mcp", "boxer")
		r.shared(root, harness, sharedAgents, func() { r.removeSection(root, filepath.Join(root, "AGENTS.md")) })
	case "grok":
		r.unmergeHooks(root, filepath.Join(root, ".grok", "hooks", "boxer.json"))
		r.shared(root, harness, sharedMCP, func() { r.unsetIn(root, filepath.Join(root, ".mcp.json"), "mcpServers", "boxer") })
		r.shared(root, harness, sharedSkill, func() { r.removeTree(root, filepath.Join(root, ".agents", "skills", "boxer")) })
	case "pi":
		r.removeFile(root, filepath.Join(root, ".pi", "extensions", "boxer.ts"))
		r.shared(root, harness, sharedAgents, func() { r.removeSection(root, filepath.Join(root, "AGENTS.md")) })
	case "kimi":
		r.unsetIn(root, filepath.Join(root, ".kimi-code", "mcp.json"), "mcpServers", "boxer")
		r.shared(root, harness, sharedSkill, func() { r.removeTree(root, filepath.Join(root, ".agents", "skills", "boxer")) })
		r.Notes = append(r.Notes, "Remove the boxer [[hooks]] entries you appended to ~/.kimi-code/config.toml by hand.")
	case "dsh":
		r.removeFile(root, filepath.Join(root, ".dsh", "cordis.patch.yml"))
		r.unmergeHooks(root, filepath.Join(root, ".dsh", "hooks.json"))
		r.shared(root, harness, sharedSkill, func() { r.removeTree(root, filepath.Join(root, ".agents", "skills", "boxer")) })
	default:
		return *r, fmt.Errorf("no project-level install for %q to remove", harness)
	}
	return *r, r.finish()
}

// Files several harnesses install into, and which harnesses use each. Removing one when another
// harness still relies on it uninstalled that harness too: `boxer uninstall grok` deleted Claude
// Code's MCP server and the skill codex, kimi and dsh read.
var (
	sharedMCP    = []string{"claude-code", "grok"}          // .mcp.json mcpServers.boxer
	sharedSkill  = []string{"codex", "grok", "kimi", "dsh"} // .agents/skills/boxer
	sharedAgents = []string{"opencode", "pi"}               // the AGENTS.md section
)

// shared runs remove unless another harness in users is still installed in root.
func (r *Result) shared(root, harness string, users []string, remove func()) {
	var still []string
	for _, u := range users {
		if u != harness && Status(u, root) != "no" {
			still = append(still, u)
		}
	}
	if len(still) > 0 {
		r.Notes = append(r.Notes, "kept a file "+strings.Join(still, ", ")+" also uses; it goes with the last of them")
		return
	}
	remove()
}

// Status reports how much of harness's project layer is in root: "installed", "partial", "no",
// or "n/a" for a harness without one. It only reads. A harness counts as present by its own
// entries, never by a file it shares: `install grok` alone writes the .mcp.json server and the
// .agents skill, and counting those made claude-code, codex, kimi and dsh read "partial".
func Status(harness, root string) string {
	own, shared := projectEntries(harness, root)
	return status(own, shared)
}

// UserStatus is Status for the user-level layer, read where User writes it.
func UserStatus(harness string) string {
	var own []bool
	switch harness {
	case "claude-code":
		own = []bool{hasBoxerHook(filepath.Join(claudeHome(), "settings.json"))}
	case "codex":
		own = []bool{strings.Contains(string(peek(filepath.Join(codexHome(), "config.toml"))), blockStart)}
	case "copilot":
		home := copilotHome()
		own = []bool{
			hasBoxerHook(filepath.Join(home, "hooks", "boxer.json")),
			hasJSONKey(filepath.Join(home, "mcp-config.json"), "mcpServers"),
			exists(filepath.Join(home, "skills", "boxer", "SKILL.md")),
		}
	}
	return status(own, nil)
}

func status(own, shared []bool) string {
	if own == nil {
		return "n/a"
	}
	n := 0
	for _, ok := range own {
		if ok {
			n++
		}
	}
	switch {
	case n == 0:
		return "no"
	case n < len(own) || slices.Contains(shared, false):
		return "partial"
	}
	return "installed"
}

// projectEntries lists, for each thing Install writes for harness, whether it is in root: the
// harness's own entries, and those in files another harness shares.
func projectEntries(h, root string) (own, shared []bool) {
	at := func(rel string) string { return filepath.Join(root, rel) }
	hook := func(rel string) bool { return hasBoxerHook(at(rel)) }
	server := func(rel, section string) bool { return hasJSONKey(at(rel), section) }
	section := func(rel string) bool { return strings.Contains(string(peek(at(rel))), sectionMarker) }
	skill := exists(at(".agents/skills/boxer/SKILL.md"))
	switch h {
	case "claude-code":
		return []bool{hook(".claude/settings.json"), exists(at(".claude/skills/boxer/SKILL.md")), exists(at(".claude/agents/boxed.md"))},
			[]bool{server(".mcp.json", "mcpServers")}
	case "codex":
		// In a linked worktree Codex reads the main repository's hooks, not the worktree's (Install),
		// so those are the ones that say whether it is sandboxed here.
		if main := mainRepo(root); main != "" {
			return []bool{hasBoxerHook(filepath.Join(main, ".codex", "hooks.json"))}, []bool{skill}
		}
		return []bool{hook(".codex/hooks.json")}, []bool{skill}
	case "gemini-cli":
		return []bool{hook(".gemini/settings.json"), server(".gemini/settings.json", "mcpServers"), section("GEMINI.md")}, nil
	case "opencode":
		return []bool{exists(at(".opencode/plugins/boxer.ts")), hasJSONKey(opencodeConfig(root), "mcp")}, []bool{section("AGENTS.md")}
	case "grok":
		return []bool{hook(".grok/hooks/boxer.json")}, []bool{server(".mcp.json", "mcpServers"), skill}
	case "pi":
		return []bool{exists(at(".pi/extensions/boxer.ts"))}, []bool{section("AGENTS.md")}
	case "kimi":
		return []bool{server(".kimi-code/mcp.json", "mcpServers")}, []bool{skill}
	case "dsh":
		return []bool{exists(at(".dsh/cordis.patch.yml")), hook(".dsh/hooks.json")}, []bool{skill}
	}
	return nil, nil
}

// SkillState reports whether the boxer skill is where harness reads skills from, in root or for the
// user: "yes", "no", or "n/a" for a harness boxer gives its section in AGENTS.md or GEMINI.md
// instead. It was one answer for every row, so Codex read "yes" for a skill only Claude Code reads,
// and Copilot "no" with ~/.copilot/skills/boxer installed.
func SkillState(harness, root string) string {
	home, _ := os.UserHomeDir()
	var dirs []string
	switch harness {
	case "claude-code":
		dirs = []string{filepath.Join(root, ".claude"), claudeHome()}
	case "codex", "grok", "kimi", "dsh":
		dirs = []string{filepath.Join(root, ".agents"), filepath.Join(home, ".agents")}
	case "copilot":
		dirs = []string{copilotHome()}
	default:
		return "n/a"
	}
	for _, d := range dirs {
		if filepath.IsAbs(d) && exists(filepath.Join(d, "skills", "boxer", "SKILL.md")) {
			return "yes"
		}
	}
	return "no"
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// boxerHook matches the two forms boxer has written into a hooks file: `boxer hook` and a dialect
// name from the hook table, and the same command with its guard (guardHooks). A search for the text "boxer hook" anywhere in an entry also
// matched a user's `./tools/unboxer hook-audit`, and any lower-case word after it matched a user's
// own `boxer hook audit` wrapper; install deleted both.
var boxerHook = func() *regexp.Regexp {
	var names []string
	for n := range hook.Dialects {
		names = append(names, regexp.QuoteMeta(n))
	}
	slices.Sort(names)
	bare := `boxer hook (?:` + strings.Join(names, "|") + `)`
	return regexp.MustCompile(`^(?:` + bare + `|` + regexp.QuoteMeta(hookGuard) + bare + `; .*)$`)
}()

// isBoxerHook reports whether one hook entry is boxer's own: a command hook, as boxer writes, so an
// "http" entry of the user's that carries the same text is theirs.
func isBoxerHook(v any) bool {
	m, _ := v.(map[string]any)
	c, _ := m["command"].(string)
	return m["type"] == "command" && boxerHook.MatchString(strings.TrimSpace(c))
}

// hasBoxerHook reports whether a JSON hooks file holds boxer's hook.
func hasBoxerHook(path string) bool {
	hooks, _ := readJSON(path)["hooks"].(map[string]any)
	for _, groups := range hooks {
		for _, g := range asSlice(groups) {
			if _, removed := withoutBoxerHooks(g); removed {
				return true
			}
		}
	}
	return false
}

// hasJSONKey reports whether path has a boxer entry under section.
func hasJSONKey(path, section string) bool {
	s, _ := readJSON(path)[section].(map[string]any)
	return s["boxer"] != nil
}

// UninstallUser removes what User wrote for harness.
func UninstallUser(harness string) (Result, error) {
	if err := userDirFor(harness); err != nil {
		return Result{}, err
	}
	r := &Result{again: "boxer uninstall " + harness + " --user"}
	switch harness {
	case "claude-code":
		r.unmergeHooks(claudeHome(), filepath.Join(claudeHome(), "settings.json"))
	case "codex":
		r.removeBlock(filepath.Join(codexHome(), "config.toml"), blockStart, blockEnd)
	case "copilot":
		home := copilotHome()
		r.unmergeHooks(home, filepath.Join(home, "hooks", "boxer.json"))
		r.unsetIn(home, filepath.Join(home, "mcp-config.json"), "mcpServers", "boxer")
		r.removeTree(home, filepath.Join(home, "skills", "boxer"))
	default:
		return *r, fmt.Errorf("no user-level install for %q to remove", harness)
	}
	return *r, r.finish()
}

// UninstallGit removes boxer's block from the post-checkout hook, and the hook itself when boxer's
// block was all it held.
func UninstallGit(repoRoot string) (Result, error) {
	r := &Result{again: "boxer uninstall git"}
	path, _, err := hookPath(repoRoot)
	if err != nil {
		return *r, err
	}
	if dir := filepath.Dir(path); exists(dir) && !isDir(dir) {
		return *r, nil // hooks are off (core.hooksPath = /dev/null), so there is no hook of boxer's
	}
	r.removeBlock(path, gitBlockStart, gitBlockEnd)
	if b := peek(path); r.err == nil && strings.TrimSpace(string(b)) == "#!/bin/sh" {
		r.removeOne(path)
	}
	// A core.hooksPath that named a directory not there yet got it from install.
	r.pruneDirs(repoRoot, filepath.Dir(path))
	return *r, r.finish()
}

// UninstallConductor removes boxer's block from .conductor/settings.toml.
func UninstallConductor(root string) (Result, error) {
	r := &Result{again: "boxer uninstall conductor"}
	path := filepath.Join(root, ".conductor", "settings.toml")
	r.removeBlock(path, conductorTablesStart, conductorTablesEnd)
	r.removeBlock(path, conductorStart, conductorEnd)
	r.pruneDirs(root, filepath.Dir(path))
	return *r, r.finish()
}

// --- the undo of each write ------------------------------------------------------------------

// done records path as changed, once: removing gemini-cli's hooks and then its MCP server from the
// same settings file reported that file twice.
func (r *Result) done(path string) {
	if !slices.Contains(r.Written, path) {
		r.Written = append(r.Written, path)
	}
}

// unmergeHooks drops boxer's hook entries, then the groups and events that held only them, then
// the hooks table if boxer's were all it held, then the file if nothing else is in it.
func (r *Result) unmergeHooks(root, path string) {
	r.editJSON(root, path, func(m map[string]any) {
		hooks, _ := m["hooks"].(map[string]any)
		if stripBoxerHooks(hooks) && len(hooks) == 0 {
			delete(m, "hooks")
		}
	})
}

// stripBoxerHooks takes boxer's entries out of every event's groups, and drops an event that
// held only boxer's. It reports whether it removed anything. An event, group or table the user
// left empty is theirs and stays: `"PreToolUse": []` and `{"matcher": "Bash", "hooks": []}` were
// deleted by an install that had nothing of its own in them, and so is any element boxer does not
// own, a null among them.
func stripBoxerHooks(hooks map[string]any) bool {
	did := false
	for event, groups := range hooks {
		var keep []any
		removed := false
		for _, g := range asSlice(groups) {
			g, r := withoutBoxerHooks(g)
			removed = removed || r
			if g != nil || !r {
				keep = append(keep, g)
			}
		}
		if !removed {
			continue
		}
		did = true
		if len(keep) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = keep
		}
	}
	return did
}

// withoutBoxerHooks returns a hook group with boxer's own entries taken out, or nil when they
// were all it held, and whether it took any out. Only boxer's entries: a group can hold the
// user's hooks beside boxer's under one matcher, and dropping the whole group, as uninstall once
// did, deleted the user's hook too.
func withoutBoxerHooks(g any) (any, bool) {
	m, ok := g.(map[string]any)
	if !ok {
		return g, false
	}
	inner, has := m["hooks"].([]any)
	if !has {
		if isBoxerHook(m) {
			return nil, true
		}
		return m, false
	}
	var rest []any
	for _, h := range inner {
		if !isBoxerHook(h) {
			rest = append(rest, h)
		}
	}
	if len(rest) == len(inner) {
		return m, false
	}
	if len(rest) == 0 {
		return nil, true
	}
	m["hooks"] = rest
	return m, true
}

// unsetIn removes m[section][key], then the section if it is left empty.
func (r *Result) unsetIn(root, path, section, key string) {
	r.editJSON(root, path, func(m map[string]any) {
		s, ok := m[section].(map[string]any)
		if !ok || s[key] == nil {
			return
		}
		delete(s, key)
		if len(s) == 0 {
			delete(m, section)
		}
	})
}

// editJSON applies edit to a JSON file boxer merged into. A file that ends up empty is removed
// unless git tracks it, or it holds only the `$schema` boxer adds to opencode.json: boxer may
// have created it or the user may have, nothing in it says which, and a committed file is the
// user's. A file that does not exist is already uninstalled. One that is not JSON is left alone
// and reported.
func (r *Result) editJSON(root, path string, edit func(map[string]any)) {
	if r.err != nil {
		return
	}
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return
	}
	// A symlinked settings file is edited where it points, and kept when emptied: removing the link
	// left boxer's hooks in the file it named.
	linked := err == nil && fi.Mode()&os.ModeSymlink != 0
	path = realPath(path)
	f, m, err := readJSONFile(path, r.retry())
	if err != nil {
		r.keep(err)
		return
	}
	before, _ := json.Marshal(m)
	edit(m)
	after, _ := json.Marshal(m)
	if string(before) == string(after) {
		return
	}
	if _, onlySchema := m["$schema"]; onlySchema && len(m) == 1 {
		r.Notes = append(r.Notes, path+" now holds only $schema; delete it if boxer created it.")
	} else if len(m) == 0 && !linked && !tracked(path) {
		if r.removeOne(path) {
			r.done(path)
			r.pruneDirs(root, filepath.Dir(path))
		}
		return
	} else if len(m) == 0 {
		r.Notes = append(r.Notes, path+" is now empty and git tracks it, so it was kept; delete it if boxer created it.")
	}
	if r.writeFile(path, f.bytes(m), 0o644) {
		r.done(path)
	}
}

// tracked reports whether git tracks path, which makes it the repository's to delete.
func tracked(path string) bool {
	return exec.Command("git", "-C", filepath.Dir(path), "ls-files", "--error-unmatch", "--", filepath.Base(path)).Run() == nil
}

// isLink reports whether path is a symlink. One that boxer's removal empties is written through
// and kept: deleting the link left boxer's section or block in the file it names.
func isLink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// removeSection takes boxer's instruction section back out of an AGENTS.md or GEMINI.md, with the
// blank-line separator appendSection put before it, and deletes the file if that section was all
// of it and git does not track it. The section is found by its own markers, so one from any
// release comes out.
func (r *Result) removeSection(root, path string) {
	if r.err != nil {
		return
	}
	cur, err := readFile(path, r.retry())
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		r.keep(err)
		return
	}
	s := string(cur)
	i, end := findSection(s)
	if i < 0 {
		if strings.Contains(s, sectionMarker) {
			r.Notes = append(r.Notes, fmt.Sprintf("%s has a boxer section whose heading, release line or last line (%q) was edited; remove it by hand.", path, strings.TrimSpace(sectionLast)))
		}
		return
	}
	start, nl := i, "\n"
	if strings.HasSuffix(s[:i], "\r\n") {
		nl = "\r\n"
	}
	sep := nl + nl
	switch {
	case strings.HasSuffix(s[:i], nl+sep) || (strings.HasSuffix(s[:i], sep) && strings.TrimSpace(s[end:]) == ""):
		start = i - len(sep) // the separator appendSection put after the file's last line
	case strings.HasSuffix(s[:i], sep) && strings.HasPrefix(s[end:], nl):
		// A section with text after it and one blank line before it (placed by hand, or kept in
		// place from an older release): it goes with the blank line after it, so the text on
		// either side keeps the blank line between them. Taking the one before it, as for an
		// appended section, ran the two paragraphs together.
		end += len(nl)
	}
	s = s[:start] + s[end:]
	if strings.TrimSpace(s) == "" && !isLink(path) && !tracked(path) {
		if r.removeOne(path) {
			r.done(path)
		}
		return
	}
	if r.writeFile(path, []byte(s), 0o644) {
		r.done(path)
	}
}

// cutBlock is s without the marked block and the blank line replaceBlock put before it. found is
// false when s has no block; an error means the end marker is missing, and the block would run
// over the user's lines to the end of the file.
func cutBlock(s, start, end string) (string, bool, error) {
	i := strings.Index(s, start)
	if i < 0 {
		return s, false, nil
	}
	j := strings.Index(s[i:], end)
	if j < 0 {
		return s, false, fmt.Errorf("has boxer's start marker but not its end marker (%q)", strings.TrimSpace(end))
	}
	nl := lineEnding([]byte(s))
	stop := i + j + len(end)
	if strings.HasPrefix(s[stop:], nl) {
		stop += len(nl)
	}
	if stop == len(s) && !strings.HasSuffix(s, "\n") {
		// The block ends the file without a newline, which is how replaceBlock appends to a file
		// that had none: the newline and blank line before it go too, and the file ends as it did.
		head := strings.TrimSuffix(s[:i], nl)
		return strings.TrimSuffix(head, nl), true, nil
	}
	from := i
	if strings.HasSuffix(s[:i], nl+nl) {
		from = i - len(nl)
	}
	return s[:from] + s[stop:], true, nil
}

// removeBlock deletes a marked block and the blank line replaceBlock put before it.
func (r *Result) removeBlock(path, start, end string) {
	if r.err != nil {
		return
	}
	cur, err := readFile(path, r.retry())
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		r.keep(err)
		return
	}
	s, found, err := cutBlock(string(cur), start, end)
	if err != nil {
		r.keep(fmt.Errorf("%s %v; not touching it\nfix: remove boxer's block from %s by hand", path, err, path))
		return
	}
	if !found {
		return
	}
	ok := false
	// A file git tracks is the repository's, as for JSON: a committed .conductor/settings.toml
	// that was empty before install stays.
	if strings.TrimSpace(s) == "" && !isLink(path) && !tracked(path) {
		ok = r.removeOne(path)
	} else {
		ok = r.writeFile(path, []byte(s), 0o644)
	}
	if ok {
		r.done(path)
	}
}

func (r *Result) removeFile(root, path string) {
	if r.err != nil {
		return
	}
	if _, err := os.Lstat(path); os.IsNotExist(err) || r.keepForeign(path) {
		return
	}
	if r.removeOne(path) {
		r.done(path)
		r.pruneDirs(root, filepath.Dir(path))
	}
}

// keepForeign reports, with a note, a file of a name boxer uses that boxer did not write.
func (r *Result) keepForeign(path string) bool {
	if ownedCopy(path, r.retry()) == nil {
		return false
	}
	r.Notes = append(r.Notes, path+" was not written by boxer, so it was kept")
	return true
}

// skillFiles is every file a release has put in the skill directory.
var skillFiles = []string{"SKILL.md", "references/BRIEF.md", "scripts/brief", "scripts/run", "scripts/status", "scripts/task"}

// removeTree removes the skill directory boxer copied, one recorded file at a time so a later
// failure can put it back. A file boxer never wrote there is the user's, and stays.
func (r *Result) removeTree(root, dir string) {
	if r.err != nil {
		return
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) || r.keepForeign(filepath.Join(dir, "SKILL.md")) {
		return
	}
	for _, f := range skillFiles {
		p := filepath.Join(dir, f)
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			continue
		}
		if !r.removeOne(p) {
			return
		}
		if d := filepath.Dir(p); d != dir {
			r.pruneDirs(dir, d)
		}
	}
	r.done(dir)
	r.pruneDirs(root, dir)
	if exists(dir) {
		r.Notes = append(r.Notes, dir+" holds files boxer did not write, so they were kept")
	}
}

// pruneDirs removes dir and its parents up to (not including) root while they are empty: the
// .claude/skills or .agents boxer created for its own files.
func (r *Result) pruneDirs(root, dir string) {
	root = filepath.Clean(root)
	for d := filepath.Clean(dir); d != root && strings.HasPrefix(d, root+string(filepath.Separator)); d = filepath.Dir(d) {
		entries, err := os.ReadDir(d)
		if err != nil || len(entries) > 0 {
			return
		}
		fi, err := os.Stat(d)
		if err != nil || os.Remove(d) != nil {
			return
		}
		r.undo = append(r.undo, saved{path: d, mode: fi.Mode().Perm(), dir: true})
	}
}

// sectionHead and sectionLast bound boxer's instruction section: the heading with the release line
// under it, and the last line, which every release since 1.0 has ended on.
const (
	sectionHead = "# boxer sandbox\n" + sectionMarker
	sectionLast = "the exact command to run next.\n"
)

// findSection locates boxer's instruction section in s by its markers, whatever release wrote it
// and whatever it says, and returns its start and end, or -1.
func findSection(s string) (int, int) {
	i := strings.Index(s, sectionHead)
	if i < 0 {
		// A file kept with CRLF line endings carries the section with them too.
		i = strings.Index(s, strings.Replace(sectionHead, "\n", "\r\n", 1))
	}
	if i < 0 {
		return -1, 0
	}
	last := strings.TrimSuffix(sectionLast, "\n")
	j := strings.Index(s[i:], last)
	if j < 0 {
		return -1, 0
	}
	end := i + j + len(last)
	if strings.HasPrefix(s[end:], "\r\n") {
		end += 2
	} else if end < len(s) && s[end] == '\n' {
		end++
	}
	return i, end
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
