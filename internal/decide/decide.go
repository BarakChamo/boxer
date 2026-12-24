// Package decide holds the single decision boxer makes about a shell command: leave it alone,
// rewrite it into the sandbox, or refuse it. It is pure so every harness dialect shares one
// tested function and contains no decision of its own (R-CMD-8).
package decide

import (
	"path"
	"slices"
	"strings"

	"github.com/BarakChamo/boxer/internal/sh"
)

// containment are the BOXER_ variables that change where a command runs, what it may reach, or
// which of the repository's settings take effect: the ones behind a key `boxer trust` holds back
// (backend, isolation, smolfile, urls), BOXER_TRUST, which approves every configuration, and the
// paths of programs boxer runs on the host (BOXER_SMOLVM, BOXER_PORTLESS). Setting one from a
// command line is refused; the others (BOXER_OUTPUT, BOXER_CPUS, ...) only change how boxer
// reports or how large the sandbox is, and the docs show them set that way.
var containment = map[string]bool{
	"BOXER_INSIDE": true, "BOXER_MODE": true, "BOXER_ENFORCEMENT": true, "BOXER_ON_SANDBOX_UNAVAILABLE": true,
	"BOXER_INTEGRATION": true, "BOXER_NETWORK_MODE": true, "BOXER_SHIM": true, "BOXER_SMOLVM": true,
	"BOXER_TRUST": true, "BOXER_BACKEND": true, "BOXER_ISOLATION": true, "BOXER_SMOLFILE": true, "BOXER_URLS": true,
	"BOXER_PORTLESS": true, "BOXER_SANDBOX_GIT": true, "BOXER_SNAPSHOTS": true,
}

// overridesBoxer reports a line that changes boxer's own configuration, which is the person's to
// change and not a command's. One kind assigns a containment variable: as a prefix
// (`BOXER_X=1 cmd`), as an argument to export, env, declare, typeset, readonly or local, through
// `printf -v` or `read`, or as a bare name those export, at any depth the reader reaches. Only
// setting counts: `grep -rn BOXER_MODE= .` and `echo "BOXER_INSIDE=1"` name one without setting
// it. The other runs `boxer trust`, which approves the repository's held-back settings: an agent
// that could run it would approve the configuration that it, or code it ran, had just written.
func overridesBoxer(cmd string, depth int) bool {
	if depth > maxDepth {
		return false
	}
	cmds, subs, ok := lex(cmd)
	if !ok {
		return false
	}
	for _, sub := range subs {
		if overridesBoxer(sub, depth+1) {
			return true
		}
	}
	for _, words := range cmds {
		if overridesIn(words, depth) {
			return true
		}
	}
	return false
}

// approves reports boxer arguments that approve a configuration: `boxer trust` with anything but
// --show, which only prints. A subcommand decided when the line runs (`boxer $x`) may be trust,
// so it counts too.
func approves(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if strings.ContainsAny(args[0], "$*?[{") {
		return true
	}
	if args[0] == "githook" {
		return true // git calls it, and it runs what this environment calls a hook
	}
	if args[0] != "trust" {
		return false
	}
	// Go's flag package reads -show and --show alike, lets a later --show=false undo an earlier
	// one, and stops at the first other word, so `boxer trust x --show` approves. Only show flags
	// and nothing else make a line that reads without approving.
	for _, a := range args[1:] {
		if f := strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"); f != "show" && f != "show=true" || a == f {
			return true
		}
	}
	return len(args) == 1
}

func allAssignments(words []string) bool {
	for _, w := range words {
		if !isAssignment(w) {
			return false
		}
	}
	return true
}

// varName is the variable a word names or assigns: `BOXER_MODE+=x`, `BOXER_MODE[0]=x` and
// `BOXER_MODE` are all BOXER_MODE.
func varName(w string) string {
	name, _, _ := strings.Cut(w, "=")
	name = strings.TrimSuffix(name, "+")
	if k := strings.IndexByte(name, '['); k > 0 {
		name = name[:k]
	}
	return name
}

