package decide

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BarakChamo/boxer/internal/sh"
)

// A line that runs both kinds of program (`npm test && git commit -m x && git push`) used to go to
// the sandbox whole, where git has neither the repository nor the credentials, and failed at the
// first git. divide takes it apart instead: what is sandboxed is wrapped, and each passthrough
// program stays exactly as it was typed, so the harness's own permission rules still see it.
//
// It never guesses. Each step keeps the line's meaning or gives up, and the result is read again
// before it is used: anything it left on the host must be something the host may run.

// outcome is what divide made of a line.
type outcome int

const (
	whole outcome = iota // send the line to the sandbox as it is
	apart                // rewritten, with only the shell's own builtins left on the host
	mixed                // rewritten, with a passthrough program on the host
	stuck                // it needs both sides and cannot be taken apart
)

// part is one command between two operators at the line's top level, as offsets into its runes. A
// loop, a group or a here-document's lines are one part.
type part struct {
	from, to int
	op       string // the operator after it, with any newlines that follow
	words    []string
}

// kind is where a part belongs.
type kind int

const (
	either kind = iota // runs the same on both sides: it goes with its neighbour
	guest
	host
	level  // moves or ends the shell the line runs in: always on the host
	shared // sets something for the rest of the line: on the host, and repeated in each sandboxed run
	trap   // sets what a program on the other side would run
)

var (
	opens  = map[string]bool{"if": true, "while": true, "until": true, "for": true, "case": true, "select": true, "{": true}
	closes = map[string]bool{"fi": true, "done": true, "esac": true, "}": true}

	levels  = map[string]bool{"cd": true, "pushd": true, "popd": true, "exit": true}
	shareds = map[string]bool{"set": true, "export": true, "unset": true, "umask": true}
	// stickies leave state behind that only their own shell has, so what follows them in the sandbox
	// has to be in the same run.
	stickies = map[string]bool{"source": true, ".": true, "eval": true, "declare": true, "typeset": true, "local": true,
		"readonly": true, "read": true, "mapfile": true, "readarray": true, "let": true, "shopt": true, "trap": true, "hash": true}
	// jobs name what the shell started in the background, or replace the shell.
	jobs = map[string]bool{"wait": true, "jobs": true, "fg": true, "bg": true, "disown": true, "exec": true}

	// plain builtins and stdin filters mean the same on both sides.
	plain   = map[string]bool{"echo": true, "printf": true, "test": true, "[": true, "sleep": true, "true": true, "false": true, ":": true, "pwd": true}
	filters = map[string]int{"cat": 0, "head": 0, "tail": 0, "wc": 0, "uniq": 0, "grep": 1, "egrep": 1, "fgrep": 1, "tr": 2} // operands before a file name

	assigns   = regexp.MustCompile(`\b([A-Za-z_]\w*)\+?=`)
	readsInto = regexp.MustCompile(`\b(?:for|select|read|mapfile|readarray)\s+([^;\n|&]*)`)
	function  = regexp.MustCompile(`^\s*(function\s|[\w-]+\s*\(\))`)
	harmless  = regexp.MustCompile(`[0-9]*>&[0-9-]|(?:&|[0-9]*)>>?\s*/dev/null`)
	numeric   = regexp.MustCompile(`^[+-]?[0-9]+$`)
	shortFlag = regexp.MustCompile(`^-[A-Za-z0-9]+$`)
)

