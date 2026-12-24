// Package install places boxer's hooks, run tool, and instruction into a repository's own
// harness configuration. A user-level plugin is invisible to a harness that an orchestrator
// launches with its own config directory (T3 Code sets CLAUDE_CONFIG_DIR; Paperclip manages
// CLAUDE_CONFIG_DIR and CODEX_HOME), so the project layer is the one every launcher reads.
//
// Installing both the plugin and the project layer is safe: the second hook sees a command that
// already begins with `boxer run` and allows it, provisioning is idempotent, and a boxer inside
// the guest sees BOXER_INSIDE and does nothing.
package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/BarakChamo/boxer/internal/bundle"
	"github.com/BarakChamo/boxer/internal/config"
	"github.com/BarakChamo/boxer/internal/hook"
	"github.com/BarakChamo/boxer/internal/scope"
)

// mainRepo is the main repository's working tree when root is a linked worktree, and "" otherwise
// (including when root is not a git repository at all, or the main working tree cannot be reached —
// a bare main repository has none).
func mainRepo(root string) string {
	g, err := scope.Detect(root)
	if err != nil || !g.Linked {
		return ""
	}
	// CommonDir is the main repository's .git directory; its parent is that working tree. A bare
	// main repository's common directory is the repository itself (proj.git), whose parent is
	// not a working tree, and writing there put hooks outside every repository.
	if filepath.Base(g.CommonDir) != ".git" {
		return ""
	}
	main := filepath.Dir(g.CommonDir)
	if main == "" || main == root {
		return ""
	}
	if fi, err := os.Stat(main); err != nil || !fi.IsDir() {
		return ""
	}
	return main
}

// Result reports what Install did. A failure is kept here rather than returned at every call
// site: the file writers are a long list of one-liners, and threading an error through each of
// them buried the shape of the installer. The first failure stops the later steps and is returned
// by Install, which is what matters — `boxer install` used to report success having written
// nothing at all.
//
// The writers of an install only plan: commit writes once every file has been read and accepted.
// A refusal part-way through (a malformed .mcp.json after .claude/settings.json was merged) used
// to leave the files before it written, half an install the user then had to find and undo.
//
// Every change also records the file as it was, so a write that fails part-way (a read-only
// directory, a full disk) puts back the ones before it, and `boxer install a b` can put back a's
// files when b is refused. Uninstall changes files as it goes and rolls back the same way.
type Result struct {
	Written []string
	Notes   []string
	err     error
	pending []write
	undo    []saved
	again   string // the command that retries this one, for a fix line
}

type write struct {
	path string
	data []byte
	mode os.FileMode
}

// saved is a file as it was before this Result first changed it, and the directories that change
// created. link is where path pointed when it was a symlink: data and mode are then the target's.
// A directory uninstall removed is saved with dir set, so it comes back with its own mode.
type saved struct {
	path    string
	data    []byte
	mode    os.FileMode
	existed bool
	link    string
	dir     bool
	dirs    []string
}

func (r *Result) plan(path string, data []byte, mode os.FileMode) {
	r.pending = append(r.pending, write{path, data, mode})
}

// commit writes what was planned, unless a step has failed. Every target is looked at before the
// first write: opening a FIFO for writing waits for a reader that never comes, and a refusal found
// half-way left the files before it written until rollback.
func (r *Result) commit() error {
	for _, w := range r.pending {
		if r.err == nil {
			r.keep(writable(w.path, r.retry()))
		}
	}
	for _, w := range r.pending {
		if r.err != nil {
			break
		}
		if r.writeFile(w.path, w.data, w.mode) {
			r.Written = append(r.Written, w.path)
		}
	}
	r.pending = nil
	return r.finish()
}

// finish puts back what this Result changed when a step failed, and returns that failure.
func (r *Result) finish() error {
	if r.err != nil {
		r.Rollback()
		r.Written = nil
	}
	return r.err
}

// save records path as it is now, the first time this Result is about to change it.
func (r *Result) save(path string) {
	for _, s := range r.undo {
		if s.path == path {
			return
		}
	}
	s := saved{path: path}
	// The mode of the file a symlink names, not the link's own: rollback chmods through the link,
	// and gave a linked AGENTS.md's target the link's 0755.
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		s.link, _ = os.Readlink(path)
	}
	if fi, err := os.Stat(path); err == nil {
		s.existed, s.mode = true, fi.Mode().Perm()
		s.data, _ = config.ReadGuestFile(path, "", maxRead)
	}
	s.dirs = missingDirs(path)
	r.undo = append(r.undo, s)
}

// missingDirs lists path's parent directories that do not exist yet, deepest first.
func missingDirs(path string) []string {
	var dirs []string
	for d := filepath.Dir(path); d != filepath.Dir(d); d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			break
		}
		dirs = append(dirs, d)
	}
	return dirs
}

// maxRead is the most boxer reads of any file it edits; a settings file or AGENTS.md larger than
// this is not one.
const maxRead = 32 << 20

