package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	gitBlockStart = "# >>> boxer (managed by `boxer install git`; do not edit inside)"
	gitBlockEnd   = "# <<< boxer"
	// gitHookBody warms the sandbox for a worktree the moment git creates it (R-GIT-1): flag 1
	// means the checkout changed the working tree, which is what `git worktree add` fires in the
	// new worktree. Detached, so git returns at once; a hook without boxer on PATH is silent.
	//
	// The block keeps the status the hook had when it reached it, and adds none of its own. It
	// used to be a bare `[ ... ] && ...` chain, whose false test became the hook's status, so
	// `git checkout -- file` (flag 0) exited 1 and broke every script with `set -e`.
	//
	// Every branch switch has flag 1 as well. Only a new worktree or clone comes from the null
	// commit, which is all zeros, so a switch in an existing checkout creates no sandbox.
	gitHookBody = `boxer_rc=$?
case "$1" in *[!0]*) false ;; *) [ "$3" = "1" ] ;; esac && command -v boxer >/dev/null 2>&1 && { boxer up --detach >/dev/null 2>&1 || true; }
(exit $boxer_rc)`
)

// hookPath is the post-checkout hook git runs for repoRoot, honouring core.hooksPath.
//
// husky 9 points core.hooksPath at .husky/_, a directory it regenerates, whose post-checkout
// sources `h` — which runs .husky/post-checkout and exits. A block appended to the generated file
// never ran, and the next `husky` wiped it; .husky/post-checkout is the file the user owns and
// husky runs, so that is where boxer's block goes, and husky reports it.
func hookPath(repoRoot string) (path string, husky bool, err error) {
	out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--git-path", "hooks").Output()
	if err != nil {
		return "", false, err
	}
	dir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoRoot, dir)
	}
	if filepath.Base(dir) == "_" && (filepath.Base(filepath.Dir(dir)) == ".husky" || exists(filepath.Join(dir, "h"))) {
		dir, husky = filepath.Dir(dir), true
	}
	return filepath.Join(dir, "post-checkout"), husky, nil
}

// Git writes boxer's post-checkout hook into the repository's hooks directory, honouring
// core.hooksPath, merging into an existing hook file once. Opt-in only: it touches the
// developer's git configuration, so `boxer install all` leaves it out.
func Git(repoRoot string) (Result, error) {
	path, husky, err := hookPath(repoRoot)
	if err != nil {
		return Result{}, err
	}
	r := &Result{again: "boxer install git"}
	// `core.hooksPath = /dev/null` is the usual way to switch every hook off, and the refusal
	// boxer gave for it was "make /dev/null/post-checkout writable".
	if dir := filepath.Dir(path); exists(dir) && !isDir(dir) {
		return *r, fmt.Errorf("git hooks are turned off in this repository: core.hooksPath is %s, which is not a directory, so git would never run boxer's hook\nfix: git config --unset core.hooksPath (or point it at a hooks directory), then run `boxer install git` again", dir)
	}
	block := gitBlockStart + "\n" + gitHookBody + "\n" + gitBlockEnd + "\n"
	if b, err := readFile(path, r.retry()); os.IsNotExist(err) {
		block = "#!/bin/sh\n" + block
	} else if err != nil {
		return *r, err
	} else {
		// A hook without its executable bit is one git skips, often on purpose. Making it
		// executable for boxer's block would switch the user's own lines back on with it. husky 9
		// runs its hook with `sh -e .husky/post-checkout`, so there the bit means nothing and an
		// ordinary husky hook does not have it.
		if st, err := os.Stat(path); err == nil && st.Mode()&0o111 == 0 && !husky {
			return *r, fmt.Errorf("%s exists but is not executable, so git skips it (disabled); boxer will not enable it\nfix: make it executable (chmod +x %s) or remove it, then run `boxer install git` again", path, path)
		}
		// boxer's block is shell. Appended to a Python or Node hook it is a syntax error on every
		// checkout, so a hook in another language is left alone and the line handed over instead.
		if interp := shebang(string(b)); interp != "" && !shellInterp[interp] {
			return *r, fmt.Errorf("%s is a %s script, not a shell one; not touching it\nfix: add this to it yourself: boxer up --detach (when the checkout flag, $3, is 1)", path, interp)
		}
		if strings.Contains(stripBlock(string(b), gitBlockStart, gitBlockEnd), "\nexit") {
			r.Notes = append(r.Notes, path+" calls exit before its end, so boxer's block, appended last, may never run.")
		}
	}
	if err := r.replaceBlock(path, gitBlockStart, gitBlockEnd, block); err != nil {
		return *r, err
	}
	if err := r.commit(); err != nil {
		return *r, err
	}
	// Executable, without widening the mode of a hook that already ran: 0744 stays 0744. Only a
	// hook boxer created can lack the bit here. husky's hook needs none.
	if st, err := os.Stat(path); err == nil && st.Mode()&0o100 == 0 && !husky {
		if !r.changed(path, os.Chmod(path, st.Mode()|0o111)) {
			return *r, r.finish()
		}
	}
	r.Notes = append(r.Notes, "post-checkout runs `boxer up --detach` in every worktree `git worktree add` creates; boxer must be on PATH where git runs.")
	return *r, nil
}

var shellInterp = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true}

// shebang returns the interpreter a script names, through env: "python3" for
// `#!/usr/bin/env python3`, "" for a file without one.
func shebang(s string) string {
	if !strings.HasPrefix(s, "#!") {
		return ""
	}
	line, _, _ := strings.Cut(s[2:], "\n")
	f := strings.Fields(line)
	if len(f) == 0 {
		return ""
	}
	name := filepath.Base(f[0])
	if name == "env" {
		// The first word after env's own options: `env -S bash -e` runs bash.
		for _, w := range f[1:] {
			if !strings.HasPrefix(w, "-") {
				return filepath.Base(w)
			}
		}
	}
	return name
}

// stripBlock is s without the marked block, so a check on the user's content ignores boxer's.
func stripBlock(s, start, end string) string {
	i := strings.Index(s, start)
	j := strings.Index(s, end)
	if i < 0 || j < i {
		return s
	}
	return s[:i] + s[j+len(end):]
}

// GitInstalled reports whether the repository's post-checkout hook carries boxer's block.
func GitInstalled(repoRoot string) bool {
	path, _, err := hookPath(repoRoot)
	if err != nil {
		return false
	}
	return strings.Contains(string(peek(path)), gitBlockStart)
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
