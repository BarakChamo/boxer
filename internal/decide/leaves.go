package decide

import (
	"path/filepath"
	"slices"
	"strings"
)

// With intercept = ["*"] only git, gh, ssh and boxer itself are left on this machine, and the shell that
// starts them there also opens the files a line redirects to and from: `git log > ~/.aws/credentials` wrote
// that file, and `git diff --no-index /dev/null ~/.ssh/id_ed25519` printed the key. Those are refused when
// the file is outside the worktree. Inside it both sides see the same file.
//
// shortcut: git's options that commonly name a file, not all of them, and nothing of gh's or ssh's, which
// use this machine's logins by design. For more than that the agent itself belongs in the sandbox.

// target is a file a redirection names, and how many commands came before the one it is on.
type target struct {
	cmds int
	path string
}

// leaves returns the first file outside the worktree that cmd, run on this machine, would open, or "".
func leaves(in Input, cmd string, depth int) string {
	if len(in.Intercept) != 1 || in.Intercept[0] != "*" || depth > maxDepth {
		return ""
	}
	var files []target
	cmds, subs, _ := lexInto(cmd, nil, &files) // an unreadable line has none: it went to the sandbox whole
	for _, s := range subs {
		if p := leaves(in, s, depth+1); p != "" {
			return p
		}
	}
	dir, known := "", true // where the line's own `cd`s have led
	outside := func(dir string, known bool, p string) bool {
		switch {
		case p == "" || p == "-" || slices.Contains([]string{"/dev/null", "/dev/stdin", "/dev/stdout", "/dev/stderr", "/dev/tty"}, p) || strings.HasPrefix(p, "/dev/fd/"):
			return false
		case p[0] == '~' || strings.ContainsAny(p, "$`") || !filepath.IsAbs(p) && !known:
			return true
		}
		if p = join(dir, p); in.Outside != nil {
			return in.Outside(p)
		}
		return !filepath.IsLocal(p)
	}
	for i := 0; i <= len(cmds); i++ {
		for _, f := range files {
			if f.cmds == i && outside(dir, known, f.path) {
				return f.path
			}
		}
		if i == len(cmds) {
			break
		}
		words := cmds[i]
		for j := 0; j < len(words); j++ {
			w := words[j]
			name, rest := baseName(w), words[j+1:]
			switch {
			case keywords[w] || isAssignment(w):
				continue
			case hasKey(wrappers, name): // timeout 5 git ...
				n, _ := skipWrapper(name, rest)
				j += n
				continue
			case name == "git":
				at, sure := dir, known
				for k := 0; k+1 < len(rest) && strings.HasPrefix(rest[k], "-"); k++ {
					if rest[k] == "-C" {
						k++
						at, sure = join(at, rest[k]), sure && !strings.ContainsAny(rest[k], "$`~")
					} else if rest[k] == "-c" || slices.Contains(gitTakes, rest[k]) {
						k++
					}
				}
				for _, p := range gitFiles(rest) {
					if outside(at, sure, p) {
						return p
					}
				}
			case name == "cd" || name == "pushd" || name == "popd":
				if len(rest) == 1 && !strings.HasPrefix(rest[0], "-") && !strings.ContainsAny(rest[0], "$`~*?[{") {
					dir, known = join(dir, rest[0]), known || filepath.IsAbs(rest[0])
				} else {
					known = false
				}
			case name == "eval":
				if p := leaves(in, strings.Join(rest, " "), depth+1); p != "" {
					return p
				}
			case shells[name]:
				for k := 0; k+1 < len(rest); k++ {
					if shortFlag.MatchString(rest[k]) && strings.HasSuffix(rest[k], "c") {
						if p := leaves(in, rest[k+1], depth+1); p != "" {
							return p
						}
					}
				}
			}
			break
		}
	}
	return ""
}

// gitFileOptions are the options that name a file git reads or writes, by subcommand; "" is any.
var gitFileOptions = map[string][]string{
	"":       {"--output", "--output-directory", "--file", "--contents", "--pathspec-from-file"},
	"commit": {"-F", "-t", "--template"}, "tag": {"-F"}, "notes": {"-F"}, "merge": {"-F"}, "config": {"-f"},
	"archive": {"-o"}, "format-patch": {"-o"},
}

// gitFiles are the files the arguments of a git command name outside of what git tracks.
func gitFiles(args []string) (out []string) {
	sub := gitVerb(args)
	args = args[min(slices.Index(args, sub)+1, len(args)):]
	// Two paths are compared as files, tracked or not, as soon as one is outside the repository.
	operands := slices.Contains([]string{"diff", "apply", "hash-object"}, sub)
	for i := 0; i < len(args); i++ {
		a, next := args[i], ""
		if i+1 < len(args) {
			next = args[i+1]
		}
		if !strings.HasPrefix(a, "-") {
			if operands && !strings.ContainsAny(a, "$`") { // `git diff $(git merge-base main HEAD)`
				out = append(out, a)
			}
			continue
		}
		for _, o := range append(slices.Clone(gitFileOptions[""]), gitFileOptions[sub]...) {
			long := strings.HasPrefix(o, "--")
			val, joined := strings.CutPrefix(a, o+"=")
			switch {
			case a == o, !long && shortFlag.MatchString(a) && strings.HasSuffix(a, o[1:]): // -aF file
				out = append(out, next)
				i++
			case long && joined:
				out = append(out, val)
			case !long && strings.HasPrefix(a, o):
				out = append(out, a[len(o):])
			default:
				continue
			}
			break
		}
	}
	return out
}