// readFile reads a file boxer is about to edit. A missing file is an error os.IsNotExist
// recognises. Anything that is not a readable regular file is refused with the reason and a fix:
// a FIFO hung install, uninstall and `integrations --json` until they were killed, and a symlink
// loop or a directory came back as a bare system error.
func readFile(path, again string) ([]byte, error) {
	b, err := config.ReadGuestFile(path, "", maxRead)
	if err == nil || os.IsNotExist(err) {
		return b, err
	}
	if derr := dirInTheWay(path, again); derr != nil {
		return nil, derr
	}
	if errors.Is(err, config.ErrNotRegular) {
		return nil, notRegular(path, again)
	}
	if errors.Is(err, config.ErrTooLarge) {
		return nil, fmt.Errorf("%s is larger than any file boxer edits (%d MB); not touching it\nfix: check that %s is the file you meant, move it aside if not, then run `%s` again", path, maxRead>>20, path, again)
	}
	return nil, fmt.Errorf("cannot read %s (%v); not touching it\nfix: make %s a readable file, or remove it (a symlink that points at itself is the usual cause of \"too many levels of symbolic links\"), then run `%s` again", path, err, path, again)
}

func notRegular(path, again string) error {
	return fmt.Errorf("%s is not a regular file (a FIFO, socket or device); not touching it\nfix: remove or rename %s, then run `%s` again", path, path, again)
}

// peek reads a file for a check that only looks, such as `integrations`: nil when it cannot be
// read, and never blocking on a FIFO.
func peek(path string) []byte {
	b, _ := config.ReadGuestFile(path, "", maxRead)
	return b
}

// writable is nil when path can be written as a regular file: it is absent, a regular file, or a
// symlink to one. A symlink to nothing is refused: writing through it created the file it names,
// which uninstall could not tell from the user's, so it deleted the user's link and left boxer's
// file.
func writable(path, again string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil // absent; a parent in the way is reported by the write
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if fi, err = os.Stat(path); os.IsNotExist(err) {
			link, _ := os.Readlink(path)
			return fmt.Errorf("%s is a symlink to %s, which does not exist; not writing through it\nfix: create the file it names, or remove the link, then run `%s` again", path, link, again)
		} else if err != nil {
			return fmt.Errorf("cannot follow the symlink at %s (%v); not touching it\nfix: point %s at a real file, or remove it, then run `%s` again", path, err, path, again)
		}
	}
	if derr := dirInTheWay(path, again); derr != nil {
		return derr
	}
	if !fi.Mode().IsRegular() {
		return notRegular(path, again)
	}
	return nil
}

// render writes harness's published view into a new temporary directory, and returns it with the
// function that removes it. An interrupt removes it as well: a deferred RemoveAll does not run when
// SIGINT ends the process, and every interrupted install left a boxer-install-* directory behind.
func render(harness, version, prefix string) (string, func(), error) {
	tmp, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", nil, err
	}
	sigs, done := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case s := <-sigs:
			_ = os.RemoveAll(tmp)
			// With nothing listening any more, the signal's default action ends the process as it
			// would have.
			signal.Stop(sigs)
			_ = syscall.Kill(os.Getpid(), s.(syscall.Signal))
		case <-done:
		}
	}()
	cleanup := func() {
		signal.Stop(sigs)
		close(done)
		_ = os.RemoveAll(tmp)
	}
	if _, err := bundle.Render(harness, version, tmp); err != nil {
		cleanup()
		return "", nil, err
	}
	return tmp, cleanup, nil
}

// writeFile writes path, having recorded what it was.
func (r *Result) writeFile(path string, data []byte, mode os.FileMode) bool {
	r.save(path)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, data, mode)
	}
	return r.changed(path, err)
}

// removeOne deletes path, having recorded what it was.
func (r *Result) removeOne(path string) bool {
	r.save(path)
	return r.changed(path, os.Remove(path))
}

// changed keeps a failed change as the error, with the fix: a bare "permission denied" left the
// reader with half an install and no next command.
func (r *Result) changed(path string, err error) bool {
	if err == nil {
		return true
	}
	if derr := dirInTheWay(path, r.retry()); derr != nil {
		r.keep(derr)
	} else {
		r.keep(fmt.Errorf("cannot change %s (%v); every file was put back as it was\nfix: make %s and its directory writable, then run `%s` again", path, err, path, r.retry()))
	}
	return false
}

// dirInTheWay is the refusal for a directory where boxer reads or writes a file, or nil: "make it
// writable", the fix for every other failure, does nothing for a directory.
func dirInTheWay(path, again string) error {
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		return nil
	}
	return fmt.Errorf("%s is a directory where boxer expects a file; every file was put back as it was\nfix: remove or rename the directory at %s, then run `%s` again", path, path, again)
}

func (r *Result) retry() string {
	if r.again == "" {
		return "the command"
	}
	return r.again
}

// Rollback puts back every file this Result changed, newest first, and removes the directories
// its changes created.
func (r *Result) Rollback() {
	for i := len(r.undo) - 1; i >= 0; i-- {
		s := r.undo[i]
		if s.dir {
			// Chmod as well: Mkdir applies the umask, and a 0700 .claude/agents came back 0755.
			_ = os.MkdirAll(s.path, s.mode)
			_ = os.Chmod(s.path, s.mode)
			continue
		}
		// A removed link comes back as the link, not as a copy of its target in its place.
		if fi, err := os.Lstat(s.path); s.link != "" && (err != nil || fi.Mode()&os.ModeSymlink == 0) {
			_ = os.Remove(s.path)
			_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
			_ = os.Symlink(s.link, s.path)
		}
		if s.existed {
			_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
			_ = os.WriteFile(s.path, s.data, s.mode)
			_ = os.Chmod(s.path, s.mode) // WriteFile keeps the mode of a file that is there
		} else if s.link == "" {
			_ = os.Remove(s.path)
		}
		for _, d := range s.dirs {
			_ = os.Remove(d) // only an empty one goes
		}
	}
	r.undo = nil
}