func overridesIn(words []string, depth int) bool {
	k, fromStdin := 0, false
	for k < len(words) {
		w := words[k]
		switch {
		case strings.Contains(w, "=") && isAssignment(varName(w)+"=x"):
			if containment[varName(w)] {
				return true
			}
			k++
			continue
		case keywords[w]:
			k++
			continue
		}
		if _, ok := wrappers[baseName(w)]; ok && baseName(w) != "env" {
			j, ok := skipWrapper(baseName(w), words[k+1:])
			if !ok {
				j = 0
			}
			for _, a := range words[k+1 : k+1+min(j, len(words)-k-1)] {
				if isAssignment(a) && containment[varName(a)] { // sudo VAR=value cmd
					return true
				}
			}
			fromStdin = fromStdin || strings.HasSuffix(baseName(w), "xargs")
			k += 1 + j
			continue
		}
		break
	}
	if k >= len(words) {
		return false
	}
	args := words[k+1:]
	name := baseName(words[k])
	if shells[name] {
		name = "sh"
	}
	switch name {
	case "boxer":
		// xargs completes boxer's arguments from what it reads, and that can be `trust`.
		return fromStdin || approves(args)
	case "parallel", "sem":
		// parallel, like xargs, appends what it reads to the command it is given.
		for _, a := range args {
			if f := strings.Fields(a); len(f) > 0 && baseName(f[0]) == "boxer" || overridesBoxer(a, depth+1) {
				return true
			}
		}
	case "export", "declare", "typeset", "readonly", "local":
		nameref, printing := slices.Contains(args, "-n"), slices.Contains(args, "-p")
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			// An assignment sets it; a bare name after export exports whatever this line set it
			// to; a nameref (`declare -n r=BOXER_MODE`) makes another name set it. `declare -p`
			// only prints, and `export X=BOXER_MODE` only names it.
			name, val, assigns := strings.Cut(a, "=")
			switch {
			case printing:
			case !isAssignment(varName(name) + "=x"):
				// A name built when the line runs (`export $B=1`) may be any of boxer's.
				return true
			case containment[varName(name)] && (assigns || words[k] == "export"):
				return true
			case nameref && containment[val]:
				return true
			}
		}
	case "env":
		for _, a := range args {
			if isAssignment(a) && containment[varName(a)] {
				return true
			}
		}
		if line, ok := envSplit(args); ok && overridesBoxer(line, depth+1) {
			return true
		}
		if j, ok := skipWrapper("env", args); ok && j < len(args) {
			return overridesIn(args[j:], depth)
		}
	case "printf":
		for j, a := range args {
			if a == "-v" && j+1 < len(args) && containment[varName(args[j+1])] {
				return true
			}
		}
	case "read", "mapfile", "readarray":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") && containment[varName(a)] {
				return true
			}
		}
	case "sh", "eval", "trap", "watch", "su", "script":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") && overridesBoxer(a, depth+1) {
				return true
			}
		}
	}
	return false
}

// Action is what the caller should do with the command.
type Action int

const (
	// Allow runs the command unchanged on the host.
	Allow Action = iota
	// Rewrite replaces the command with the sandboxed form in Decision.Command.
	Rewrite
	// Block refuses the command; Decision.Reason and Fix explain to the agent.
	Block
)

// Input is everything the decision depends on. VM state is deliberately absent: `boxer run`
// owns provisioning and the failure policy.
type Input struct {
	Command     string
	Mode        string // rewrite | tool | off
	Intercept   []string
	Passthrough []string
	// Opaque marks a command in a language the reader does not speak (PowerShell). It is
	// sandboxed whole, as an unreadable line is.
	Opaque bool
	// Run is the command that puts a line in the sandbox, identity flags included; "" is "boxer run".
	Run string
	// Checkout reports whether a directory, as `cd` would be given it, is inside a git checkout on
	// this machine. nil is no: then no `cd` is taken out of the sandboxed part of a line.
	Checkout func(dir string) bool
	// Outside reports a path, absolute or from the line's directory, that is not in the worktree once
	// links are followed. nil judges by the path alone.
	Outside func(p string) bool
}

// Decision is the outcome. Command is set only for Rewrite.
type Decision struct {
	Action  Action
	Command string
	Reason  string
	Fix     string
	// Host is set when Command still runs a passthrough program on the host, beside what it sandboxes.
	// That part is not boxer's to approve.
	Host bool
	// Hooks is set when the line, or what Command leaves of it on the host, runs git in a way that can
	// run the repository's hooks.
	Hooks bool
}

