package box

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	// sh, bash, busybox ash and zsh, in their own words, and boxer's own for a program run without one.
	notInstalled = regexp.MustCompile(`(?m)^(?:/bin/)?(?:sh|bash|ash|dash|zsh|boxer): (?:line )?(?:\d+: |\d+:)?(?:command not found: )?([\w.+-]+)(?:: (?:command )?not found|$)`)
	noSuchFile   = regexp.MustCompile(`(?i)no such file|cannot find|can't open|can't cd|does not exist`)
	absolutePath = regexp.MustCompile(`(?:^|[\s'"(=:])(/[\w.@+-]+(?:/[\w.@+-]+)+)`)
)

// hintOnlyHere says so when a command failed for want of something that is on this machine and not in
// the sandbox. The guest cannot say it: it saw a missing program, or a missing file, like any other.
func (e *Env) hintOnlyHere(w io.Writer, output string) {
	said := map[string]bool{}
	for _, m := range notInstalled.FindAllStringSubmatch(output, -1) {
		name := m[1]
		if _, err := exec.LookPath(name); err != nil || said[name] || len(said) == 3 {
			continue
		}
		said[name] = true
		fmt.Fprintf(w, "boxer: %s is installed on this machine and not in the sandbox\n"+
			"boxer: fix: install it in the sandbox with image_setup in boxer.toml; if it has to run on this machine, ask the person to add it to passthrough\n", name)
	}
	seen := []string{e.Scope.Root, "/usr", "/bin", "/etc", "/dev", "/proc", "/opt"} // the last are the image's own
	for _, m := range e.Cfg.Mounts {
		host, _, _ := strings.Cut(m, ":")
		seen = append(seen, host)
	}
	if e.MountAt() != e.Scope.Root {
		seen = seen[1:]
	}
	for _, line := range strings.Split(output, "\n") {
		if !noSuchFile.MatchString(line) {
			continue
		}
		for _, m := range absolutePath.FindAllStringSubmatch(line, -1) {
			p := strings.TrimRight(m[1], ".")
			if said[p] || len(said) == 3 || slices.ContainsFunc(seen, func(dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }) {
				continue
			}
			if _, err := os.Lstat(p); err != nil {
				continue
			}
			said[p] = true
			fix := "put the file in the worktree, " + e.Scope.Root + ", and use it from there"
			if rel, err := filepath.Rel(e.Scope.Root, p); err == nil && filepath.IsLocal(rel) {
				fix = "use " + filepath.ToSlash(filepath.Join(e.MountAt(), rel)) + ", which is where the sandbox has it"
			}
			fmt.Fprintf(w, "boxer: %s is on this machine; the sandbox does not have it at that path\nboxer: fix: %s\n", p, fix)
		}
	}
}