// keep records the first failure.
func (r *Result) keep(err error) {
	if r.err == nil {
		r.err = err
	}
}

// Install writes harness's project-level configuration under root.
func Install(harness string, cfg config.Config, version, root string) (Result, error) {
	tmp, cleanup, err := render(harness, version, "boxer-install-")
	if err != nil {
		return Result{}, err
	}
	defer cleanup()
	r := &Result{again: "boxer install " + harness}
	toolMode := cfg.Mode == "tool"
	ns, _, hooks, skill, agents, server := parts(tmp, harness)
	guardHooks(harness, hooks)
	switch harness {
	case "claude-code":
		if err := r.mergeJSON(filepath.Join(root, ".claude", "settings.json"), func(m map[string]any) error {
			return mergeHooks(m, hooks["hooks"])
		}); err != nil {
			return *r, err
		}
		if err := r.mergeJSON(filepath.Join(root, ".mcp.json"), func(m map[string]any) error {
			return setIn(m, "mcpServers", "boxer", server)
		}); err != nil {
			return *r, err
		}
		r.copyTree(skill, filepath.Join(root, ".claude", "skills", "boxer"))
		r.copy(filepath.Join(tmp, "agents", "boxed.md"), filepath.Join(root, ".claude", "agents", "boxed.md"))
		r.Notes = append(r.Notes, "PATH shims are not part of project settings; run `boxer shim install` where the agent's shell starts.")
	case "codex":
		r.mergeHooksFile(filepath.Join(root, ".codex", "hooks.json"), hooks)
		r.copyTree(skill, filepath.Join(root, ".agents", "skills", "boxer"))
		// Codex resolves project configuration to the *main* repository, so in a linked worktree it
		// never reads the worktree's own .codex/hooks.json — and every command then runs on the
		// host, unsandboxed and silently. Orchestrators work almost exclusively in linked
		// worktrees, which makes this the common case rather than a corner. Verified against codex
		// on 2026-09-19: hooks in the worktree alone fire not once; the same hooks in the main
		// repository fire SessionStart, PreToolUse and SessionEnd.
		if main := mainRepo(root); main != "" {
			r.mergeHooksFile(filepath.Join(main, ".codex", "hooks.json"), hooks)
			r.Notes = append(r.Notes,
				"This is a linked worktree, and Codex reads project hooks from the main repository, so the hooks were installed in "+main+" as well.")
		}
		r.Notes = append(r.Notes,
			"Codex loads project hooks only after they are trusted: run /hooks once, or pass --trust --dangerously-bypass-hook-trust to `codex exec`. Until then Codex runs every command on the host.",
			"Add the run tool to .codex/config.toml:\n  [mcp_servers.boxer]\n  command = \"boxer\"\n  args = [\"mcp\", \"--harness\", \"codex\"]")
	case "gemini-cli":
		ext := readJSON(filepath.Join(tmp, "gemini-extension.json"))
		if err := r.mergeJSON(filepath.Join(root, ".gemini", "settings.json"), func(m map[string]any) error {
			if err := mergeHooks(m, hooks["hooks"]); err != nil {
				return err
			}
			if servers, ok := ext["mcpServers"].(map[string]any); ok {
				if err := setIn(m, "mcpServers", "boxer", servers["boxer"]); err != nil {
					return err
				}
			}
			if toolMode {
				tools, err := object(m, "tools", "tools")
				if err != nil {
					return err
				}
				// A list of names, or absent: anything else was dropped when boxer wrote its own
				// list over it.
				if ex, ok := tools["exclude"]; ok {
					if list, isList := ex.([]any); !isList || len(toStrings(ex)) != len(list) {
						return fmt.Errorf("%q is %s, where boxer expects a list of tool names", "tools.exclude", kind(ex))
					}
				}
				tools["exclude"] = appendOnce(toStrings(tools["exclude"]), "run_shell_command")
				m["tools"] = tools
			}
			return nil
		}); err != nil {
			return *r, err
		}
		r.appendSection(filepath.Join(root, "GEMINI.md"), agents)
	case "opencode":
		r.copy(filepath.Join(ns, "plugins", "boxer.ts"), filepath.Join(root, ".opencode", "plugins", "boxer.ts"))
		oc := readJSON(filepath.Join(ns, "opencode.json"))
		_, statErr := os.Stat(opencodeConfig(root))
		if err := r.mergeJSON(opencodeConfig(root), func(m map[string]any) error {
			// The schema line only in a file boxer starts: added to the user's own file, even an
			// empty `{}`, it was the one line uninstall could not take back out.
			if os.IsNotExist(statErr) {
				m["$schema"] = oc["$schema"]
			}
			if mcp, ok := oc["mcp"].(map[string]any); ok {
				return setIn(m, "mcp", "boxer", mcp["boxer"])
			}
			return nil
		}); err != nil {
			return *r, err
		}
		r.appendSection(filepath.Join(root, "AGENTS.md"), agents)
	case "grok":
		if err := r.mergeJSON(filepath.Join(root, ".grok", "hooks", "boxer.json"), func(m map[string]any) error {
			return mergeHooks(m, hooks["hooks"])
		}); err != nil {
			return *r, err
		}
		if err := r.mergeJSON(filepath.Join(root, ".mcp.json"), func(m map[string]any) error {
			return setIn(m, "mcpServers", "boxer", server)
		}); err != nil {
			return *r, err
		}
		r.copyTree(skill, filepath.Join(root, ".agents", "skills", "boxer"))
		r.Notes = append(r.Notes, "Grok Build runs project hooks only after the folder is trusted: launch with --trust once, or set GROK_FOLDER_TRUST=0 for headless runs.")
	case "pi":
		r.copy(filepath.Join(ns, "extensions", "boxer.ts"), filepath.Join(root, ".pi", "extensions", "boxer.ts"))
		r.appendSection(filepath.Join(root, "AGENTS.md"), agents)
		r.Notes = append(r.Notes, "pi loads project extensions after the project is trusted; for a one-off run use `pi -e .pi/extensions/boxer.ts`.")
	case "kimi":
		if err := r.mergeJSON(filepath.Join(root, ".kimi-code", "mcp.json"), func(m map[string]any) error {
			return setIn(m, "mcpServers", "boxer", server)
		}); err != nil {
			return *r, err
		}
		r.copyTree(skill, filepath.Join(root, ".agents", "skills", "boxer"))
		toml, _ := os.ReadFile(filepath.Join(ns, "hooks.toml"))
		r.Notes = append(r.Notes,
			"Kimi hooks live in the user config only; append this to ~/.kimi-code/config.toml:\n"+strings.TrimSpace(string(toml)),
			"Kimi cannot rewrite tool input: set [harness.kimi] mode = \"tool\" in boxer.toml so the hook denies shell use and boxer_run is the way in, or run `boxer shim install` and prepend the directory to PATH.")
	case "dsh":
		r.copy(filepath.Join(ns, "cordis.patch.yml"), filepath.Join(root, ".dsh", "cordis.patch.yml"))
		r.mergeHooksFile(filepath.Join(root, ".dsh", "hooks.json"), hooks)
		r.copyTree(skill, filepath.Join(root, ".agents", "skills", "boxer"))
		r.Notes = append(r.Notes,
			"DSH has no project-level plugin config: boot it with the patch layer, `dsh --profile headless --patch .dsh/cordis.patch.yml \"<task>\"`, or copy those rows into $DSH_HOME/cordis.patch.yml to apply them to every profile.",
			"DSH ships without the bridge that runs hooks, and without it every command runs on this machine. Add it, with pnpm on PATH, to each profile you use, and again when you update DSH: `v=$(dsh --version); dsh plugin --profile headless add @deepseek-ai/dsh-hooks-claude-code@$v @deepseek-ai/dsh-hook-protocol@$v`",
			"The patch mounts @deepseek-ai/dsh-hooks-claude-code over .dsh/hooks.json; that bridge honours deny and ask but ignores updatedInput, so DSH cannot rewrite a command. Set [harness.dsh] mode = \"tool\" in boxer.toml, or run `boxer shim install` and prepend the directory to PATH.")
	case "copilot":
		return *r, fmt.Errorf("copilot has no project-level layer: .github/hooks load only from a trusted directory, which `copilot -p` does not grant; use `boxer install copilot --user`")
	default:
		return *r, fmt.Errorf("no project-level install for %q; use `boxer package %s` and follow its README", harness, harness)
	}
	err = r.commit()
	return *r, err
}

