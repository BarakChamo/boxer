package decide

import (
	"path"
	"slices"
	"strings"
)

// maxDepth bounds how far programs are looked for inside `sh -c`, `eval` and command
// substitution. A line nested deeper than this is treated as naming every program it could, which
// sends it to the sandbox: an unreadable command must not be the one way around the intercept.
const maxDepth = 6

// programs returns the program each simple command in cmd runs, in order, including the commands
// inside command substitution, `sh -c` and `eval`. ok is false when the line was too deeply
// nested to read, or its quoting never closed.
//
// This is a reader, not a shell. It exists because the question "which programs does this line
// run?" was answered by splitting on `&&`, `||`, `|` and `;` and taking the first word, and every
// shape that answer missed ran an intercepted program on the host: `true & npm i`,
// `sh -c 'npm i'`, `env npm i`, `if npm test; then`, `echo $(npm i)`. Quotes are honoured, so an
// operator inside a string is part of the string.
func programs(cmd string, depth int) (progs []string, ok bool) {
	if depth > maxDepth {
		return nil, false
	}
	cmds, subs, ok := lex(cmd)
	if !ok {
		return nil, false
	}
	for _, s := range subs {
		p, ok := programs(s, depth+1)
		if !ok {
			return nil, false
		}
		progs = append(progs, p...)
	}
	for _, words := range cmds {
		p, ok := program(words, depth)
		if !ok {
			return nil, false
		}
		progs = append(progs, p...)
	}
	return progs, true
}

// lex splits cmd into simple commands, each a list of words with quoting removed, and returns
// the text of every command substitution separately, to be read as commands of their own.
// Redirections and their targets are dropped. ok is false for an unterminated quote or
// substitution.
func lex(cmd string) (cmds [][]string, subs []string, ok bool) { return lexOps(cmd, nil) }

// op is an operator lex ended a command at: the rune it is, how many commands came before it, and
// whether it is the newline after a here-document's body.
type op struct {
	at, cmds int
	heredoc  bool
}

// lexOps is lex that also records, in ops, each operator outside quotes and substitutions.
func lexOps(cmd string, ops *[]op) (cmds [][]string, subs []string, ok bool) {
	return lexInto(cmd, ops, nil)
}