// Decide applies the decision tree from requirements §3.4.
func Decide(in Input) Decision {
	cmd := strings.TrimSpace(in.Command)
	if in.Mode == "off" || cmd == "" {
		return Decision{Action: Allow}
	}
	// A line that sets one of boxer's own variables is changing how boxer treats it:
	// `BOXER_INSIDE=1 boxer run -c 'npm i'` ran on the host, and `export BOXER_MODE=off` would
	// switch off every later command in a persistent shell. Neither is an agent's to decide.
	// `boxer trust` and BOXER_TRUST=1 would approve a configuration the agent may have written itself.
	if overridesBoxer(cmd, 0) {
		return Decision{
			Action: Block,
			Reason: "this line changes boxer's own configuration: it sets one of boxer's variables (BOXER_*) or approves " +
				"this repository's settings with `boxer trust`. Those are decisions for the person running boxer, not a command",
			Fix: "run the command without the BOXER_ setting; if the configuration needs approving, ask the person to run `boxer trust` themselves",
		}
	}
	out := decide(in, cmd)
	run := cmd // what this machine's shell is given
	switch {
	case out.Action == Block && !out.Host || in.Opaque:
		return out
	case out.Action != Allow:
		run = out.Command + out.Fix // one of them is the divided line
	}
	if p := leaves(in, run, 0); p != "" {
		return Decision{
			Action: Block,
			Reason: "this line would open " + p + " on this machine and not in the sandbox, and boxer cannot see that it is in this worktree",
			Fix:    "use a file in the worktree, by its path from here",
		}
	}
	return out
}

func decide(in Input, cmd string) Decision {
	if in.Opaque && len(in.Intercept) == 0 || !in.Opaque && !needsSandbox(cmd, in.Intercept, in.Passthrough) {
		return Decision{Action: Allow, Hooks: !in.Opaque && runsHooks(cmd, 0)}
	}
	if in.Run == "" {
		in.Run = "boxer run"
	}
	wrapped, host := in.Run+" -c "+sh.Quote(cmd), false
	if !in.Opaque {
		out, how := divide(in, cmd)
		switch {
		case how == whole:
		case how == stuck:
			return Decision{
				Action: Block,
				Reason: "this line mixes commands that run in the sandbox with ones that need this machine (" + strings.Join(needsHost(in, cmd), ", ") +
					"), in a way boxer cannot take apart",
				Fix: "run them as separate commands: " + strings.Join(needsHost(in, cmd), ", ") + " on a line of their own, and the rest on another",
			}
		case out == cmd:
			return Decision{Action: Allow, Hooks: runsHooks(cmd, 0)} // nothing in it was left for the sandbox
		default:
			wrapped, host = out, how == mixed
		}
	}
	switch in.Mode {
	case "tool":
		return Decision{
			Action: Block,
			Reason: "this repository runs commands in a sandbox; use the boxer_run tool or `boxer run`",
			Fix:    wrapped,
			Host:   host,
		}
	default:
		return Decision{Action: Rewrite, Command: wrapped, Host: host, Hooks: host && runsHooks(wrapped, 0)}
	}
}

// needsSandbox is true when any program the line runs is intercepted and not passthrough,
// including programs inside command substitution, `sh -c`, `eval` and wrappers such as `env`,
// `sudo` and `timeout`. The line is then wrapped whole (R-CMD-3). boxer itself always stays on
// the host: a line that is only `boxer run ...` is already sandboxed, and wrapping it would run
// boxer inside the guest. A line boxer cannot read is sandboxed rather than let through.
func needsSandbox(cmd string, intercept, passthrough []string) bool {
	all := len(intercept) == 1 && intercept[0] == "*"
	progs, ok := programs(cmd, 0)
	if !ok {
		return len(intercept) > 0
	}
	for _, raw := range progs {
		// Lower case: macOS's filesystem is case-insensitive, and `NPM i` runs npm there.
		prog := strings.ToLower(path.Base(raw))
		if prog == "" || prog == "." && !all || prog == "boxer" || containsFold(passthrough, prog) || all && shellOnly[prog] {
			continue
		}
		if all || intercepted(intercept, raw) {
			return true
		}
	}
	return false
}

// shellOnly are builtins that change only the shell they run in. With intercept = ["*"] a line of
// nothing else stays on the host: the harness's shell keeps its directory between commands, and
// `cd app` in the sandbox moved a shell that ended with the line.
var shellOnly = map[string]bool{"cd": true, "pushd": true, "popd": true, "pwd": true, "export": true, "unset": true,
	"set": true, "umask": true, "exit": true, "true": true, "false": true, ":": true}

func containsFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(x string) bool { return strings.EqualFold(x, s) })
}

// aliases are other names an intercepted program is installed or run under. corepack runs npm,
// pnpm and yarn, so it goes where npm goes.
var aliases = map[string]string{"nodejs": "node", "uvx": "uv", "pnpx": "pnpm", "yarnpkg": "yarn", "gmake": "make",
	"pipx": "pip", "py.test": "pytest", "corepack": "npm", "gradlew": "gradle", "mvnw": "mvn"}

// toolDirs are where package managers put a project's own tools, and the interpreter each runs
// under: `./node_modules/.bin/vitest` is `npx vitest` spelled as a path.
var toolDirs = []struct{ dir, prog string }{
	{"node_modules/.bin/", "node"}, {".venv/bin/", "python"}, {"venv/bin/", "python"}, {"vendor/bin/", "php"},
}

// canonical is the program a name stands for: its alias, cargo for a cargo-* subcommand, or the
// name without a version suffix (pip3.12 and pip3 are pip, node22 is node, go1.22 is go).
func canonical(prog string) string {
	if a, ok := aliases[prog]; ok {
		return a
	}
	if strings.HasPrefix(prog, "cargo-") {
		return "cargo"
	}
	return strings.TrimSuffix(strings.TrimRight(prog, "0123456789."), "-")
}

// intercepted reports whether the program raw names is in intercept by its own name, by the program
// it stands for, or by the interpreter of the tool directory its path is in. pip3 is the only pip
// on a stock macOS, and matching names exactly ran it on the host.
func intercepted(intercept []string, raw string) bool {
	for _, t := range toolDirs {
		if strings.HasPrefix(raw, t.dir) || strings.Contains(raw, "/"+t.dir) {
			if containsFold(intercept, t.prog) {
				return true
			}
		}
	}
	prog := path.Base(raw)
	return containsFold(intercept, prog) || containsFold(intercept, canonical(strings.ToLower(prog)))
}

// NamedByPath reports whether the line runs an intercepted program by a path rather than by name
// (`/opt/homebrew/bin/npm i`, `./node_modules/.bin/node x`), or by a name it has no shim under
// (`pip3`, `node22`: shims are written for the intercept list's own names), which a PATH shim
// never sees. It looks
// at the program positions the reader found, including inside `sh -c` and substitutions; a path
// elsewhere in the line (`cd packages/node && npm test`) does not count. A line it cannot read
// counts, so a block-only harness refuses it rather than trust a shim.
func NamedByPath(cmd string, intercept []string) bool {
	progs, ok := programs(cmd, 0)
	if !ok || choosesPath(cmd) {
		return true
	}
	all := len(intercept) == 1 && intercept[0] == "*"
	for _, raw := range progs {
		base := path.Base(raw)
		if strings.Contains(raw, "/") && (all || intercepted(intercept, raw)) || !all && !containsFold(intercept, base) && intercepted(intercept, base) {
			return true
		}
	}
	return false
}

// choosesPath reports a line that changes where a bare name is looked up, which a PATH shim then
// never sees: `PATH=/opt/homebrew/bin npm i`, `export PATH=...`, `env -P dir npm`, `command -p npm`,
// `hash -p /real/npm npm`. Called only on a line programs could read, so every part of it lexes
// and the nesting is bounded.
func choosesPath(cmd string) bool {
	cmds, subs, _ := lex(cmd)
	for _, sub := range subs {
		if choosesPath(sub) {
			return true
		}
	}
	for _, words := range cmds {
		for j, w := range words {
			// An assignment, not a word that looks like one: `echo "PATH=$PATH"` sets nothing.
			setter := slices.Contains([]string{"export", "env", "declare", "typeset", "readonly", "local"}, baseName(words[0]))
			if varName(w) == "PATH" && strings.Contains(w, "=") && (setter || allAssignments(words[:j])) {
				return true
			}
			if j+1 < len(words) && words[j+1] == "-p" && (w == "command" || w == "hash") || baseName(w) == "env" && j+1 < len(words) && words[j+1] == "-P" {
				return true
			}
			if shells[path.Base(w)] || w == "eval" {
				for _, a := range words[j+1:] {
					if !strings.HasPrefix(a, "-") && choosesPath(a) {
						return true
					}
				}
			}
		}
	}
	return false
}