// User writes the user-level configuration files that orchestrators seed their managed harness
// homes from: Paperclip copies `~/.claude/settings.json` (not `plugins/`) and `~/.codex/config.toml`
// (not `hooks.json`). Codex user-level hooks also need no project trust.
func User(harness string, cfg config.Config, version string) (Result, error) {
	if err := userDirFor(harness); err != nil {
		return Result{}, err
	}
	tmp, cleanup, err := render(harness, version, "boxer-install-")
	if err != nil {
		return Result{}, err
	}
	defer cleanup()
	r := &Result{again: "boxer install " + harness + " --user"}
	_, _, hooks, skill, _, server := parts(tmp, harness)
	switch harness {
	case "claude-code":
		if err := r.mergeJSON(filepath.Join(claudeHome(), "settings.json"), func(m map[string]any) error {
			return mergeHooks(m, hooks["hooks"])
		}); err != nil {
			return *r, err
		}
		r.Notes = append(r.Notes, "Settings hooks travel with orchestrators that seed a managed config dir from ~/.claude (Paperclip); plugins do not.")
	case "codex":
		block, err := codexHooksTOML(hooks["hooks"])
		if err != nil {
			return *r, err
		}
		path := filepath.Join(codexHome(), "config.toml")
		if err := r.replaceBlock(path, blockStart, blockEnd, block); err != nil {
			return *r, err
		}
		// boxer's [[hooks.<Event>]] tables cannot join a user's own [hooks.PreToolUse] or an
		// inline `hooks = {}`, and Codex refuses a config.toml that does not parse. The parser
		// lets an inline table be extended, which TOML forbids, so that case is looked for in
		// the top-level keys, above the first table.
		out := string(r.pending[len(r.pending)-1].data)
		top := stripBlock(out, blockStart, blockEnd)
		if loc := regexp.MustCompile(`(?m)^\s*\[`).FindStringIndex(top); loc != nil {
			top = top[:loc[0]]
		}
		var probe map[string]any
		_, err = toml.Decode(out, &probe)
		if err == nil && regexp.MustCompile(`(?m)^\s*hooks\s*=`).MatchString(top) {
			err = fmt.Errorf("hooks is an inline table, which cannot be extended")
		}
		if err != nil {
			return Result{}, fmt.Errorf("%s: adding boxer's hooks would not be valid TOML (%v); not touching it\nfix: merge these into your own hooks tables by hand:\n%s", path, err, block)
		}
		r.Notes = append(r.Notes, "User-level hooks need no project trust and ride along when an orchestrator copies config.toml into a managed CODEX_HOME (Paperclip).")
	case "copilot":
		// Copilot CLI loads repository hooks (.github/hooks/) only from a trusted working
		// directory, which `-p` mode does not grant, so boxer's row is the user layer:
		// ${COPILOT_HOME:-~/.copilot}/hooks/boxer.json, the skill, and the MCP entry.
		home := copilotHome()
		if err := r.mergeJSON(filepath.Join(home, "hooks", "boxer.json"), func(m map[string]any) error {
			return mergeHooks(m, hooks["hooks"])
		}); err != nil {
			return *r, err
		}
		// Without a cwd, Copilot starts the server in $GITHUB_WORKSPACE when that is set, and
		// boxer_run would work on that repository rather than on the session's.
		server["cwd"] = "."
		if err := r.mergeJSON(filepath.Join(home, "mcp-config.json"), func(m map[string]any) error {
			return setIn(m, "mcpServers", "boxer", server)
		}); err != nil {
			return *r, err
		}
		r.copyTree(skill, filepath.Join(home, "skills", "boxer"))
		r.Notes = append(r.Notes,
			"A Copilot hook that times out fails open and a non-zero exit fails closed; boxer's hook always exits 0.",
			"Auto-update is on by default: pin COPILOT_AUTO_UPDATE=false when the version matters.")
	default:
		return *r, fmt.Errorf("no user-level install for %q; user-level layers exist for claude-code, codex and copilot", harness)
	}
	err = r.commit()
	return *r, err
}