// lexInto is lexOps that also records, in files, what each redirection names.
func lexInto(cmd string, ops *[]op, files *[]target) (cmds [][]string, subs []string, ok bool) {
	note := func(o op) {
		if ops != nil {
			*ops = append(*ops, o)
		}
	}
	var words []string
	var word strings.Builder
	inWord := false
	redirect := false // the next word is a redirection target
	hereString := false
	bad := false
	var pending []heredoc // here-documents whose bodies start at the next newline
	flushWord := func() {
		if !inWord {
			return
		}
		w := word.String()
		// Arithmetic evaluates a variable's text, and an array index in it runs any substitution
		// it holds, quoted or not: `x='a[$(npm i)]'; echo $((x))`, `let 'a[$(npm i)]=1'`. So a
		// word holding an index with a substitution is read for it wherever it appears.
		if strings.Contains(w, "[$(") || strings.Contains(w, "[`") {
			// One that does not close runs nothing: arithmetic cannot parse it either. A regex
			// such as grep '[$(]' is the common case.
			if _, inner, ok := lex(w); ok {
				subs = append(subs, inner...)
			}
		}
		if redirect {
			redirect = false
			if files != nil && !hereString {
				*files = append(*files, target{len(cmds), w})
			}
		} else {
			words = append(words, w)
		}
		word.Reset()
		inWord = false
	}
	flushCmd := func() {
		flushWord()
		if len(words) > 0 {
			cmds = append(cmds, words)
		}
		words = nil
	}
	r := []rune(cmd)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case c == '\\':
			if i+1 < len(r) {
				i++
				if r[i] != '\n' {
					word.WriteRune(r[i])
					inWord = true
				}
			}
		case c == '$' && i+1 < len(r) && r[i+1] == '\'':
			// $'...' honours backslash escapes, so `\'` does not end it. Its text is kept with the
			// `$`: a program named this way is decided when the line runs, so it is unreadable.
			j := i + 2
			for j < len(r) && r[j] != '\'' {
				if r[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(r) {
				return nil, nil, false
			}
			word.WriteString("$" + string(r[i+2:j]))
			inWord = true
			i = j
		case c == '\'':
			j := indexRune(r, i+1, '\'')
			if j < 0 {
				return nil, nil, false
			}
			word.WriteString(string(r[i+1 : j]))
			inWord = true
			i = j
		case c == '"':
			j, inner, ok := doubleQuoted(r, i+1)
			if !ok {
				return nil, nil, false
			}
			subs = append(subs, inner...)
			word.WriteString(string(r[i+1 : j]))
			inWord = true
			i = j
		case c == '`':
			j := indexRune(r, i+1, '`')
			if j < 0 {
				return nil, nil, false
			}
			subs = append(subs, string(r[i+1:j]))
			// The text it substitutes is not known here: a word it is part of, the program
			// name above all, is unreadable. `$(echo npm) i` left an empty word, read as no
			// program at all.
			word.WriteString("$")
			inWord = true
			i = j
		case c == '$' && i+1 < len(r) && r[i+1] == '(':
			if i+2 < len(r) && r[i+2] == '(' {
				// $(( arithmetic )) runs nothing itself, but a $(...) inside it still runs: only
				// the substitutions inside the expression are read, never the expression.
				// An expression, so its text is read only for substitutions: `<<` there is a
				// shift, and read as a here-document it hid the lines after it.
				j := matchArith(r, i+2)
				if j < 0 {
					return nil, nil, false
				}
				inner, ok := bodySubs(r[i+3 : j])
				if !ok {
					return nil, nil, false
				}
				subs = append(subs, inner...)
				word.WriteString("$")
				inWord = true
				i = j + 1
				continue
			}
			j := matchParen(r, i+1)
			if j < 0 {
				return nil, nil, false
			}
			subs = append(subs, string(r[i+2:j]))
			word.WriteString("$")
			inWord = true
			i = j
		case (c == '<' || c == '>') && i+1 < len(r) && r[i+1] == '(':
			j := matchParen(r, i+1)
			if j < 0 {
				return nil, nil, false
			}
			subs = append(subs, string(r[i+2:j]))
			// A file name whose content is a command's output: `source <(...)` runs it.
			word.WriteString("$")
			inWord = true
			i = j
		case c == '<' && i+1 < len(r) && r[i+1] == '<' && (i+2 >= len(r) || r[i+2] != '<'):
			// A here-document. Its body is not shell code, so it is skipped rather than read as
			// commands, quotes and comments; with an unquoted delimiter its substitutions run.
			flushWord()
			h, end, ok := heredocAt(r, i)
			if !ok {
				return nil, nil, false
			}
			pending = append(pending, h)
			i = end
		case c == '<' || c == '>':
			// A redirection: an optional fd already in the word (2>), the operator, and a target.
			if inWord && isDigits(word.String()) {
				word.Reset()
				inWord = false
			} else {
				flushWord()
			}
			from := i
			for i+1 < len(r) && (r[i+1] == '>' || r[i+1] == '<' || r[i+1] == '&' || r[i+1] == '|') {
				i++
			}
			hereString = string(r[from:i+1]) == "<<<"
			// >&2 and <&- name a descriptor, not a file.
			if i+1 < len(r) && (isDigit(r[i+1]) || r[i+1] == '-') && r[i] == '&' {
				for i+1 < len(r) && (isDigit(r[i+1]) || r[i+1] == '-') {
					i++
				}
				continue
			}
			redirect = true
		case c == '&' && i+1 < len(r) && r[i+1] == '>':
			flushWord() // &> file
		case c == '\n' && len(pending) > 0:
			flushCmd()
			for _, h := range pending {
				body, end, ok := heredocBody(r, i+1, h)
				if !ok {
					return nil, nil, false
				}
				if !h.quoted {
					inner, ok := bodySubs([]rune(body))
					if !ok {
						return nil, nil, false
					}
					subs = append(subs, inner...)
				}
				i = end
			}
			pending = nil
			note(op{i, len(cmds), true})
		case c == '(' && !inWord && i+1 < len(r) && r[i+1] == '(':
			// An arithmetic command, `(( ... ))`: an expression, read only for substitutions.
			j := matchArith(r, i)
			if j < 0 {
				return nil, nil, false
			}
			inner, ok := bodySubs(r[i+2 : j])
			if !ok {
				return nil, nil, false
			}
			subs = append(subs, inner...)
			flushCmd()
			i = j
		case c == '(' && inWord && !strings.HasSuffix(word.String(), "=") && (i+1 >= len(r) || r[i+1] != ')'):
			// Word text then a parenthesis: zsh's glob qualifiers (`*(e:'npm i':)`) and
			// parameter flags (`${(e)x}`) run code from inside the word. A function definition
			// `f()` and an array `a=(...)` are the forms that are not.
			bad = true
			flushCmd()
		case c == ';' || c == '&' || c == '|' || c == '\n' || c == '(' || c == ')':
			flushCmd()
			note(op{i, len(cmds), false})
		case c == ' ' || c == '\t':
			// Not \r: every shell keeps it in the word, so `a\r#$(npm i)` has no comment in it.
			flushWord()
		case c == '#' && !inWord:
			// Up to the newline, not past it: the newline still ends the command and starts any
			// here-document body, which a comment after `<<EOF` used to swallow.
			for i+1 < len(r) && r[i+1] != '\n' {
				i++
			}
			flushCmd()
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	flushCmd()
	if bad {
		return nil, nil, false
	}
	return cmds, subs, true
}

// heredoc is a pending here-document: its delimiter, whether `<<-` strips leading tabs, and
// whether a quoted delimiter turned expansion off in its body.
type heredoc struct {
	delim        string
	dash, quoted bool
}

// heredocAt reads `<<[-]DELIM` starting at the first '<'. It returns the index of the delimiter's
// last character.
func heredocAt(r []rune, i int) (heredoc, int, bool) {
	var h heredoc
	i += 2
	if i < len(r) && r[i] == '-' {
		h.dash = true
		i++
	}
	for i < len(r) && (r[i] == ' ' || r[i] == '\t') {
		i++
	}
	var d strings.Builder
	start := i
	for i < len(r) && !strings.ContainsRune(" \t\n;|&<>()", r[i]) {
		switch r[i] {
		case '\'', '"':
			j := indexRune(r, i+1, r[i])
			if j < 0 {
				return h, 0, false
			}
			d.WriteString(string(r[i+1 : j]))
			h.quoted = true
			i = j
		case '\\':
			h.quoted = true
			if i+1 < len(r) {
				i++
				d.WriteRune(r[i])
			}
		default:
			d.WriteRune(r[i])
		}
		i++
	}
	if i == start {
		return h, 0, false
	}
	h.delim = d.String()
	return h, i - 1, true
}

// heredocBody returns the body that starts at from and ends at a line that is the delimiter, and
// the index of that line's last character. A body never closed is unreadable: the shell takes
// the rest of the input as text, and boxer cannot say what that hides.
func heredocBody(r []rune, from int, h heredoc) (string, int, bool) {
	for i := from; i <= len(r); {
		j := indexRune(r, i, '\n')
		if j < 0 {
			j = len(r)
		}
		line := string(r[i:j])
		if h.dash {
			line = strings.TrimLeft(line, "\t")
		}
		if line == h.delim {
			end := j
			if end >= len(r) {
				end = len(r) - 1
			}
			return string(r[from:i]), end, true
		}
		if j >= len(r) {
			break
		}
		i = j + 1
	}
	return "", 0, false
}

// bodySubs returns the command substitutions an unquoted here-document's body runs. Quotes in a
// body are text, so only backslashes, backticks and $( are read.
func bodySubs(r []rune) (subs []string, ok bool) {
	for i := 0; i < len(r); i++ {
		switch {
		case r[i] == '\\':
			i++
		case r[i] == '`':
			j := indexRune(r, i+1, '`')
			if j < 0 {
				return nil, false
			}
			subs = append(subs, string(r[i+1:j]))
			i = j
		case r[i] == '$' && i+1 < len(r) && r[i+1] == '(':
			arith := i+2 < len(r) && r[i+2] == '('
			j := matchParen(r, i+1)
			if arith {
				j = matchArith(r, i+1)
			}
			if j < 0 {
				return nil, false
			}
			if i+2 < len(r) && r[i+2] == '(' {
				inner, ok := bodySubs(r[i+3 : j])
				if !ok {
					return nil, false
				}
				subs = append(subs, inner...)
			} else {
				subs = append(subs, string(r[i+2:j]))
			}
			i = j
		}
	}
	return subs, true
}

// doubleQuoted scans a "..." string starting after the opening quote. It returns the index of the
// closing quote and the command substitutions inside it, which run even when quoted.
func doubleQuoted(r []rune, from int) (end int, subs []string, ok bool) {
	for i := from; i < len(r); i++ {
		switch {
		case r[i] == '\\':
			i++
		case r[i] == '"':
			return i, subs, true
		case r[i] == '`':
			j := indexRune(r, i+1, '`')
			if j < 0 {
				return 0, nil, false
			}
			subs = append(subs, string(r[i+1:j]))
			i = j
		case r[i] == '$' && i+1 < len(r) && r[i+1] == '(':
			arith := i+2 < len(r) && r[i+2] == '('
			j := matchParen(r, i+1)
			if arith {
				j = matchArith(r, i+1)
			}
			if j < 0 {
				return 0, nil, false
			}
			if i+2 < len(r) && r[i+2] == '(' { // arithmetic: only what it substitutes
				inner, ok := bodySubs(r[i+3 : j])
				if !ok {
					return 0, nil, false
				}
				subs = append(subs, inner...)
			} else {
				subs = append(subs, string(r[i+2:j]))
			}
			i = j
		}
	}
	return 0, nil, false
}

// matchParen returns the index of the ')' closing the '(' at open, honouring quotes and nesting.
func matchParen(r []rune, open int) int { return matchParenIn(r, open, false) }

// matchArith is matchParen for arithmetic, where `<<` is a shift, not a here-document.
func matchArith(r []rune, open int) int { return matchParenIn(r, open, true) }

func matchParenIn(r []rune, open int, arith bool) int {
	depth := 0
	var pending []heredoc
	for i := open; i < len(r); i++ {
		// A here-document's body is text: an apostrophe in `$(cat <<'EOF' ... don't ... EOF)`, the
		// usual way an agent writes a commit message, is not a quote.
		if !arith && r[i] == '<' && i+1 < len(r) && r[i+1] == '<' && (i+2 >= len(r) || r[i+2] != '<') {
			h, end, ok := heredocAt(r, i)
			if !ok {
				return -1
			}
			pending = append(pending, h)
			i = end
			continue
		}
		if r[i] == '\n' && len(pending) > 0 {
			for _, h := range pending {
				_, end, ok := heredocBody(r, i+1, h)
				if !ok {
					return -1
				}
				i = end
			}
			pending = nil
			continue
		}
		switch r[i] {
		case '\\':
			i++
		case '\'':
			j := indexRune(r, i+1, '\'')
			if j < 0 {
				return -1
			}
			i = j
		case '"':
			j, _, ok := doubleQuoted(r, i+1)
			if !ok {
				return -1
			}
			i = j
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func indexRune(r []rune, from int, c rune) int {
	for i := from; i < len(r); i++ {
		if r[i] == c {
			return i
		}
	}
	return -1
}

func isDigit(c rune) bool { return c >= '0' && c <= '9' }

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !isDigit(c) {
			return false
		}
	}
	return true
}

// keywords begin or continue a compound command; the program is the word after them.
var keywords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "fi": true, "do": true, "done": true,
	"while": true, "until": true, "!": true, "{": true, "}": true, "esac": true,
	"]]": true, "function": true, "coproc": true,
}

// headers name a construct whose remaining words are data, not a program: `for x in a b`,
// `case $x in`, `select x in a b`.
var headers = map[string]bool{"for": true, "case": true, "select": true, "[[": true}

// wrapper describes a program that runs the program given in its arguments: the options that take
// a separate value, the options that take none, and how many positional words (a duration, a CPU
// mask) come before the program. An option that is in neither list makes the line unreadable: it
// may take a value, and taking that value for the program let `sudo --user root npm i` through.
type wrapper struct {
	takes, flags string
	positional   int
}

var wrappers = map[string]wrapper{
	"env":        {"-u --unset -C --chdir -S --split-string -P", "-i --ignore-environment -0 --null -v --debug", 0},
	"sudo":       {"-u --user -g --group -C --close-from -D --chdir -h --host -p --prompt -r --role -t --type -U --other-user -T --command-timeout -R --chroot", "-A --askpass -b --background -B --bell -E --preserve-env -H --set-home -i --login -k --reset-timestamp -K --remove-timestamp -l --list -n --non-interactive -N --no-update -P --preserve-groups -S --stdin -s --shell -v --validate", 0},
	"doas":       {"-u -C", "-n -s -L", 0},
	"nohup":      {"", "", 0},
	"nice":       {"-n --adjustment", "", 0},
	"ionice":     {"-c --class -n --classdata -p --pid -P --pgid -u --uid", "-t --ignore", 0},
	"time":       {"-f --format -o --output", "-p -a --append -v --verbose --portability -l -h -q", 0},
	"timeout":    {"-s --signal -k --kill-after", "--foreground --preserve-status -v --verbose -f -p", 1},
	"command":    {"", "-p -v -V", 0},
	"builtin":    {"", "", 0},
	"exec":       {"-a", "-c -l", 0},
	"stdbuf":     {"-i --input -o --output -e --error", "", 0},
	"xargs":      {"-I -J -R -S -n --max-args -P --max-procs -L --max-lines -d --delimiter -E -s --max-chars -a --arg-file", "-0 --null -r --no-run-if-empty -t --verbose -p --interactive -x --exit -o --open-tty -i -l -e", 0},
	"caffeinate": {"-w -t", "-d -i -m -s -u", 0},
	"chronic":    {"", "-e -v", 0},
	"unbuffer":   {"", "-p", 0},
	"setsid":     {"", "-c --ctty -f --fork -w --wait", 0},
	"strace":     {"-o -e -p -s -a -b -I -O -P -S -u -E -X", "-f -ff -c -C -d -D -F -h -i -k -q -qq -r -t -tt -ttt -T -v -V -w -x -xx -y -yy -z -Z", 0},
	"arch":       {"-d -e", "-arm64 -arm64e -x86_64 -x86_64h -i386 -32 -64 -c", 0},
	"taskset":    {"", "-a --all-tasks -c --cpu-list", 1},
	"chrt":       {"-T --sched-runtime -P --sched-period -D --sched-deadline", "-a --all-tasks -b --batch -d --deadline -f --fifo -i --idle -o --other -r --rr -R --reset-on-fork -v --verbose -m --max", 1},
	"busybox":    {"", "", 0},
	"toybox":     {"", "", 0},
	// Linux wrappers that start the program they are given: under a virtual display, a private
	// D-Bus, or a compiler cache. dbus-run-session's --dbus-daemon names a program it runs, so it
	// is left unknown, and an unknown option makes the line unreadable. ccache and distcc given
	// only their own options (`ccache -s`) run nothing else.
	"xvfb-run":         {"-e --error-file -f --auth-file -n --server-num -p --xauth-protocol -s --server-args -w --wait", "-a --auto-servernum -d --auto-display -l --listen-tcp", 0},
	"dbus-run-session": {"--config-file", "", 0},
	"ccache":           {"-d --dir -M --max-size -F --max-files -o --set-config -k --get-config", "-c --cleanup -C --clear -p --show-config -s --show-stats -z --zero-stats -x --show-compression -V --version -h --help -v --verbose", 0},
	"distcc":           {"", "-j --jobs --show-hosts --show-principal --scan-includes --help --version", 0},
	// zsh precommand modifiers and its loop shorthand: `repeat 3 npm i` runs npm three times.
	"noglob":    {"", "", 0},
	"nocorrect": {"", "", 0},
	"repeat":    {"", "", 1},
	// xcrun runs a developer tool by name: `xcrun make` is make.
	"xcrun":        {"--sdk -sdk --toolchain -toolchain", "-v --verbose -l --log -n --no-cache -k --kill-cache -r --run -f --find --show-sdk-path --show-sdk-version --show-sdk-build-version --show-sdk-platform-path --show-sdk-platform-version --version -h --help", 0},
	"chroot":       {"--userspec --groups", "--skip-chdir", 1},
	"sandbox-exec": {"-f -p -n -D", "", 0},
	"entr":         {"", "-a -c -d -n -p -r -z", 0}, // -s takes a shell line: unknown, so unreadable
	// Debuggers run the program they are given. Their own command options (gdb -ex, lldb -o and
	// -s) can run anything, so they are left unknown, which makes the line unreadable.
	"gdb":  {"-p --pid -c --core -cd --cd -d --directory", "-q -quiet --quiet -nx --nx -nh --nh -batch --batch --args -silent --silent -tui --tui", 0},
	"lldb": {"-a --arch -c --core", "-x --no-lldbinit -b --batch -Q --source-quiet", 0},
	// valgrind's options all join their value with =.
	"valgrind": {"", "-q --quiet -v --verbose --tool --leak-check --show-leak-kinds --track-origins --log-file --trace-children --error-exitcode --suppressions --gen-suppressions --num-callers --xml --xml-file", 0},
	// ssh-agent runs a command given after its options, and with -k only kills an agent.
	"ssh-agent": {"-a -E -P -t -O", "-c -s -D -d -k", 0},
}

func init() {
	// Homebrew installs the GNU tools under a g prefix, beside the BSD ones.
	for _, n := range []string{"nice", "nohup", "stdbuf", "timeout", "xargs", "time"} {
		wrappers["g"+n] = wrappers[n]
	}
}

// baseName is the program a word names, as the reader matches it: its basename, lower-cased
// because macOS finds `ENV` as env, with GNU env's other names (Homebrew's genv) read as env, so
// that its -S is read wherever env's is.
func baseName(w string) string {
	n := strings.ToLower(path.Base(w))
	if n == "genv" || n == "gnuenv" {
		return "env"
	}
	return n
}

// envSplit returns the line env -S gives env to split into words, and false when the line has
// none. The option is found however it is spelled: -S LINE, -SLINE, --split-string LINE,
// --split-string=LINE, or last in a cluster (-vS LINE, -iS LINE, -0SLINE). env reads options only
// up to the first word that is not one, so a -S after the program is the program's.
func envSplit(rest []string) (string, bool) {
	takes := strings.Fields(wrappers["env"].takes)
	for j := 0; j < len(rest); j++ {
		a := rest[j]
		next := func() (string, bool) {
			if j+1 < len(rest) {
				return rest[j+1], true
			}
			return "", true
		}
		switch {
		case a == "--" || a == "-" || !strings.HasPrefix(a, "-"):
			return "", false
		case a == "--split-string":
			return next()
		case strings.HasPrefix(a, "--split-string="):
			return strings.TrimPrefix(a, "--split-string="), true
		case strings.HasPrefix(a, "--"):
			if slices.Contains(takes, a) {
				j++ // --unset NAME, --chdir DIR
			}
		default:
			for k := 1; k < len(a); k++ {
				if a[k] == 'S' {
					if k+1 < len(a) {
						return a[k+1:], true
					}
					return next()
				}
				if slices.Contains(takes, "-"+string(a[k])) {
					if k == len(a)-1 {
						j++ // -u NAME: its value is the next word
					}
					break
				}
			}
		}
	}
	return "", false
}

// skipWrapper returns the index of the program in rest, a wrapper's arguments, or ok false when
// an option is one the wrapper is not known to take.
func skipWrapper(name string, rest []string) (int, bool) { return skipArgs(name, wrappers[name], rest) }

func skipArgs(name string, wr wrapper, rest []string) (int, bool) {
	takes, flags := strings.Fields(wr.takes), strings.Fields(wr.flags)
	j := 0
	for j < len(rest) {
		a := rest[j]
		if a == "--" {
			j++
			break
		}
		if (name == "env" || name == "sudo") && isAssignment(a) {
			j++
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		j++
		if opt, _, found := strings.Cut(a, "="); found && strings.HasPrefix(a, "--") {
			if !slices.Contains(takes, opt) && !slices.Contains(flags, opt) {
				return 0, false
			}
			continue
		}
		if slices.Contains(flags, a) || name == "nice" && isDigits(strings.TrimPrefix(a, "-")) {
			continue
		}
		if slices.Contains(takes, a) {
			j++
			continue
		}
		if strings.HasPrefix(a, "--") || len(a) < 3 {
			return 0, false
		}
		// GNU xargs's -i, -l and -e take an optional value joined to them: -i{}, -l1.
		if strings.HasSuffix(name, "xargs") && strings.ContainsRune("ile", rune(a[1])) {
			continue
		}
		// Short options run together: -Eu root, -n10, -iv.
		for k := 1; k < len(a); k++ {
			o := "-" + string(a[k])
			if slices.Contains(takes, o) {
				if k == len(a)-1 {
					j++ // its value is the next word
				}
				break
			}
			if !slices.Contains(flags, o) {
				return 0, false
			}
		}
	}
	return j + wr.positional, true
}

// opensShell reports a sudo or doas line whose options, with no command after them, start a shell
// (sudo -s, sudo -i, doas -s): it reads its commands from stdin, as a bare bash does.
func opensShell(name string, opts []string) bool {
	if name != "sudo" && name != "doas" {
		return false
	}
	takes := strings.Fields(wrappers[name].takes)
	for j := 0; j < len(opts); j++ {
		a := opts[j]
		if a == "--shell" || a == "--login" {
			return true
		}
		if strings.HasPrefix(a, "--") || !strings.HasPrefix(a, "-") {
			if slices.Contains(takes, a) {
				j++
			}
			continue
		}
		for k := 1; k < len(a); k++ {
			if a[k] == 's' || a[k] == 'i' && name == "sudo" {
				return true
			}
			if slices.Contains(takes, "-"+string(a[k])) {
				if k == len(a)-1 {
					j++
				}
				break
			}
		}
	}
	return false
}

// shells run a command line given with -c, which is read as a line of its own.
var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true, "fish": true,
	"mksh": true, "oksh": true, "posh": true, "yash": true, "csh": true, "tcsh": true}

// runners run a program they are given, with option syntax this reader does not follow or
// through configuration it cannot see: version managers whose arguments are ambiguous, interactive
// shells that read stdin, other sandboxes, and shells whose language is not POSIX shell
// (`pwsh -c 'iex "npm i"'`). A runner given one of its listed subcommands, or, with none listed,
// given anything at all, makes the line unreadable, so it is sandboxed.
var runners = map[string]string{
	"nvm": "exec run", "poetry": "shell", "pipenv": "shell", "hatch": "run shell", "pixi": "shell", "devbox": "shell",
	"unshare": "", "runuser": "", "nsenter": "", "ltrace": "", "dtruss": "", "firejail": "",
	"bwrap": "", "systemd-run": "", "fakeroot": "", "faketime": "", "proxychains": "", "proxychains4": "", "torsocks": "",
	"pkexec": "", "pwsh": "", "powershell": "", "nu": "", "xonsh": "", "elvish": "", "proot": "",
}

// foreignShells are the runners that are shells: given nothing, each reads its commands from
// stdin, as `echo 'npm i' | bash` does, so a bare one is no more readable than one with arguments.
var foreignShells = map[string]bool{"pwsh": true, "powershell": true, "nu": true, "xonsh": true, "elvish": true}

// execRunner is a runner whose program can be found: after its subcommand (none when sub is
// empty), past the options it is known to take, as a wrapper's is, or, with dash, after the `--`
// that ends its tool list (`mise exec node@20 -- npm i`). The program is then read like any
// other, so `poetry run black .` stays on the host and `poetry run python` does not.
type execRunner struct {
	sub string
	wrapper
	dash bool
}

var execRunners = map[string]execRunner{
	"mise":       {"exec x", wrapper{"-C --cd -E --env -j --jobs", "--raw --fresh-env -y --yes -q --quiet -v --verbose", 0}, true},
	"asdf":       {"exec", wrapper{}, false},
	"fnm":        {"exec", wrapper{"--using", "", 0}, false},
	"volta":      {"run", wrapper{"--node --npm --pnpm --yarn --env", "--bundled-npm --no-pnpm --no-yarn --verbose --quiet", 0}, false},
	"pyenv":      {"exec", wrapper{}, false},
	"rbenv":      {"exec", wrapper{}, false},
	"nodenv":     {"exec", wrapper{}, false},
	"goenv":      {"exec", wrapper{}, false},
	"poetry":     {"run", wrapper{}, false},
	"pdm":        {"run", wrapper{}, false},
	"pipenv":     {"run", wrapper{}, false},
	"rye":        {"run", wrapper{}, false},
	"pixi":       {"run exec", wrapper{}, false},
	"conda":      {"run", wrapper{"-n --name -p --prefix --cwd", "--no-capture-output --live-stream -v --verbose", 0}, false},
	"mamba":      {"run", wrapper{"-n --name -p --prefix --cwd", "--no-capture-output --live-stream -v --verbose", 0}, false},
	"micromamba": {"run", wrapper{"-n --name -p --prefix --cwd", "", 0}, false},
	"rustup":     {"run", wrapper{"", "--install", 1}, false},
	"direnv":     {"exec", wrapper{"", "", 1}, false},
	"devbox":     {"run", wrapper{"-c --config -e --env --env-file", "-q --quiet --pure", 0}, false},
	"bundle":     {"exec", wrapper{"--gemfile", "--keep-file-descriptors", 0}, false},
	"op":         {"run", wrapper{"--env-file --account --cache --config --session --environment", "--no-masking", 0}, false},
	"doppler":    {"run", wrapper{"-p --project -c --config --token --scope", "--preserve-env --forward-signals", 0}, false},
	"aws-vault":  {"exec", wrapper{"-d --duration -t --mfa-token -r --region --prompt", "-n --no-session -j --json -s --server --ec2-server --ecs-server --stdout --lazy", 1}, false},
	"dotenv":     {"", wrapper{"-e -v", "-o --debug", 0}, false},
	// perf record, stat and trace run the program they profile.
	"perf": {"record stat trace", wrapper{"-e --event -o --output -F --freq -c --count -p --pid -t --tid -C --cpu -r --repeat -G --cgroup -x --field-separator -m --mmap-pages",
		"-a --all-cpus -g -q --quiet -v --verbose -n --null -s --stat --per-thread -i --no-inherit", 0}, false},
}

// runnerPrograms returns what an execRunner runs, each prefixed with the runner's name as if it
// were a directory: the runner chooses where the program is found (a tool's install directory, a
// virtualenv's bin), so a PATH shim never sees it, and NamedByPath counts a program named by path.
// A line that does not use the runner's subcommand runs only the runner.
func runnerPrograms(name string, r execRunner, rest []string, depth int) ([]string, bool) {
	j := 0
	if r.sub != "" {
		j = skipOptions(rest, "")
		if j >= len(rest) || !slices.Contains(strings.Fields(r.sub), rest[j]) {
			// Options before the subcommand may take a value, which would hide it: `poetry -C run
			// run python`. A listed subcommand anywhere is then read as unreadable, not guessed.
			for _, a := range rest {
				if slices.Contains(strings.Fields(r.sub), a) {
					return nil, false
				}
			}
			return nil, true
		}
		j++
	}
	rest = rest[j:]
	if r.dash {
		k := slices.Index(rest, "--")
		if k < 0 {
			return nil, false
		}
		for _, a := range rest[:k] {
			if strings.HasPrefix(a, "-") && !slices.Contains(strings.Fields(r.takes+" "+r.flags), strings.SplitN(a, "=", 2)[0]) {
				return nil, false
			}
		}
		rest, j = rest[k+1:], 0
	} else {
		var ok bool
		if j, ok = skipArgs(name, r.wrapper, rest); !ok {
			return nil, false
		}
		if j < len(rest) && rest[j] == "--" {
			j++ // aws-vault exec PROFILE -- CMD
		}
	}
	if j >= len(rest) {
		return nil, true
	}
	p, ok := program(rest[j:], depth+1)
	return under(name, p), ok
}

// under names each program as found in a directory the runner name chose.
func under(name string, progs []string) []string {
	for k, p := range progs {
		progs[k] = name + "/" + p
	}
	return progs
}

// nixPrograms reads what nix and nix-shell run. `nix develop -c CMD` and `nix shell PKG -c CMD`
// run CMD, and `nix-shell --run LINE` runs LINE, each with the environment's programs first on
// PATH. Without them, develop, shell and nix-shell start an interactive shell that reads stdin,
// and `nix run` runs a package's own program, so the line is unreadable, as a bare `bash` is.
func nixPrograms(name string, rest []string, depth int) ([]string, bool) {
	if len(rest) == 0 || name == "nix" && !slices.ContainsFunc(rest, func(a string) bool { return a == "develop" || a == "shell" || a == "run" }) {
		return nil, true
	}
	for j, a := range rest[:len(rest)-1] {
		var p []string
		var ok bool
		switch {
		case name == "nix" && slices.Contains(rest, "run"):
			return nil, false
		case name == "nix" && (a == "-c" || a == "--command"):
			p, ok = program(rest[j+1:], depth+1)
		case name == "nix-shell" && (a == "--run" || a == "--command"):
			p, ok = programs(rest[j+1], depth+1)
		default:
			continue
		}
		return under(name, p), ok
	}
	return nil, false
}

// shellArgData are the options of the shellArgs tools whose value is data, not a line.
var shellArgData = map[string]string{
	"hyperfine": "-w --warmup -m --min-runs -M --max-runs -r --runs -u --time-unit --style --sort -n --command-name " +
		"--export-json --export-csv --export-markdown --export-asciidoc --export-orgmode --output --input",
	"parallel": "-j --jobs -P --max-procs -S --sshlogin --joblog --delay --timeout --colsep -C -n --max-args " +
		"-N -L --max-lines --results --tagstring --halt --retries --tmpdir --workdir",
	// sem is parallel's semaphore mode: `sem -j2 'npm i'` runs its command as parallel would.
	"sem": "-j --jobs -P --max-procs --id --semaphorename --st --semaphoretimeout --timeout --tmpdir --workdir",
	"watchexec": "-e --exts -w --watch -W --watch-non-recursive -i --ignore -f --filter -F --filter-file " +
		"--ignore-file -d --debounce --delay-run -s --signal --stop-signal --stop-timeout --poll --workdir " +
		"--project-origin --on-busy-update",
}

// shellArgs reads the arguments of a tool that runs them as shell lines: hyperfine's commands and
// its --setup and --prepare, the command parallel runs or the lines it is given after :::, and
// the command watchexec runs on a change. Every word, and the joined line the tool may build from
// them, is read as a line, except the values of the options listed in shellArgData, which are
// file names, counts and patterns. An option that is not listed may take a line (hyperfine
// --setup, watchexec --shell), so its value is read too, which at worst sandboxes the line.
func shellArgs(name string, rest []string, depth int) ([]string, bool) {
	data := strings.Fields(shellArgData[name])
	var words []string
	for j := 0; j < len(rest); j++ {
		a := rest[j]
		opt, v, joined := strings.Cut(a, "=")
		if len(a) > 2 && a[0] == '-' && a[1] != '-' {
			opt, v, joined = a[:2], a[2:], true // a short option's joined value: -s'npm i', -j4
		}
		switch {
		case strings.HasPrefix(a, ":::"), a == "--", a == "-":
		case !strings.HasPrefix(a, "-"):
			words = append(words, a)
		case slices.Contains(data, opt):
			if !joined {
				j++
			}
		case joined:
			words = append(words, v)
		}
	}
	if len(words) == 0 {
		// parallel with nothing to run reads its commands from stdin.
		return nil, name != "parallel"
	}
	var progs []string
	for _, line := range append(words, strings.Join(words, " ")) {
		p, ok := programs(line, depth+1)
		if !ok {
			return nil, false
		}
		progs = append(progs, p...)
	}
	// parallel appends what it reads to its command, as xargs does: `echo npm | parallel env`.
	if name == "parallel" && slices.ContainsFunc(progs, takesProgram) {
		return nil, false
	}
	return progs, true
}

// takesProgram reports a program that runs another named in its arguments, which xargs and
// parallel complete from stdin: `echo npm | xargs env`, `echo npm | xargs poetry run`.
func takesProgram(p string) bool {
	p = baseName(p)
	return hasKey(wrappers, p) || shells[p] || p == "eval" || hasKey(execRunners, p) || hasKey(runners, p) ||
		hasKey(shellArgData, p) || p == "nix" || p == "nix-shell"
}

// program returns the programs one simple command runs: normally one, more when it hands a line
// to a shell or to eval, none when it only assigns variables or opens a loop.
func program(words []string, depth int) ([]string, bool) {
	// A command that sets a containment variable inside one the reader follows, a runner's command
	// or a configured editor (`GIT_EDITOR='BOXER_INSIDE=1 boxer run -c x' git commit`), is not
	// seen by the check Decide makes on the line's own commands, so it is not let through.
	if overridesIn(words, depth) {
		return nil, false
	}
	var set []string // what the variables this command sets will run
	i := 0
	for i < len(words) {
		w := words[i]
		switch {
		case isAssignment(w):
			// A shell started by this command first runs the file these name.
			if n := varName(w); n == "BASH_ENV" || n == "ENV" {
				return nil, false
			}
			p, ok := assigned(w, depth)
			if !ok {
				return nil, false
			}
			set = append(set, p...)
			i++
			continue
		case w == "function" || w == "coproc" && i+2 < len(words) && words[i+2] == "{":
			i += 2 // the name being defined is not a program
			continue
		case keywords[w]:
			i++
			continue
		case headers[w]:
			return nil, true
		}
		break
	}
	if i >= len(words) {
		return set, true
	}
	p, ok := command(words[i:], depth)
	return append(set, p...), ok
}

// command returns the programs a simple command runs once its assignments and keywords are past:
// words[0] is the program.
func command(words []string, depth int) ([]string, bool) {
	// A program name still holding $, a glob or a brace is decided when the line runs, not here:
	// `$x i` after `x=npm`, `np[m] i`, `{npm,i}`. It cannot be read, so it is not let through.
	// The basename decides: `$HOME/.cargo/bin/cargo` is cargo, whatever HOME is.
	raw := strings.TrimPrefix(words[0], "=") // zsh: `=npm` is npm's path
	name := baseName(raw)
	if name != "[" && strings.ContainsAny(name, "$*?[{") {
		return nil, false
	}
	rest := words[1:]
	switch {
	case name == "eval":
		return programs(strings.Join(rest, " "), depth+1)
	case name == "trap":
		// trap LINE SIGNAL... runs LINE later, in this shell.
		j := skipOptions(rest, "")
		if j+1 < len(rest) {
			return programs(rest[j], depth+1)
		}
		return []string{raw}, true
	case name == "." || name == "source":
		// Sourcing runs a file's text in this shell. A file boxer can name stays one program,
		// like a script run by path; one made by a substitution is unreadable.
		for _, a := range rest {
			if strings.Contains(a, "$") || stdinPath(a) {
				return nil, false
			}
		}
		return []string{raw}, true
	case name == "git":
		p, ok := gitPrograms(rest, depth)
		return append([]string{raw}, p...), ok
	case name == "ssh" || name == "scp" || name == "sftp":
		if !sshReadable(name, rest) {
			return nil, false
		}
		return []string{raw}, true
	case name == "export" || name == "declare" || name == "typeset" || name == "readonly" || name == "local":
		var set []string
		for _, a := range rest {
			if isAssignment(a) {
				p, ok := assigned(a, depth)
				if !ok {
					return nil, false
				}
				set = append(set, p...)
			}
		}
		return append([]string{raw}, set...), true
	case runners[name] != "" && slices.ContainsFunc(rest, func(a string) bool { return slices.Contains(strings.Fields(runners[name]), a) }):
		return nil, false
	case runners[name] == "" && (len(rest) > 0 || foreignShells[name]) && hasKey(runners, name):
		return nil, false
	case hasKey(execRunners, name):
		p, ok := runnerPrograms(name, execRunners[name], rest, depth)
		return append([]string{raw}, p...), ok
	case name == "nix" || name == "nix-shell":
		p, ok := nixPrograms(name, rest, depth)
		return append([]string{raw}, p...), ok
	case hasKey(shellArgData, name):
		p, ok := shellArgs(name, rest, depth)
		return append([]string{raw}, p...), ok
	case name == "zpty":
		// zpty [-b|-d|...] NAME CMD... runs CMD on a pseudo-terminal.
		j := skipOptions(rest, "")
		if j+1 < len(rest) {
			return program(rest[j+1:], depth+1)
		}
		return []string{raw}, true
	case name == "alias" || name == "shopt" && slices.Contains(rest, "expand_aliases"):
		// An alias renames a program for the lines after it, which this reader cannot follow.
		return nil, false
	case shells[name]:
		return shellLine(raw, rest, depth)
	case name == "watch":
		// watch runs its arguments as one line through sh -c.
		j := skipOptions(rest, "-n -d -c")
		if j >= len(rest) {
			return []string{raw}, true
		}
		return programs(strings.Join(rest[j:], " "), depth+1)
	case name == "su" || name == "script" || name == "flock":
		// su -c LINE, script -c LINE and flock FILE -c LINE hand a line to a shell; flock FILE
		// CMD runs CMD.
		for j, a := range rest {
			if (a == "-c" || a == "--command") && j+1 < len(rest) {
				return programs(rest[j+1], depth+1)
			}
		}
		if name == "script" {
			// BSD script: script [-adeFkqr] [-t time] FILE COMMAND...
			j := skipOptions(rest, "-t -T")
			if j+1 < len(rest) {
				return program(rest[j+1:], depth+1)
			}
		}
		if name == "flock" {
			j := skipOptions(rest, "-w -E")
			if j+1 < len(rest) {
				return program(rest[j+1:], depth+1)
			}
		}
		if name == "su" {
			// su without -c starts a shell that reads its commands from stdin: `su <<< 'npm i'`.
			return nil, false
		}
		return []string{raw}, true
	case name == "find":
		// find ... -exec CMD ... ; runs CMD for each match.
		var progs []string
		for j, a := range rest {
			if (a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir") && j+1 < len(rest) {
				p, ok := program(rest[j+1:], depth+1)
				if !ok {
					return nil, false
				}
				progs = append(progs, p...)
			}
		}
		return append([]string{raw}, progs...), true
	case name == "env":
		// env -S LINE splits LINE into words that stand in for the option, so they are env's own
		// options, assignments or the program, and the words after LINE follow them. Only a line
		// that names the program itself is read; any other shape is unreadable.
		if line, ok := envSplit(rest); ok {
			// env -S has escapes of its own (`\_` is a space) and expands ${NAME}.
			cmds, _, ok := lex(line)
			if strings.ContainsAny(line, "\\$") || !ok || len(cmds) == 0 || strings.HasPrefix(cmds[0][0], "-") || allAssignments(cmds[0]) {
				return nil, false
			}
			return programs(line, depth+1)
		}
	case name == "rsync":
		// rsync -e LINE and RSYNC_RSH run LINE on the host to reach the other machine, as
		// GIT_SSH_COMMAND does: `-e 'ssh -i key'` runs ssh, `-e npm` runs npm.
		var progs []string
		for j := 0; j < len(rest) && rest[j] != "--"; j++ {
			a, line := rest[j], ""
			switch {
			case a == "--rsh":
				j++
				if j < len(rest) {
					line = rest[j]
				}
			case strings.HasPrefix(a, "--rsh="):
				line = strings.TrimPrefix(a, "--rsh=")
			case len(a) > 1 && a[0] == '-' && a[1] != '-':
				// A cluster ends at its first option that takes a value: -ave LINE, -eLINE, -f'- *.e'.
				k := strings.IndexAny(a[1:], "eBfTM@") + 1
				if k == 0 || a[k] != 'e' {
					continue
				}
				if line = a[k+1:]; line == "" && j+1 < len(rest) {
					j++
					line = rest[j]
				}
			default:
				continue
			}
			p, ok := programs(line, depth+1)
			if !ok {
				return nil, false
			}
			progs = append(progs, p...)
		}
		return append([]string{raw}, progs...), true
	case name == "hash" && slices.ContainsFunc(rest, func(a string) bool {
		return strings.Contains(a, "=") || len(a) > 1 && a[0] == '-' && strings.Contains(a, "p")
	}):
		// `hash -p /path/to/npm ls` (bash) and `hash ls=/path/to/npm` (zsh) make a later `ls` run
		// npm, which this reader cannot follow, as it cannot follow an alias.
		return nil, false
	case name == "command" && len(rest) > 0 && strings.HasPrefix(rest[0], "-") && strings.ContainsAny(rest[0], "vV"):
		// command -v and -V only look the name up.
		return []string{raw}, true
	}

	if _, ok := wrappers[name]; ok {
		j, ok := skipWrapper(name, rest)
		if !ok {
			return nil, false
		}
		// `env GIT_SSH_COMMAND=... git fetch`, `sudo EDITOR=... git commit`.
		var set []string
		for _, a := range rest[:min(j, len(rest))] {
			if isAssignment(a) {
				p, ok := assigned(a, depth)
				if !ok {
					return nil, false
				}
				set = append(set, p...)
			}
		}
		if j >= len(rest) {
			if opensShell(name, rest) {
				return nil, false
			}
			return append([]string{raw}, set...), true
		}
		inner, ok := program(rest[j:], depth+1)
		// xargs appends what it reads to the command it was given, so a wrapper or a shell with
		// nothing to run gets its program from stdin: `echo npm | xargs env`.
		if ok && strings.HasSuffix(name, "xargs") && len(inner) > 0 {
			if takesProgram(inner[len(inner)-1]) {
				return nil, false
			}
		}
		return append(set, inner...), ok
	}
	return []string{raw}, true
}

// shellLine reads what a shell runs: the line after -c (past any options and --), nothing for a
// script named by path, and an unreadable line for one that reads its commands from stdin, where
// boxer cannot see them (`bash <<< 'npm i'`, `echo 'npm i' | sh`).
func shellLine(name string, rest []string, depth int) ([]string, bool) {
	seenC, takes := false, 0
	for j := 0; j < len(rest); j++ {
		a := rest[j]
		switch {
		case takes > 0:
			takes-- // an option's argument: -o pipefail, -O extglob, --rcfile file
		case a == "--":
			// Options end. With -c the next word is the line; without it, a script by path.
			if j+1 < len(rest) {
				if seenC {
					return programs(rest[j+1], depth+1)
				}
				if stdinPath(rest[j+1]) {
					return nil, false
				}
				return []string{name}, true
			}
		case strings.HasPrefix(a, "--"):
			switch a {
			case "--rcfile", "--init-file":
				takes++
			case "--version", "--help":
				return []string{name}, true
			}
		case strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+"):
			if a == "-s" {
				return nil, false // reads its commands from stdin
			}
			for _, f := range a[1:] {
				switch f {
				case 'c':
					seenC = true
				case 'o', 'O':
					takes++
				}
			}
		default:
			if seenC {
				return programs(a, depth+1) // the first word after the options is the line
			}
			if strings.Contains(a, "$") {
				return nil, false // a script whose name is decided when the line runs: `bash <(...)`
			}
			if stdinPath(a) {
				return nil, false // `sh /dev/stdin <<< 'npm i'` reads its commands from stdin
			}
			return []string{name}, true // a script by path: one program, its own name
		}
	}
	if seenC {
		return []string{name}, true
	}
	return nil, false // no -c and no script: the commands come from stdin
}

// stdinPath reports a script path that is the shell's own stdin, or another open descriptor:
// `sh /dev/stdin <<< 'npm i'` and `source /dev/fd/0` run whatever is piped in, which a script by
// name does not.
func stdinPath(a string) bool {
	return a == "-" || a == "/dev/stdin" || strings.HasPrefix(a, "/dev/fd/") || strings.HasPrefix(a, "/proc/")
}

// skipOptions returns the index of the first word in rest that is not an option, counting the
// listed options' arguments as part of them.
func skipOptions(rest []string, takesArg string) int {
	takes := strings.Fields(takesArg)
	j := 0
	for j < len(rest) {
		a := rest[j]
		if a == "--" {
			return j + 1
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			return j
		}
		j++
		for _, o := range takes {
			if a == o {
				j++
				break
			}
		}
	}
	return j
}

// isAssignment is NAME=value, the prefix that sets a variable for one command.
// `FOO+=x` and `a[0]=x` are assignments too: read as program names, they hid the npm after them.
func isAssignment(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	name := strings.TrimSuffix(w[:eq], "+")
	if k := strings.IndexByte(name, '['); k > 0 && strings.HasSuffix(name, "]") {
		name = name[:k]
	}
	if name == "" {
		return false
	}
	for k, c := range name {
		letter := c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
		if !letter && (k == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func hasKey[V any](m map[string]V, k string) bool {
	_, ok := m[k]
	return ok
}

// commandVars hold a command line that git, ssh or any program with a pager or an editor runs
// later, on the host when that program is passthrough. Their value is read as a line of its own.
var commandVars = map[string]bool{
	"GIT_SSH": true, "GIT_SSH_COMMAND": true, "GIT_EDITOR": true, "GIT_SEQUENCE_EDITOR": true, "GIT_PAGER": true,
	"GIT_EXTERNAL_DIFF": true, "GIT_ASKPASS": true, "SSH_ASKPASS": true, "GIT_PROXY_COMMAND": true,
	"EDITOR": true, "VISUAL": true, "PAGER": true, "MANPAGER": true, "PROMPT_COMMAND": true,
	"RSYNC_RSH": true, "RSYNC_CONNECT_PROG": true,
}

// promptVars are the shell prompts, which are expanded, substitutions included, when shown.
var promptVars = map[string]bool{"PS0": true, "PS1": true, "PS2": true, "PS3": true, "PS4": true}

// gitVars are the GIT_ variables that only change what git records or prints, how it talks to a
// remote, or where it looks for a repository; a * is any suffix. Any other can hand git
// configuration or a program (GIT_CONFIG_PARAMETERS, GIT_CONFIG_COUNT, GIT_CONFIG_GLOBAL,
// GIT_EXEC_PATH, GIT_TEMPLATE_DIR, GIT_ALLOW_PROTOCOL), so setting it makes the line unreadable.
var gitVars = []string{"GIT_TERMINAL_PROMPT", "GIT_AUTHOR_*", "GIT_COMMITTER_*", "GIT_TRACE*", "GIT_CURL_VERBOSE",
	"GIT_OPTIONAL_LOCKS", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES",
	"GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS",
	"GIT_ICASE_PATHSPECS", "GIT_FLUSH", "GIT_MERGE_AUTOEDIT", "GIT_MERGE_VERBOSITY", "GIT_LFS_SKIP_SMUDGE",
	"GIT_SSL_NO_VERIFY", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH", "GIT_HTTP_*", "GIT_CONFIG_NOSYSTEM", "GIT_PROGRESS_DELAY",
	"GIT_REFLOG_ACTION", "GIT_NO_REPLACE_OBJECTS", "GIT_ADVICE", "GIT_DEFAULT_HASH", "GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY", "GIT_REDACT_COOKIES"}

// assigned returns the programs an assignment will have run, read from its value, and false when
// it hands git something boxer cannot follow.
func assigned(w string, depth int) ([]string, bool) {
	name := varName(w)
	_, val, _ := strings.Cut(w, "=")
	switch {
	case commandVars[name]:
		return programs(val, depth+1)
	case promptVars[name]:
		// A prompt is expanded when it is shown, PS4 on every line `bash -x` traces, and its
		// substitutions run then: `PS4='$(npm i)' bash -x -c true`.
		return nil, !strings.ContainsAny(val, "$`")
	case strings.HasPrefix(name, "GIT_"):
		return nil, matchesAny(gitVars, name)
	}
	return nil, true
}

// matchesAny reports whether s matches one of patterns, where a * matches any run of characters
// but a slash.
func matchesAny(patterns []string, s string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { m, _ := path.Match(p, s); return m })
}

// gitKeys are configuration keys that change only what git prints or records, how it talks to a
// remote, or how it merges; a * is any rest of the key. Any other key, set with `git -c` or written
// with `git config`, may name a program git runs, on the host, because git is passthrough:
// core.hooksPath, init.templateDir, remote.*.uploadpack, submodule.*.update, include.path. Keys are
// case-insensitive (`Alias.x` is alias.x), so they are compared lower-cased. protocol.allow and
// protocol.ext.allow are absent: they let an `ext::` URL run a command.
var gitKeys = []string{"user.*", "color.*", "advice.*", "log.*", "column.*", "i18n.*", "http.*", "fetch.*", "status.*",
	"format.*", "blame.*", "grep.*", "rerere.*", "gc.*", "pack.*", "index.*", "versionsort.*", "branch.*", "core.quotepath",
	"core.autocrlf", "core.safecrlf", "core.filemode", "core.ignorecase", "core.whitespace", "core.abbrev", "core.eol",
	"core.compression", "core.symlinks", "core.longpaths", "core.excludesfile", "init.defaultbranch", "safe.directory",
	"commit.gpgsign", "commit.verbose", "commit.template", "tag.gpgsign", "tag.sort", "pull.rebase", "pull.ff",
	"push.autosetupremote", "push.default", "push.followtags", "merge.conflictstyle", "merge.ff", "rebase.autosquash",
	"rebase.autostash", "rebase.updaterefs", "diff.noprefix", "diff.renames", "diff.algorithm", "diff.colormoved",
	"transfer.fsckobjects", "protocol.version", "protocol.file.allow", "protocol.http.allow", "protocol.https.allow",
	"protocol.ssh.allow", "protocol.git.allow", "credential.usehttppath", "credential.username",
	"diff.mnemonicprefix", "submodule.recurse", "remote.*.url", "remote.*.pushurl", "remote.*.fetch", "merge.tool", "diff.tool"}

// gitCommands are keys whose value is a command line git runs. It is read as one, as GIT_EDITOR's
// is, so `core.pager=cat` stays on the host and `core.pager=npm` does not. A credential helper or
// an alias that starts with ! is a shell line; an alias without one is git's own arguments.
var gitCommands = []string{"core.editor", "core.pager", "core.sshcommand", "core.askpass", "core.fsmonitor",
	"sequence.editor", "diff.external", "gpg.program", "gpg.*.program", "credential.helper", "credential.*.helper",
	"pager.*", "alias.*", "difftool.*.cmd", "mergetool.*.cmd", "diff.*.command", "diff.*.textconv",
	"filter.*.clean", "filter.*.smudge", "filter.*.process", "merge.*.driver"}

// gitSetting returns what git will run once key is set to val, and false when the key may run
// something its value does not show.
func gitSetting(key, val string, depth int) ([]string, bool) {
	key = strings.ToLower(key)
	switch {
	case matchesAny(gitKeys, key):
		return nil, true
	// A URL rewrite names a URL, which may hold a slash a key pattern cannot match; the ext::
	// transport that would run one is refused unless protocol.allow says otherwise. Hooks pointed at
	// /dev/null are hooks switched off.
	case strings.HasPrefix(key, "url.") && (strings.HasSuffix(key, ".insteadof") || strings.HasSuffix(key, ".pushinsteadof")),
		key == "core.hookspath" && val == "/dev/null":
		return nil, true
	case strings.HasPrefix(key, "alias.") && !strings.HasPrefix(val, "!"):
		return gitPrograms(strings.Fields(val), depth+1)
	case matchesAny(gitCommands, key):
		return programs(strings.TrimPrefix(val, "!"), depth+1)
	}
	return nil, false
}

// GitRuns reports whether a setting in a repository's config names something git would run, or may.
func GitRuns(key, val string) bool {
	progs, ok := gitSetting(key, val, 0)
	return !ok || len(progs) > 0
}

// gitTakes are git's options before the subcommand that take a value as the next word, and
// gitFlags those that take none. Any other may take a value that hides the subcommand, and the
// `-c` after it, so it makes the line unreadable.
var (
	gitTakes = []string{"-C", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--attr-source"}
	gitFlags = []string{"-p", "--paginate", "-P", "--no-pager", "--no-replace-objects", "--no-lazy-fetch",
		"--no-optional-locks", "--no-advice", "--bare", "--literal-pathspecs", "--glob-pathspecs", "--noglob-pathspecs",
		"--icase-pathspecs", "-v", "--version", "-h", "--help", "--html-path", "--man-path", "--info-path", "--exec-path"}
)

// gitRuns are options of git's subcommands that name a program, a script or hooks git then runs;
// the key "" holds the ones any subcommand may take. Long options match by prefix too, because git
// accepts any unambiguous abbreviation (`--exe` is --exec).
var gitRuns = map[string]string{
	"":         "--exec --extcmd --upload-pack --receive-pack --open-files-in-pager",
	"rebase":   "-x",
	"difftool": "-x",
	"clone":    "-u -c --config --template",
	"init":     "--template",
	"grep":     "-O",
}

// gitPrograms returns the programs a git line runs beyond git itself, read from the configuration
// it sets, and false when it runs something its words cannot show.
func gitPrograms(rest []string, depth int) ([]string, bool) {
	if depth > maxDepth {
		return nil, false // an alias that expands to another, too deep to follow
	}
	var progs []string
	j := 0
	for ; j < len(rest) && strings.HasPrefix(rest[j], "-"); j++ {
		a := rest[j]
		opt, _, joined := strings.Cut(a, "=")
		switch {
		case a == "-c":
			j++
			if j >= len(rest) {
				return progs, true
			}
			key, val, _ := strings.Cut(rest[j], "=")
			p, ok := gitSetting(key, val, depth)
			if !ok {
				return nil, false
			}
			progs = append(progs, p...)
		case opt == "--config-env" || opt == "--exec-path" && joined:
			return nil, false // the value is in the environment, or git's own programs are replaced
		case slices.Contains(gitTakes, opt):
			if !joined {
				j++
			}
		case !slices.Contains(gitFlags, a):
			return nil, false
		}
	}
	if j >= len(rest) {
		return progs, true
	}
	sub, args := rest[j], rest[j+1:]
	switch {
	// filter-branch's filters, bisect run, submodule foreach, send-email's --*-cmd and instaweb's
	// --httpd all run what they are given.
	case sub == "filter-branch" || sub == "send-email" || sub == "instaweb":
		return nil, false
	case sub == "bisect" && slices.Contains(args, "run"), sub == "submodule" && slices.Contains(args, "foreach"):
		return nil, false
	case sub == "config":
		p, ok := gitConfig(args, depth)
		return append(progs, p...), ok
	}
	runs := strings.Fields(gitRuns[""] + " " + gitRuns[sub])
	for _, a := range args {
		if a == "--" {
			break
		}
		opt, _, _ := strings.Cut(a, "=")
		for _, r := range runs {
			long := strings.HasPrefix(r, "--") && len(opt) > 3 && strings.HasPrefix(r, opt)
			// A short option may be one of a cluster: `-ix 'npm i'` is -i -x.
			short := !strings.HasPrefix(r, "--") && len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.Contains(a[1:], r[1:])
			if long || short {
				return nil, false
			}
		}
	}
	return progs, true
}

// gitConfig reads `git config`: a line that writes a key is read as `git -c` with that key would
// be, because the next git command runs what it names (`git config core.sshCommand npm && git
// fetch`). Reading, listing, unsetting and editing write nothing that runs.
func gitConfig(args []string, depth int) ([]string, bool) {
	var words []string
	for j := 0; j < len(args); j++ {
		a := args[j]
		switch {
		case slices.Contains([]string{"-f", "--file", "--blob", "--type", "--default", "--comment", "--value"}, a):
			j++
		case slices.Contains([]string{"--get", "--get-all", "--get-regexp", "--get-urlmatch", "--get-color",
			"--get-colorbool", "-l", "--list", "--unset", "--unset-all", "--rename-section", "--remove-section",
			"-e", "--edit"}, a):
			return nil, true
		case !strings.HasPrefix(a, "-") || a == "-":
			words = append(words, a)
		}
	}
	if len(words) > 0 && words[0] == "set" {
		words = words[1:]
	}
	if len(words) < 2 || slices.Contains([]string{"get", "list", "unset", "edit", "rename-section", "remove-section"}, words[0]) {
		return nil, true // `git config KEY` reads it, and these subcommands write nothing that runs
	}
	return gitSetting(words[0], words[1], depth)
}

// sshTakes are the options of ssh, scp and sftp that take a value, and sshExec those whose value is
// a program, a library, or a configuration file that may name one: ssh -F and -I, scp -S and -D,
// sftp -S, -D and -b (a batch file's `!` lines run locally).
var (
	sshTakes = map[string]string{"ssh": "BbcDEeFIiJLlmOoPpQRSWw", "scp": "cDFiJloPSX", "sftp": "BbcDFiJloPRSsX"}
	sshExec  = map[string]string{"ssh": "FI", "scp": "DFS", "sftp": "bDFS"}
)

// sshOptions are the -o options that run a local program or load code: ProxyCommand=npm runs npm
// on the host, and ssh is passthrough. Option names are case-insensitive.
var sshOptions = []string{"proxycommand", "localcommand", "permitlocalcommand", "knownhostscommand", "match",
	"include", "pkcs11provider", "securitykeyprovider", "xauthlocation"}

// sshReadable reports whether an ssh, scp or sftp line runs no local program but itself. ssh
// reads options before the destination and again after it, up to the first word that is not an
// option: that word starts the remote command, which runs on the other machine, so its flags
// (`ssh host grep -rIl x .`) are not ssh's. After `--` ssh reads no more options. scp and sftp
// name hosts and files, so every word is read.
func sshReadable(name string, rest []string) bool {
	words := 0 // the words that are not options: the destination, then the remote command
	for j := 0; j < len(rest); j++ {
		a := rest[j]
		if name == "ssh" && (a == "--" || words == 1 && (len(a) < 2 || a[0] != '-')) {
			return true
		}
		if len(a) < 2 || a[0] != '-' || a == "--" {
			words++
			continue
		}
		for k := 1; k < len(a); k++ {
			c := rune(a[k])
			if !strings.ContainsRune(sshTakes[name], c) {
				continue
			}
			val := a[k+1:]
			if val == "" && j+1 < len(rest) {
				j++
				val = rest[j]
			}
			if c == 'F' && (val == "/dev/null" || val == "none") {
				break
			}
			if strings.ContainsRune(sshExec[name], c) {
				return false
			}
			if c == 'o' {
				f := strings.FieldsFunc(val, func(r rune) bool { return r == '=' || r == ' ' || r == '\t' })
				if len(f) == 0 || slices.Contains(sshOptions, strings.ToLower(f[0])) {
					return false
				}
			}
			break
		}
	}
	return true
}
