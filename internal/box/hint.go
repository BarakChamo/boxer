package box

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BarakChamo/boxer/internal/config"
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
		if name == "boxer" {
			fmt.Fprint(w, "boxer: boxer runs on this machine and not in the sandbox, so a command in the sandbox cannot call it\n"+
				"boxer: fix: run the boxer command on its own; for a server the sandbox runs, use http://127.0.0.1:<its port> in place of $(boxer url)\n")
			continue
		}
		fix := "install it in the sandbox with image_setup in boxer.toml; if it has to run on this machine, ask the person to add it to passthrough"
		if held := e.HeldFix("passthrough", func(c config.Config) bool { return slices.Contains(c.Passthrough, name) }); held != "" {
			fix = held
		} else if held := e.HeldFix("build", func(c config.Config) bool { return c.Build != "" }); held != "" {
			fix = held
		}
		fmt.Fprintf(w, "boxer: %s is installed on this machine and not in the sandbox\nboxer: fix: %s\n", name, fix)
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
			if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home+"/.") {
				fix = "do without it: it is the person's own configuration, or a login. If the command cannot, ask the person running boxer"
			}
			if rel, err := filepath.Rel(e.Scope.Root, p); err == nil && filepath.IsLocal(rel) {
				fix = "use " + filepath.ToSlash(filepath.Join(e.MountAt(), rel)) + ", which is where the sandbox has it"
			}
			fmt.Fprintf(w, "boxer: %s is on this machine; the sandbox does not have it at that path\nboxer: fix: %s\n", p, fix)
		}
	}
}

// hintHostAddress says so when a failed command used the address of its own server that only this
// machine can reach: the forwarded host port, or the [urls] name, whose proxy listens here.
func (e *Env) hintHostAddress(w io.Writer, text string) {
	m, ok := e.seenMachine()
	if !ok {
		return
	}
	urls := e.URLs(m)
	ports := e.hostPorts(m)
	for _, guest := range slices.Sorted(maps.Keys(ports)) {
		host := ports[guest]
		used := regexp.MustCompile(`(?:127\.0\.0\.1|localhost|\[::1\])(?::| port )` + regexp.QuoteMeta(host) + `\b`).FindString(text)
		if name := urls[guest]; used == "" && name != "" && strings.Contains(text, name) {
			used = name
		}
		if used == "" || host == guest {
			continue
		}
		fmt.Fprintf(w, "boxer: %s is where this machine reaches the sandbox's port %s; nothing answers there inside the sandbox\n"+
			"boxer: fix: use http://127.0.0.1:%s in a command that runs in the sandbox\n", used, guest, guest)
	}
}