// parts locates one harness's pieces in its rendered view: the extension directory, its hooks
// file, the shared skill directory and AGENTS.md, and the shared MCP server entry with `--harness` added
// so the [harness.<name>] overrides apply.
func parts(tmp, harness string) (ns, hooksFile string, hooks map[string]any, skill, agents string, server map[string]any) {
	ns = filepath.Join(tmp, bundle.Namespace(harness))
	hooksFile = filepath.Join(ns, "hooks", "hooks.json")
	hooks = readJSON(hooksFile)
	skill = filepath.Join(tmp, "skills", "boxer")
	agents = filepath.Join(tmp, "AGENTS.md")
	servers, _ := readJSON(filepath.Join(tmp, "mcp.json"))["mcpServers"].(map[string]any)
	server, _ = servers["boxer"].(map[string]any)
	if server != nil {
		server["args"] = append(toStrings(server["args"]), "--harness", harness)
	}
	return
}

// noBoxer is what a repository's hook says where boxer is missing. One harness shows only the first
// 256 characters of a refusal.
const noBoxer = "boxer: this repository runs commands in the boxer sandbox, and boxer is not on PATH here: " +
	"ask the person to install it (https://github.com/BarakChamo/boxer#install), or to start this agent with BOXER_MODE=off to run without it"

// hookGuard starts a guarded hook command; boxerHook recognises the command by it.
const hookGuard = "command -v boxer >/dev/null && exec "

// guardHooks makes the hooks a repository commits answer for a boxer that is not there: the hook
// before a command refuses it, and the one at session start says why. A bare `boxer hook` exits 127,
// which harnesses take as "go ahead", so a teammate without boxer ran everything on the host.
//
// The line has to mean the same in sh, zsh and fish, and it names no $VARIABLE: a harness that
// checks for unset ones would skip the hook. In the sandbox (BOXER_INSIDE) there is no boxer to find.
// Other events keep the bare command: exit 2 there can keep a subagent from stopping.
func guardHooks(harness string, hooks map[string]any) {
	events, _ := hooks["hooks"].(map[string]any)
	for event, groups := range events {
		end := ""
		switch hook.Dialects[harness].Events[event] {
		case "intercept":
			end = " >&2; exit 2"
		case "session_start":
		default:
			continue
		}
		for _, g := range asSlice(groups) {
			group, _ := g.(map[string]any)
			for _, h := range asSlice(group["hooks"]) {
				if m, ok := h.(map[string]any); ok && isBoxerHook(m) {
					m["command"] = fmt.Sprintf("%s%s; env | grep -qxE 'BOXER_MODE=off|BOXER_INSIDE=1' && exit 0; echo '%s'%s", hookGuard, m["command"], noBoxer, end)
				}
			}
		}
	}
}

func claudeHome() string  { return userDir("CLAUDE_CONFIG_DIR", ".claude") }
func copilotHome() string { return userDir("COPILOT_HOME", ".copilot") }
func codexHome() string   { return userDir("CODEX_HOME", ".codex") }

