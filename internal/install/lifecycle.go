package install

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// Lifecycles are the orchestrators that run a repository's commands when they create a worktree and when
// they delete one, from a committed file. Nothing in it is of this machine.
var Lifecycles = map[string]struct{ dir, file, content, note string }{
	"paradev": {".paradev", "config.json", "{\n  \"setup\": [\"boxer up\"],\n  \"teardown\": [\"boxer down\"]\n}\n",
		"Paradev starts the agent beside setup. Turn on Settings > Experimental > \"Wait for workspace setup before starting agents\" to have the sandbox ready first."},
	// What the desktop app writes (its parser is in the app; the format is in no document).
	"codex-app": {filepath.Join(".codex", "environments"), "environment.toml", "version = 1\nname = \"boxer\"\n\n[setup]\nscript = \"boxer up\"\n\n[cleanup]\nscript = \"boxer down\"\n",
		"Choose the environment \"boxer\" when you start a chat in a worktree. Codex's commands reach the sandbox through `boxer install codex`."},
}

func lifecyclePath(root, name string) string {
	l := Lifecycles[name]
	// Paradev was Superset, and goes on reading the folder an older repository has.
	if old := filepath.Join(root, ".superset"); name == "paradev" && dirExists(old) && !dirExists(filepath.Join(root, l.dir)) {
		return filepath.Join(old, l.file)
	}
	return filepath.Join(root, l.dir, l.file)
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// Lifecycle writes the file, unless there is one: its commands are the person's, and in what order
// boxer's belong among them is theirs to say.
func Lifecycle(root, name string) (Result, error) {
	l, path := Lifecycles[name], lifecyclePath(root, name)
	r := &Result{again: "boxer install " + name, Notes: []string{l.note}}
	cur, err := readFile(path, r.again)
	switch {
	case err == nil && string(cur) != l.content && !bytes.Contains(cur, []byte("boxer up")):
		return Result{}, fmt.Errorf("%s already exists; not touching it\nfix: add `boxer up` to its setup commands and `boxer down` to the ones for clean-up, as here:\n%s", path, l.content)
	case err == nil:
		return *r, nil
	case !os.IsNotExist(err):
		return Result{}, err
	}
	r.plan(path, []byte(l.content), 0o644)
	return *r, r.commit()
}

// UninstallLifecycle removes the file when it is still as boxer wrote it.
func UninstallLifecycle(root, name string) (Result, error) {
	path := lifecyclePath(root, name)
	r := &Result{again: "boxer uninstall " + name}
	cur, err := readFile(path, r.again)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return Result{}, err
	case string(cur) != Lifecycles[name].content:
		if bytes.Contains(cur, []byte("boxer ")) {
			r.Notes = append(r.Notes, path+" has commands of yours too, so it stays; take the boxer lines out by hand")
		}
	default:
		if r.removeOne(path) {
			r.done(path)
		}
		r.pruneDirs(root, filepath.Dir(path))
	}
	return *r, r.finish()
}

// LifecycleStatus is "installed" when the file brings a sandbox up.
func LifecycleStatus(root, name string) string {
	if bytes.Contains(peek(lifecyclePath(root, name)), []byte("boxer up")) {
		return "installed"
	}
	return "no"
}
