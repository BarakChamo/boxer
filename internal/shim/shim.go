// Package shim writes PATH shims so a bare `npm` on the host becomes `boxer run` (§5.2, R-ENF).
package shim

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BarakChamo/boxer/internal/config"
)

// template removes the shim directory from PATH before handing off, so nothing boxer or smolvm
// run on the host (the smolvm launcher calls `uname`, for one) can resolve back into a shim.
const template = `#!/bin/sh
# boxer shim: %[1]s runs inside the sandbox for this worktree.
d=$(cd "$(dirname "$0")" && pwd)
set -f; new=; IFS=:; for p in $PATH; do [ "${p%%/}" = "$d" ] || new="${new:+$new:}$p"; done; unset IFS; set +f
PATH=$new
export PATH
BOXER_SHIM=1 exec boxer run -- %[1]s "$@"
`

// pruned are the program shims every release has written, this one first: a file is pruned only
// when it is one of them, byte for byte, for its own name. A marker anywhere in a file, as prune
// once looked for, deleted a user's script that mentioned it, and a shim the user has edited is
// theirs now.
var pruned = []string{template,
	// 1.4.1
	"#!/bin/sh\n# boxer shim: %[1]s runs inside the sandbox for this worktree.\nd=$(cd \"$(dirname \"$0\")\" && pwd)\nnew=; IFS=:; for p in $PATH; do [ \"$p\" = \"$d\" ] || new=\"${new:+$new:}$p\"; done; unset IFS\nPATH=$new\nexport PATH\nBOXER_SHIM=1 exec boxer run -- %[1]s \"$@\"\n",
	// 0.1.0 to 1.4.0
	"#!/bin/sh\n# boxer shim: %[1]s runs inside the sandbox for this worktree.\nd=$(cd \"$(dirname \"$0\")\" && pwd)\nnew=; IFS=:; for p in $PATH; do [ \"$p\" = \"$d\" ] || new=\"${new:+$new:}$p\"; done; unset IFS\nPATH=$new\nexport PATH\nexec boxer run -- %[1]s \"$@\"\n",
}

// Marker names a directory as boxer's own shims. boxer drops any PATH entry containing it before
// spawning anything, because a shim it resolves itself is a shim that calls back into boxer: the
// smolvm launcher runs `uname`, and with a `uname` shim on PATH that became `boxer run -- uname`
// inside a boxer that was already working on the same sandbox, which deadlocked until it was
// killed. The shim script strips its own directory for the program it hands off to, which does not
// help any other process boxer starts.
const Marker = ".boxer-shims"

// SanitizePath removes every boxer shim directory from a PATH value.
func SanitizePath(path string) string {
	var keep []string
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		if isShimDir(dir) {
			continue
		}
		keep = append(keep, dir)
	}
	return strings.Join(keep, string(filepath.ListSeparator))
}

// Install writes one shim per program into dir and returns the paths written.
//
// A few names are never shimmed however the intercept list is written. `boxer` and `smolvm` are
// how a shim does its work, so shimming either is a loop. `sh` and `bash` are worse than a loop:
// they are the interpreter behind every `#!/usr/bin/env bash` script on the host, including
// smolvm's own launcher, so a shim on them puts an unrelated tool inside a sandbox that has no
// idea what to do with it and hangs. That is not hypothetical — one such invocation was found
// still running two days later. An interactive guest shell is `boxer-bash` (InstallShell) for
// exactly this reason; the wildcard `*` is a policy for the hook, not a list of programs.
func Install(dir string, programs []string) ([]string, error) {
	var names []string
	files := map[string][]byte{}
	for _, p := range programs {
		if p == "*" || p == "boxer" || p == "smolvm" || p == "sh" || p == "bash" || filepath.Base(p) != p {
			continue
		}
		names = append(names, p)
		files[p] = []byte(fmt.Sprintf(template, p))
	}
	written, err := place(dir, Marker, names, files)
	if err != nil {
		return written, err
	}
	// A program taken out of the list keeps its old shim otherwise, and taking `node` out is what
	// the docs advise when a node-based harness breaks. Only a regular file that is a program shim
	// a release wrote for that name goes; anything else in the directory is someone's, and a
	// symlink is never followed to find out.
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if _, ok := files[e.Name()]; ok || !e.Type().IsRegular() {
				continue
			}
			b, err := readSmall(filepath.Join(dir, e.Name()))
			for _, t := range pruned {
				if err == nil && string(b) == fmt.Sprintf(t, e.Name()) {
					_ = os.Remove(filepath.Join(dir, e.Name()))
					break
				}
			}
		}
	}
	return written, nil
}

// The second line of each kind of file boxer writes here, which is how it knows a file is its own.
// A bin directory is shared ground: a harness's native installer and Homebrew put a symlink to the
// real binary there, and writing through one replaced the harness itself with a shim. The marker
// file is boxer's by its whole content.
const (
	shimMarker    = "# boxer shim: "
	harnessMarker = "# boxer harness shim: "
	shellMarker   = "# boxer shell wrapper: "
	markerText    = "boxer shims; boxer removes this directory from its own PATH\n"
)