// parts splits a line at its top-level operators. ok is false when its loops and groups do not
// balance as boxer reads them.
func parts(cmd string) (out []part, ok bool) {
	var ops []op
	cmds, _, ok := lexOps(cmd, &ops)
	if !ok {
		return nil, false
	}
	r := []rune(cmd)
	depth, seen, from, line := 0, 0, 0, 0 // line is how many parts there were when this physical line began
	enter := func(upto int) bool {
		for ; seen < upto; seen++ {
			for _, w := range cmds[seen] {
				switch {
				case opens[w]:
					depth++
				case closes[w]:
					depth--
				}
				if !keywords[w] || headers[w] {
					break
				}
			}
			if depth < 0 {
				return false
			}
		}
		return true
	}
	add := func(to, next int, op string) {
		blank := func(i int) bool { return r[i] == ' ' || r[i] == '\t' }
		for from < to && blank(from) {
			from++
		}
		for to > from && blank(to-1) && (to < 2 || r[to-2] != '\\') {
			to--
		}
		if from < to {
			out = append(out, part{from: from, to: to, op: op})
		} else if len(out) > 0 {
			out[len(out)-1].op += op
		}
		from = next
	}
	for k := 0; k < len(ops); k++ {
		o := ops[k]
		if !enter(o.cmds) {
			return nil, false
		}
		c := r[o.at]
		switch {
		case o.heredoc:
			// The commands on a line that opens a here-document share the text below it.
			if len(out) > line {
				from = out[line].from
				out = out[:line]
			}
			if depth == 0 {
				if c == '\n' {
					add(o.at, o.at+1, "\n")
				} else {
					add(o.at+1, o.at+1, "")
				}
			}
			line = len(out)
			continue
		case c == '(':
			depth++
			continue
		case c == ')':
			if depth--; depth < 0 {
				return nil, false
			}
			continue
		case depth > 0:
			continue
		}
		op, next := string(c), o.at+1
		if next < len(r) && k+1 < len(ops) && ops[k+1].at == next && (c == '&' && r[next] == '&' || c == '|' && (r[next] == '|' || r[next] == '&')) {
			op, next = op+string(r[next]), next+1
			k++
		}
		add(o.at, next, op)
		if c == '\n' {
			line = len(out)
		}
	}
	if !enter(len(cmds)) || depth != 0 {
		return nil, false
	}
	add(len(r), len(r), "")
	for i := range out {
		if c, _, ok := lex(string(r[out[i].from:out[i].to])); ok && len(c) == 1 {
			out[i].words = c[0]
		}
	}
	return out, true
}

// list reports an operator that ends an and-or list, and piped one that joins a pipeline.
func list(op string) bool {
	return op == "" || op[0] == ';' || op[0] == '\n' || op[0] == '&' && !strings.HasPrefix(op, "&&")
}
func piped(op string) bool { return strings.HasPrefix(op, "|") && !strings.HasPrefix(op, "||") }

func substitutes(text string) bool {
	return strings.Contains(text, "$(") || strings.Contains(text, "`") || strings.Contains(text, "<(") || strings.Contains(text, ">(")
}

// writes reports a redirection to a file: those land on the side the command runs on.
func writes(text string) bool { return strings.Contains(harmless.ReplaceAllString(text, ""), ">") }

// kindOf says which side a part belongs on.
func kindOf(in Input, text string, words []string) kind {
	name := ""
	if len(words) > 0 {
		name = strings.ToLower(filepath.Base(words[0]))
	}
	if !substitutes(text) && (len(words) > 0 && allAssignments(words) || shareds[name]) {
		if needsSandbox(text, in.Intercept, in.Passthrough) {
			return trap // GIT_SSH_COMMAND='npm i': what the host's git would then run
		}
		return shared
	}
	if levels[name] {
		return level
	}
	if needsSandbox(text, in.Intercept, in.Passthrough) && !sameEitherWay(in, text, 0) {
		return guest
	}
	progs, _ := programs(text, 0)
	if slices.ContainsFunc(progs, func(p string) bool { return onHost(in, p) }) {
		return host
	}
	if stickies[name] {
		return guest
	}
	return either
}

// sameEitherWay reports a text in which everything intercept = ["*"] would send to the sandbox only
// prints, tests or filters what it is given: `git commit -m "$(cat <<EOF ...)"`, `git log | head -5`.
func sameEitherWay(in Input, text string, depth int) bool {
	cmds, subs, ok := lex(text)
	if len(in.Intercept) != 1 || in.Intercept[0] != "*" || !ok || depth > maxDepth || writes(text) {
		return false
	}
	for _, s := range subs {
		if !sameEitherWay(in, s, depth+1) {
			return false
		}
	}
	for _, words := range cmds {
		name := baseName(words[0])
		if plain[name] || filters1(name, words[1:]) {
			continue
		}
		progs, ok := program(words, depth)
		if !ok || slices.ContainsFunc(progs, func(p string) bool { return !onHost(in, p) && !shellOnly[baseName(p)] }) {
			return false
		}
	}
	return true
}

func onHost(in Input, prog string) bool {
	p := strings.ToLower(filepath.Base(prog))
	return p == "boxer" || containsFold(in.Passthrough, p)
}

// filters1 reports a filter that reads only what is piped to it: it names no file.
func filters1(name string, args []string) bool {
	operands, ok := filters[name]
	if !ok {
		return false
	}
	for _, a := range args {
		switch {
		case numeric.MatchString(a), shortFlag.MatchString(a) && !strings.ContainsAny(a, "fF"):
		default:
			operands--
		}
	}
	return operands >= 0
}