// userDir is a harness's user-level directory: the variable when set, else under the home
// directory. "" when that is not an absolute path: with HOME unset the join was relative, and
// `install --user` edited the repository's own .claude/settings.json instead.
func userDir(env, sub string) string {
	d := os.Getenv(env)
	if d == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		d = filepath.Join(home, sub)
	}
	if !filepath.IsAbs(d) {
		return ""
	}
	return d
}

// userDirFor refuses a user-level install whose directory cannot be found.
func userDirFor(harness string) error {
	dir, env := map[string]func() string{"claude-code": claudeHome, "codex": codexHome, "copilot": copilotHome}[harness],
		map[string]string{"claude-code": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME", "copilot": "COPILOT_HOME"}[harness]
	if dir != nil && dir() == "" {
		return fmt.Errorf("cannot find %s's user directory: set HOME, or %s, to an absolute path", harness, env)
	}
	return nil
}

const (
	blockStart = "# >>> boxer hooks (managed by `boxer install codex --user`; do not edit inside)"
	blockEnd   = "# <<< boxer hooks"
)

// codexHooksTOML encodes the hooks.json shape as the inline `[hooks]` tables Codex accepts in
// config.toml: one `[[hooks.<Event>]]` array entry per matcher group.
func codexHooksTOML(hooks any) (string, error) {
	events, ok := hooks.(map[string]any)
	if !ok {
		return "", fmt.Errorf("hooks.json: unexpected shape")
	}
	var names []string
	for e := range events {
		names = append(names, e)
	}
	slices.Sort(names)
	var b strings.Builder
	b.WriteString(blockStart + "\n")
	for _, event := range names {
		for _, g := range events[event].([]any) {
			group := g.(map[string]any)
			fmt.Fprintf(&b, "[[hooks.%s]]\n", event)
			if m, ok := group["matcher"].(string); ok {
				fmt.Fprintf(&b, "matcher = %q\n", m)
			}
			var entries []string
			for _, h := range group["hooks"].([]any) {
				hm := h.(map[string]any)
				e := fmt.Sprintf("{ type = %q, command = %q", hm["type"], hm["command"])
				if t, ok := hm["timeout"].(float64); ok {
					e += fmt.Sprintf(", timeout = %d", int(t))
				}
				entries = append(entries, e+" }")
			}
			fmt.Fprintf(&b, "hooks = [%s]\n\n", strings.Join(entries, ", "))
		}
	}
	b.WriteString(blockEnd + "\n")
	return b.String(), nil
}

// replaceBlock writes block into path, replacing the text between a previous start and end
// marker or appending.
func (r *Result) replaceBlock(path, blockStart, blockEnd, block string) error {
	cur, err := readFile(path, r.retry())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	s := string(cur)
	// The block takes the file's line endings: a CRLF config.toml got an LF block.
	nl := lineEnding(cur)
	block = strings.ReplaceAll(block, "\n", nl)
	if i := strings.Index(s, blockStart); i >= 0 {
		if j := strings.Index(s[i:], blockEnd); j >= 0 {
			// The end marker and its newline; a file whose marker is its last byte (an editor
			// that strips the final newline) has no newline to skip, and slicing past it panicked.
			end := i + j + len(blockEnd)
			if strings.HasPrefix(s[end:], nl) {
				end += len(nl)
			} else if end == len(s) {
				block = strings.TrimSuffix(block, nl) // and keeps none
			}
			s = s[:i] + block + s[end:]
		} else {
			// Everything after the start marker would go, and what follows it is someone's.
			return fmt.Errorf("%s has boxer's start marker but not its end marker (%q); not touching it\nfix: restore the end marker, or remove boxer's block from %s by hand", path, strings.TrimSpace(blockEnd), path)
		}
	} else if strings.Contains(s, blockEnd) {
		// The start marker was deleted by hand: appending would leave the old block's body in
		// place and add a second one after it.
		return fmt.Errorf("%s has boxer's end marker but not its start marker (%q); not touching it\nfix: remove what is left of boxer's block from %s by hand, then run `%s` again", path, strings.TrimSpace(blockStart), path, r.retry())
	} else {
		if len(s) > 0 && !strings.HasSuffix(s, "\n") {
			// A file without a final newline keeps none: the block goes on lines of its own and
			// leaves off its last newline, so uninstall can give back the same bytes.
			s += nl
			block = strings.TrimSuffix(block, nl)
		}
		if len(s) > 0 {
			s += nl
		}
		s += block
	}
	r.plan(path, []byte(s), 0o644)
	return nil
}

// --- helpers --------------------------------------------------------------------------------

// lineEnding is the line ending boxer writes into b: CRLF when every line of b ends in one, and LF
// otherwise. A file with mixed endings gets LF on boxer's lines, rather than CRLF on every line
// boxer lays out, and its own lines keep theirs.
func lineEnding(b []byte) string {
	if n := bytes.Count(b, []byte("\r\n")); n > 0 && n == bytes.Count(b, []byte("\n")) {
		return "\r\n"
	}
	return "\n"
}

func readJSON(path string) map[string]any {
	m := map[string]any{}
	_ = json.Unmarshal(peek(path), &m)
	return m
}

// mergeJSON plans path rewritten with edit applied, keeping the file as written everywhere edit
// did not change it (jsonedit.go).
func (r *Result) mergeJSON(path string, edit func(map[string]any) error) error {
	path = realPath(path)
	f, m, err := readJSONFile(path, r.retry())
	if err != nil {
		return err
	}
	if err := edit(m); err != nil {
		return fmt.Errorf("%s: %v; boxer will not replace a value it does not own\nfix: change that value in %s to the type boxer expects, or move it out of the way, then run `%s` again", path, err, path, r.retry())
	}
	r.plan(path, f.bytes(m), 0o644)
	return nil
}

// object returns m[key] when it is an object, a new one when key is absent, and an error naming
// what is there otherwise. boxer adds its entries to an object, and replacing a list, a string or
// null there with one, as install did, deleted the user's value without a word.
func object(m map[string]any, key, where string) (map[string]any, error) {
	v, ok := m[key]
	if !ok {
		return map[string]any{}, nil
	}
	if o, ok := v.(map[string]any); ok {
		return o, nil
	}
	return nil, fmt.Errorf("%q is %s, where boxer expects an object", where, kind(v))
}

// kind names a JSON value's type for a refusal.
func kind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case []any:
		return "a list"
	case string:
		return "a string"
	case bool:
		return "true or false"
	case map[string]any:
		return "an object"
	}
	return "a number"
}