// secondLine is b's second line, where each of the markers above sits.
func secondLine(b []byte) []byte {
	_, rest, _ := bytes.Cut(b, []byte("\n"))
	line, _, _ := bytes.Cut(rest, []byte("\n"))
	return line
}

// owned returns nil when path may be written: it is absent, or it is a file boxer wrote (a regular
// file with one of the markers above on its second line, the marker file, or a symlink to one of
// those, which is replaced rather than written through). Anything else is refused with the reason.
func owned(path string) error {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return failed(path, err)
	}
	ours := func() bool {
		b, err := readSmall(path)
		if err != nil {
			return false
		}
		l := secondLine(b)
		return string(b) == markerText || bytes.HasPrefix(l, []byte(shimMarker)) || bytes.HasPrefix(l, []byte(harnessMarker)) || bytes.HasPrefix(l, []byte(shellMarker))
	}
	what := "a file boxer did not write"
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		if ours() {
			return nil
		}
		what = "a symlink boxer did not make (an installer's link to the real program, perhaps)"
	case !fi.Mode().IsRegular():
		what = "not a regular file"
	case ours():
		return nil
	}
	return fmt.Errorf("boxer: %s already exists and is %s; boxer never replaces a file it does not own\nfix: give the shims a directory of their own: run the same `boxer shim install` with %s (or another empty directory) as the directory, and put it first on PATH", path, what, DefaultDir())
}

// failed is the error for a shim directory boxer could not write, after it put back what it had
// written: a bare "rename: operation not permitted" left the reader with half the shims and no next
// command.
func failed(path string, err error) error {
	return fmt.Errorf("boxer: cannot write %s (%v); the shim directory was left as it was\nfix: make %s a directory you can write, with files you can replace (chmod u+w; on macOS also chflags nouchg), then run the same `boxer shim install` again", path, err, filepath.Dir(path))
}

// readSmall reads a file without blocking on a FIFO; a file too large to be a shim is not one.
func readSmall(path string) ([]byte, error) {
	return config.ReadGuestFile(path, "", 64<<10)
}

// place checks every name in dir, and the marker that names dir as boxer's (SanitizePath drops a
// directory with either marker from boxer's own PATH), before writing any. It writes each through
// a temporary file renamed over the old one, so a symlink is replaced rather than followed, and
// returns the shims written. A write that fails puts back every file written before it and removes
// the directories it made: a failure part-way used to leave half the shims and the marker.
func place(dir, marker string, names []string, files map[string][]byte) ([]string, error) {
	all := append([]string{marker}, names...)
	for _, n := range all {
		if err := owned(filepath.Join(dir, n)); err != nil {
			return nil, err
		}
	}
	var made []string
	for d := filepath.Clean(dir); d != filepath.Dir(d); d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			break
		}
		made = append(made, d)
	}
	var undo []func()
	fail := func(path string, err error) ([]string, error) {
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
		for _, d := range made {
			_ = os.Remove(d) // only an empty one goes
		}
		return nil, failed(path, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(filepath.Join(dir, marker), err)
	}
	var written []string
	for _, n := range all {
		path, data, mode := filepath.Join(dir, n), files[n], os.FileMode(0o755)
		if n == marker {
			data, mode = []byte(markerText), 0o644
		}
		back := restorer(path)
		if err := replace(path, data, mode); err != nil {
			return fail(path, err)
		}
		undo = append(undo, back)
		if n != marker {
			written = append(written, path)
		}
	}
	return written, nil
}

// restorer returns what puts path back as it is now: gone when absent, the link when a symlink, and
// otherwise the file with its bytes and mode.
func restorer(path string) func() {
	fi, err := os.Lstat(path)
	switch {
	case err != nil:
		return func() { _ = os.Remove(path) }
	case fi.Mode()&os.ModeSymlink != 0:
		link, _ := os.Readlink(path)
		return func() { _ = os.Remove(path); _ = os.Symlink(link, path) }
	}
	b, _ := readSmall(path)
	return func() { _ = replace(path, b, fi.Mode().Perm()) }
}

// rename is os.Rename; a test replaces it to fail part-way through an install.
var rename = os.Rename