// needsHost names what in a line has to run on this machine: every passthrough program but boxer
// and smolvm, with git named by the subcommand that needs a login.
// NeedsHost names what in cmd only works with this machine's logins: passthrough programs, and git's
// subcommands that talk to a remote.
func NeedsHost(cmd string, passthrough []string) []string {
	return needsHost(Input{Passthrough: passthrough}, cmd)
}

func needsHost(in Input, cmd string) []string {
	var out []string
	add := func(s string) {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	var read func(cmd string, depth int)
	read = func(cmd string, depth int) {
		cmds, subs, ok := lex(cmd)
		if !ok || depth > maxDepth {
			return
		}
		for _, s := range subs {
			read(s, depth+1)
		}
		for _, words := range cmds {
			for i, w := range words {
				p := baseName(w)
				if keywords[w] || isAssignment(w) || hasKey(wrappers, p) {
					continue
				}
				if p == "git" {
					if sub := gitVerb(words[i+1:]); remoteVerbs[sub] {
						add("git " + sub)
					}
				} else if p != "boxer" && p != "smolvm" && containsFold(in.Passthrough, p) {
					add(p)
				} else if rest := words[i+1:]; p == "eval" {
					read(strings.Join(rest, " "), depth+1)
				} else if shells[p] {
					for k := 0; k+1 < len(rest); k++ {
						if shortFlag.MatchString(rest[k]) && strings.HasSuffix(rest[k], "c") {
							read(rest[k+1], depth+1)
							break
						}
					}
				}
				break
			}
		}
	}
	read(cmd, 0)
	return out
}

// remoteVerbs are git's subcommands that talk to another repository, with the host's logins.
var remoteVerbs = map[string]bool{"push": true, "fetch": true, "pull": true, "clone": true, "ls-remote": true, "submodule": true, "lfs": true}

// hookVerbs are git's subcommands that run hooks, and the gh ones that run those.
var hookVerbs = map[string]bool{"commit": true, "push": true, "merge": true, "pull": true, "rebase": true, "checkout": true,
	"switch": true, "am": true, "cherry-pick": true, "revert": true, "worktree": true, "pr": true, "repo": true}

func runsHooks(cmd string, depth int) bool {
	cmds, subs, ok := lex(cmd)
	if !ok || depth > maxDepth {
		return true
	}
	return slices.ContainsFunc(subs, func(s string) bool { return runsHooks(s, depth+1) }) ||
		slices.ContainsFunc(cmds, func(words []string) bool {
			i := slices.IndexFunc(words, func(w string) bool { b := baseName(w); return b == "git" || b == "gh" })
			return i >= 0 && hookVerbs[gitVerb(words[i+1:])]
		})
}

// gitVerb is the subcommand of a git command's arguments.
func gitVerb(args []string) string {
	for j := 0; j < len(args); j++ {
		if !strings.HasPrefix(args[j], "-") {
			return args[j]
		}
		if args[j] == "-c" || slices.Contains(gitTakes, args[j]) {
			j++
		}
	}
	return ""
}

// divide rewrites cmd, a line with something for the sandbox in it, so that only that part goes.
func divide(in Input, cmd string) (string, outcome) {
	// What a line that cannot be divided becomes: the sandbox can do git's local work, given a git and
	// the repository, but nothing that needs a login.
	fail := whole
	if len(needsHost(in, cmd)) > 0 {
		fail = stuck
	}
	if _, ok := programs(cmd, 0); !ok {
		return "", whole // unreadable: it is the sandbox's, as it always was
	}
	ps, ok := parts(cmd)
	if !ok {
		return "", fail
	}
	// `bash -c 'npm test && git push'`: the line is the one in the quotes.
	if w := ps[0].words; len(ps) == 1 && len(w) == 3 && (w[1] == "-c" || w[1] == "-lc") && (w[0] == "sh" || w[0] == "bash" || w[0] == "zsh") &&
		cmd == w[0]+" "+w[1]+" "+sh.Quote(w[2]) {
		out, how := divide(in, w[2])
		return w[0] + " " + w[1] + " " + sh.Quote(out), how
	}
	r := []rune(cmd)
	text := func(a, b int) string { return string(r[ps[a].from:ps[b].to]) }

	// Pipelines first: each becomes one item, or, with both kinds in it, its pieces.
	type item struct {
		first, last int // parts
		kind        kind
		op          string
		sticky      bool
	}
	var items []item
	kinds := make([]kind, len(ps))
	anyHost, anyGuest, background, control := false, false, false, false
	for i, p := range ps {
		t := text(i, i)
		kinds[i] = kindOf(in, t, p.words)
		anyHost = anyHost || kinds[i] == host
		anyGuest = anyGuest || kinds[i] == guest
		background = background || p.op != "" && p.op[0] == '&' && !strings.HasPrefix(p.op, "&&")
		control = control || strings.Contains(t, "$!") || len(p.words) > 0 && jobs[p.words[0]]
	}
	if !anyGuest && !anyHost {
		return "", whole
	}
	for i, k := range kinds {
		// A loop with both kinds in it, or `npm version $(gh ...)`.
		if k == trap || k == guest && len(needsHost(in, text(i, i))) > 0 {
			return "", fail
		}
	}
	if !anyHost {
		// Nothing of the host's in it. Only a leading `cd` into a checkout is taken out, so that it is
		// this machine's path that is meant, and the harness's shell ends up where the line went.
		return hoist(in, cmd, ps, kinds, text)
	}
	if background && control {
		return "", fail
	}
	for i := 0; i < len(ps); {
		j := i
		for j < len(ps)-1 && piped(ps[j].op) {
			j++
		}
		it := item{first: i, last: j, op: ps[j].op, kind: kinds[i]}
		if j > i { // in a pipeline every command has a shell of its own
			it.kind = either
			for k := i; k <= j; k++ {
				switch {
				case kinds[k] == level || kinds[k] == shared:
					return "", fail
				case kinds[k] == either || it.kind == level:
				case it.kind == either:
					it.kind = kinds[k]
				case it.kind != kinds[k]:
					it.kind = level // both: marked here, and rendered piece by piece below
				}
			}
			if w := ps[i].words; it.kind == level && len(w) > 0 && (w[0] == "!" || w[0] == "time") {
				return "", fail // it applies to the whole pipeline
			}
		}
		if w := ps[i].words; j == i && len(w) > 0 {
			it.sticky = it.kind == guest && (stickies[w[0]] || allAssignments(w))
		}
		it.sticky = it.sticky || it.kind == guest && function.MatchString(text(i, j))
		items = append(items, it)
		i = j + 1
	}

	var out, prefix strings.Builder
	var guestText, hostText []string
	quote := func(s string) string {
		guestText = append(guestText, s)
		return in.Run + " -c " + sh.Quote(prefix.String()+s)
	}
	emit := func(s, op string) {
		out.WriteString(s)
		if op == "" {
			return
		}
		if op[0] != '\n' && op[0] != ';' {
			out.WriteByte(' ')
		}
		out.WriteString(op)
		if op[len(op)-1] != '\n' {
			out.WriteByte(' ')
		}
	}
	errexit, sticky := false, false
	dir := ""       // where the line's `cd`s have led, relative to where it started
	leading := true // nothing but shared and level items so far in this list, joined by &&
	for i := 0; i < len(items); {
		it := items[i]
		start := i == 0 || list(items[i-1].op)
		leading = start || leading && strings.HasPrefix(items[i-1].op, "&&")
		t := text(it.first, it.last)
		switch {
		case it.kind == level && it.last > it.first: // a pipeline with both kinds in it
			for k := it.first; k <= it.last; {
				if kinds[k] == host || kinds[k] == either {
					hostText = append(hostText, text(k, k))
					emit(text(k, k), ps[k].op)
					k++
					continue
				}
				m := k
				for m < it.last && (kinds[m+1] == guest || kinds[m+1] == either) {
					m++
				}
				if sticky {
					return "", fail
				}
				emit(quote(text(k, m)), ps[m].op)
				k = m + 1
			}
			leading = false
			i++
		case it.kind == level:
			if w := ps[it.first].words; strings.HasPrefix(w[0], "cd") || w[0] == "pushd" {
				if len(w) == 2 && !strings.ContainsAny(w[1], "$`~*?[{") && !strings.HasPrefix(w[1], "-") && in.Checkout != nil {
					if dir = join(dir, w[1]); !in.Checkout(dir) {
						return "", fail // a path of the sandbox's own, or no path at all
					}
				}
			}
			hostText = append(hostText, t)
			emit(t, it.op)
			i++
		case it.kind == shared:
			if !leading || i+1 < len(items) && strings.HasPrefix(it.op, "||") {
				return "", fail // it may not run, and repeating it would say it did
			}
			errexit = errexit || ps[it.first].words[0] == "set"
			hostText = append(hostText, t)
			emit(t, it.op)
			prefix.WriteString(t + "\n")
			i++
		case it.kind == host || it.kind == either:
			hostText = append(hostText, t)
			emit(t, it.op)
			leading = false
			i++
		default:
			// A run of sandboxed items, as long as one shell for them means what the line's did.
			j, crossed, stick := i, false, it.sticky
			before := ""
			if !start {
				before = items[i-1].op[:2]
			}
			// Under set -e each stays by itself: `a && b` as one command ends the line when a fails.
			for !errexit && j+1 < len(items) && (items[j+1].kind == guest || items[j+1].kind == either) {
				op := items[j].op
				if list(op) {
					if !start {
						break
					}
					crossed = true
				} else if !start && op[:2] != before {
					break // (host && a) || b is not host && (a || b)
				}
				j++
				stick = stick || items[j].sticky
			}
			if sticky || crossed && items[j].op != "" && items[j].op[0] == '&' && !strings.HasPrefix(items[j].op, "&&") {
				return "", fail
			}
			sticky = stick
			s := text(it.first, items[j].last)
			if i > 0 && (strings.Contains(t, "$?") || strings.Contains(t, "PIPESTATUS")) {
				return "", fail // the status it asks for is the host's
			}
			if rest, not := strings.CutPrefix(s, "! "); not && errexit {
				emit("! "+quote(rest), items[j].op) // set -e lets a negated command fail
			} else {
				emit(quote(s), items[j].op)
			}
			leading = false
			i = j + 1
		}
	}
	if crossesOver(strings.Join(guestText, "\n"), strings.Join(hostText, "\n"), prefix.String()) {
		return "", fail
	}
	line := strings.TrimSpace(out.String())
	if len(guestText) == 0 {
		return cmd, mixed
	}
	if !hostMayRun(in, line) {
		return "", fail
	}
	return line, mixed
}

// hoist takes the `cd`s that begin a sandboxed line out of it when each leads into a checkout.
func hoist(in Input, cmd string, ps []part, kinds []kind, text func(a, b int) string) (string, outcome) {
	dir, n := "", 0
	for n < len(ps)-1 && kinds[n] == level && in.Checkout != nil && strings.HasPrefix(ps[n].op, "&&") {
		w := ps[n].words
		if len(w) != 2 || w[0] != "cd" || strings.ContainsAny(w[1], "$`~*?[{") || strings.HasPrefix(w[1], "-") || writes(text(n, n)) {
			break
		}
		if dir = join(dir, w[1]); !in.Checkout(dir) {
			break
		}
		n++
	}
	if n == 0 || !slices.Contains(kinds[n:], guest) {
		return "", whole
	}
	// `cd a && b || c` is (cd a && b) || c: with the rest in one run, c no longer sees a failed cd. The
	// directory was just found, so it does not fail; `;` after a list keeps its meaning too.
	line := text(0, n-1) + " && " + in.Run + " -c " + sh.Quote(strings.TrimSpace(string([]rune(cmd)[ps[n].from:])))
	if !hostMayRun(in, line) {
		return "", whole
	}
	return line, apart
}

func join(dir, to string) string {
	if filepath.IsAbs(to) {
		return to
	}
	return filepath.Join(dir, to)
}

// crossesOver reports a variable one side sets and the other reads; shared ones are on both.
func crossesOver(guest, host, shared string) bool {
	reads := func(text, name string) bool {
		return regexp.MustCompile(`\$\{?[#!]?` + name + `(?:\W|$)`).MatchString(text)
	}
	names := func(text string) (out []string) {
		for _, m := range assigns.FindAllStringSubmatch(text, -1) {
			out = append(out, m[1])
		}
		for _, m := range readsInto.FindAllStringSubmatch(text, -1) {
			for _, w := range strings.Fields(m[1]) {
				if isAssignment(w + "=") {
					out = append(out, w)
				}
			}
		}
		return out
	}
	both := names(shared)
	for _, n := range names(guest) {
		if reads(host, n) {
			return true
		}
	}
	for _, n := range names(host) {
		if !slices.Contains(both, n) && reads(guest, n) {
			return true
		}
	}
	return false
}

// hostMayRun reads a divided line again: everything left outside `boxer run` must be a passthrough
// program or something that is the same on either side.
func hostMayRun(in Input, line string) bool {
	ps, ok := parts(line)
	if !ok {
		return false
	}
	r := []rune(line)
	return !slices.ContainsFunc(ps, func(p part) bool {
		k := kindOf(in, string(r[p.from:p.to]), p.words)
		return k == guest || k == trap
	})
}