// opencodeConfig is the OpenCode config file to merge into: opencode.jsonc when that is the one
// the repository has, so a second opencode.json does not appear beside it.
func opencodeConfig(root string) string {
	if _, err := os.Stat(filepath.Join(root, "opencode.json")); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(root, "opencode.jsonc")); err == nil {
			return filepath.Join(root, "opencode.jsonc")
		}
	}
	return filepath.Join(root, "opencode.json")
}

// mergeHooksFile adds boxer's hooks to a harness's hooks file and keeps whatever the user already
// has there. Copying the bundled file over it, as install once did, silently deleted the user's
// own hooks.
func (r *Result) mergeHooksFile(path string, hooks map[string]any) {
	if r.err != nil {
		return
	}
	if err := r.mergeJSON(path, func(m map[string]any) error { return mergeHooks(m, hooks["hooks"]) }); err != nil {
		r.keep(err)
	}
}

// mergeHooks puts boxer's hook groups in m["hooks"] in place of whatever boxer installed there
// before: its entries are taken out of every group of every event, the user's are kept, and this
// release's groups are added. A second install changes nothing, an upgrade whose matcher changed
// ("Bash" to "Bash|Monitor") replaces the old group instead of adding a second one that ran the
// hook twice for every Bash command, and an event an older release hooked and this one does not
// (DSH's SessionStart) loses boxer's group instead of keeping it.
func mergeHooks(m map[string]any, ours any) error {
	existing, err := object(m, "hooks", "hooks")
	if err != nil {
		return err
	}
	for event := range ours.(map[string]any) {
		if v, ok := existing[event]; ok {
			if _, ok := v.([]any); !ok {
				return fmt.Errorf("%q is %s, where boxer expects a list of hook groups", "hooks."+event, kind(v))
			}
		}
	}
	stripBoxerHooks(existing)
	for event, groups := range ours.(map[string]any) {
		existing[event] = append(asSlice(existing[event]), groups.([]any)...)
	}
	m["hooks"] = existing
	return nil
}

func setIn(m map[string]any, section, key string, v any) error {
	s, err := object(m, section, section)
	if err != nil {
		return err
	}
	s[key] = v
	m[section] = s
	return nil
}

// copyTree copies a published directory verbatim, executable bits included: the skill's scripts
// are code the agent runs.
func (r *Result) copyTree(src, dst string) {
	// SKILL.md says whose directory it is; the files beside it carry no mark of their own.
	if r.err == nil {
		r.keep(ownedCopy(filepath.Join(dst, "SKILL.md"), r.retry()))
	}
	_ = filepath.WalkDir(src, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		r.copy(p, filepath.Join(dst, rel))
		return nil
	})
}

// copy writes src to dst, preserving the executable bit. It reports failure: an install that
// cannot write the skill it promised used to print the harness name and nothing else, and the
// operator learned about it from the agent ignoring a sandbox that was never configured.
func (r *Result) copy(src, dst string) {
	if r.err != nil {
		return
	}
	mode := os.FileMode(0o644)
	b, err := os.ReadFile(src)
	if err == nil {
		if st, serr := os.Stat(src); serr == nil && st.Mode()&0o111 != 0 {
			mode = 0o755
		}
	}
	if err != nil {
		r.keep(err)
		return
	}
	if _, marked := copyMarks[filepath.Base(dst)]; marked {
		if err := ownedCopy(dst, r.retry()); err != nil {
			r.keep(err)
			return
		}
	}
	r.plan(dst, b, mode)
}

// copyMarks is, for each file boxer copies whole, text every release's copy has carried.
var copyMarks = map[string]string{
	"boxed.md":         "\ndescription: A general-purpose worker whose only way to execute anything is the boxer sandbox.",
	"boxer.ts":         "Generated by `boxer package ",
	"cordis.patch.yml": "# boxer for DeepSeek Harness ",
	"SKILL.md":         "\n  boxer_version: ",
}