// replace writes data to path as a new file with mode, renamed into place.
func replace(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), mode)
	}
	if err == nil {
		err = rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// harnessTemplate also declares the agent kind for a multiplexer that classifies a pane by the
// program it started: the wrapper replaces the agent binary, so the kind is announced rather than
// inferred. herdr 0.9.1 classifies panes from the screen buffer instead and ignores this, so it
// costs one line and is right when a pane manager asks for it.
const harnessTemplate = `#!/bin/sh
# boxer harness shim: %[1]s runs inside the sandbox for this worktree (boxer shell).
HERDR_AGENT=%[1]s
export HERDR_AGENT
d=$(cd "$(dirname "$0")" && pwd)
set -f; new=; IFS=:; for p in $PATH; do [ "${p%%/}" = "$d" ] || new="${new:+$new:}$p"; done; unset IFS; set +f
PATH=$new
export PATH
exec boxer shell %[1]s -- "$@"
`

// InstallHarness writes shims named after harness binaries that exec `boxer shell <name>`, so an
// orchestrator that spawns the harness by name lands inside the guest.
func InstallHarness(dir string, names []string) ([]string, error) {
	files := map[string][]byte{}
	for _, n := range names {
		files[n] = []byte(fmt.Sprintf(harnessTemplate, n))
	}
	return place(dir, HarnessMarker, names, files)
}

// DefaultDir is where `boxer shim install` writes without an argument.
func DefaultDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "boxer", "shims")
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		return filepath.Join(home, ".local", "share", "boxer", "shims")
	}
	return filepath.Join(os.TempDir(), "boxer-"+strconv.Itoa(os.Getuid()), "shims")
}

// shellTemplate is a bash stand-in: an interactive shell in the guest for the current worktree.
// --tty is what makes it a shell rather than a pipe: a harness that substitutes its terminal's
// shell connects over pipes, and without a terminal bash never prints a prompt — so a harness that
// finds the end of a command's output by looking for the prompt waits for one that never comes.
// --noediting turns readline off, which is what keeps that stream readable: with it on, a terminal
// emits bracketed-paste markers and echoes each command back, and a harness parsing the output
// reads its own input as the command's result and loops.
//
// PROMPT_COMMAND is carried across because that is how a harness driving a terminal installs its
// prompt: OpenHands sets PROMPT_COMMAND to export a PS1 carrying a metadata block, and reads the
// command's exit code back out of it. boxer does not forward host environment into the guest, so
// without this the guest shell keeps the image's default prompt and the harness sees no metadata
// at all and waits for output that never ends.
//
// PS1 and PS2 are deliberately absent: a non-interactive shell strips both from the environment,
// so a wrapper script cannot observe them however it is written. PROMPT_COMMAND survives and
// reassigns PS1 at every prompt, which is the mechanism the harness relies on anyway. Each
// variable is expanded only when set, so an unset one does not arrive as an empty one.
//
// --norc is the other half of carrying PS1: an interactive bash reads the image's rc files, and a
// stock Debian bashrc assigns PS1 unconditionally, so the harness's prompt is overwritten a moment
// after it arrives. Without rc files the environment's prompt is the one that survives.
// Any harness that lets you name its shell binary (OpenHands' terminal tool, for one) runs every
// command in the sandbox with no other integration. boxer run passes the PTY through.
//
// Only an interactive shell is given a terminal it did not have. `boxer-bash -c '<line>'` and
// `boxer-bash script.sh` are how most harnesses call a shell, they print no prompt, and a forced
// terminal there echoed piped input back into the output and turned every newline into CRLF;
// `boxer run` still gives them one when the caller's own stdin and stdout are terminals.
//
// An image without bash (Alpine's busybox has none) gets sh, with a line saying so, rather than
// env's bare "can't execute 'bash'" and status 127: `-c` and a script file mean the same to sh.
const shellTemplate = `#!/bin/sh
# boxer shell wrapper: the sandbox's bash, for harnesses with a configurable shell path.
export PATH
tty=--tty
for a in "$@"; do
  case $a in --*) ;; -*c*) tty=; break ;; -*) ;; *) tty=; break ;; esac
done
exec boxer run $tty -- env \
  ${PROMPT_COMMAND+PROMPT_COMMAND="$PROMPT_COMMAND"} ${TERM+TERM="$TERM"} \
  ${GIT_PAGER+GIT_PAGER="$GIT_PAGER"} ${PAGER+PAGER="$PAGER"} \
  sh -c 'command -v bash >/dev/null 2>&1 && exec bash --noediting --norc "$@"
echo "boxer: warning: the sandbox image has no bash, so this runs in sh" >&2
exec sh "$@"' boxer-bash "$@"
`

// InstallShell writes dir/boxer-bash and returns its path.
func InstallShell(dir string) (string, error) {
	written, err := place(dir, HarnessMarker, []string{"boxer-bash"}, map[string][]byte{"boxer-bash": []byte(shellTemplate)})
	if err != nil {
		return "", err
	}
	return written[0], nil
}

// HarnessMarker names a directory of harness shims or boxer-bash. It is a marker of its own: the
// hook reads Marker as "the program shims are on PATH" before letting a block-only harness defer
// to them, and a directory of harness shims holds none of those.
const HarnessMarker = ".boxer-harness-shims"

func isShimDir(dir string) bool {
	for _, m := range []string{Marker, HarnessMarker} {
		if _, err := os.Stat(filepath.Join(dir, m)); err == nil {
			return true
		}
	}
	return false
}