// ownedCopy is nil when path is absent or a copy boxer made. Install wrote over a user's own file
// of the same name, and uninstall then deleted it.
func ownedCopy(path, again string) error {
	b, err := readFile(path, again)
	if os.IsNotExist(err) || err == nil && strings.Contains(strings.ReplaceAll(string(b), "\r\n", "\n"), copyMarks[filepath.Base(path)]) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%s is a file boxer did not write; not touching it\nfix: rename or move it, then run `%s` again", path, again)
}

// sectionMarker is the release line under the heading of boxer's instruction section. The heading
// alone matched a user's own "## boxer sandbox tips", and install then skipped the section.
const sectionMarker = "<!-- boxer_version: "

// appendSection appends the rendered instruction file to dst unless dst already carries it.
func (r *Result) appendSection(dst, src string) {
	if r.err != nil {
		return
	}
	body, err := os.ReadFile(src)
	if err != nil {
		r.keep(err)
		return
	}
	cur, err := readFile(dst, r.retry())
	if err != nil && !os.IsNotExist(err) {
		r.keep(err)
		return
	}
	// The section takes the file's line endings, so a CRLF file stays one and uninstall finds it.
	if bytes.Contains(cur, []byte("\r\n")) {
		body = bytes.ReplaceAll(body, []byte("\n"), []byte("\r\n"))
	}
	if s := string(cur); strings.Contains(s, sectionMarker) {
		// boxer's section, from this release or another, is replaced where it is: an install that
		// skipped it left a stale section that `integrations` told the user to fix with this very
		// command. The rest of the file is the repository's and is not touched.
		i, end := findSection(s)
		if i < 0 {
			r.Notes = append(r.Notes, fmt.Sprintf("%s has a boxer section whose heading, release line or last line (%q) was edited, so it was left as it is; remove it by hand and run `%s` again.", dst, strings.TrimSpace(sectionLast), r.retry()))
		} else if s[i:end] != string(body) {
			r.plan(dst, []byte(s[:i]+string(body)+s[end:]), 0o644)
		}
		return
	}
	// Always the same separator, so removeSection takes back exactly what was added: skipping it
	// for a file that already ended in a blank line made uninstall eat that blank line.
	sep := ""
	if bytes.Contains(cur, []byte("\r\n")) {
		sep = "\r\n\r\n"
	} else if len(cur) > 0 {
		sep = "\n\n"
	}
	r.plan(dst, append(append(cur, []byte(sep)...), body...), 0o644)
}

// Drift lists the installed files under root whose bytes differ from what this binary would
// write. Published content is static, so a comparison is the whole check: nothing rewrites an
// installed file in place, and a mismatch means the repository was configured by another release
// (R-PKG-9).
func Drift(root, version string) []string {
	tmp, cleanup, err := render(bundle.Package, version, "boxer-drift-")
	if err != nil {
		return nil
	}
	defer cleanup()
	var stale []string
	for _, dir := range []string{".claude/skills/boxer", ".agents/skills/boxer"} {
		stale = append(stale, treeDrift(filepath.Join(tmp, "skills", "boxer"), root, dir)...)
	}
	for _, f := range [][2]string{
		{".claude/agents/boxed.md", "agents/boxed.md"},
		{".opencode/plugins/boxer.ts", "ai.opencode/plugins/boxer.ts"}, // OpenCode 2 ignores the one 1.5.0 wrote
		{".pi/extensions/boxer.ts", "works.earendil.pi/extensions/boxer.ts"},
		{"GEMINI.md", "AGENTS.md"},
		{"AGENTS.md", "AGENTS.md"},
	} {
		cur, err := config.ReadGuestFile(filepath.Join(root, f[0]), "", maxRead)
		if err != nil {
			continue
		}
		want, err := os.ReadFile(filepath.Join(tmp, f[1]))
		if err != nil {
			continue
		}
		// A context file belongs to the repository and only carries boxer's section, so an
		// untouched one is not drift; the question is whether that section is the current one.
		if f[1] == "AGENTS.md" && !strings.Contains(string(cur), sectionMarker) {
			continue
		}
		cur = bytes.ReplaceAll(cur, []byte("\r\n"), []byte("\n")) // a CRLF file's section is the same section
		if !bytes.Contains(cur, bytes.TrimSpace(want)) {
			stale = append(stale, f[0])
		}
	}
	slices.Sort(stale)
	return stale
}

// treeDrift compares every file of the published skill with its installed copy, ignoring a
// directory that was never installed.
func treeDrift(src, root, dir string) []string {
	if _, err := os.Stat(filepath.Join(root, dir)); err != nil {
		return nil
	}
	var stale []string
	_ = filepath.WalkDir(src, func(p string, de os.DirEntry, err error) error {
		if err != nil || de.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		want, _ := os.ReadFile(p)
		got, gerr := config.ReadGuestFile(filepath.Join(root, dir, rel), "", maxRead)
		if gerr != nil || !bytes.Equal(want, got) {
			stale = append(stale, filepath.Join(dir, rel))
		}
		return nil
	})
	return stale
}

func toStrings(v any) []string {
	var out []string
	if arr, ok := v.([]any); ok {
		for _, x := range arr {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// appendOnce adds s unless the list already has it; order is meaningful in the files we merge, so
// this is not a set.
func appendOnce(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}
