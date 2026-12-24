package decide

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func star(cmd string) Input {
	return with(cmd, func(i *Input) {
		i.Intercept = []string{"*"}
		i.Checkout = func(d string) bool { return !strings.HasPrefix(d, "/") || strings.HasPrefix(d, "/repo") }
	})
}

func listed(cmd string) Input {
	in := star(cmd)
	in.Intercept = defaults.Intercept
	return in
}

func TestDivide(t *testing.T) {
	for _, c := range []struct{ line, want string }{
		{"npm test && git add -A && git commit -m 'a b'", "boxer run -c 'npm test' && git add -A && git commit -m 'a b'"},
		{"npm ci && npm test && git push 2>&1 | tail -3", "boxer run -c 'npm ci && npm test' && git push 2>&1 | tail -3"},
		{"git pull && npm ci; npm test", "git pull && boxer run -c 'npm ci'; boxer run -c 'npm test'"},
		// The host's `a || b` group is not joined to the sandbox's.
		{"git diff --quiet || npm run fmt && npm test", "git diff --quiet || boxer run -c 'npm run fmt' && boxer run -c 'npm test'"},
		{"cd /repo/app && npm test", "cd /repo/app && boxer run -c 'npm test'"},
		{"cd app && npm i && cd ../api && npm i && git add .", "cd app && boxer run -c 'npm i' && cd ../api && boxer run -c 'npm i' && git add ."},
		{"set -e; npm test; git push", "set -e; boxer run -c 'set -e\nnpm test'; git push"},
		{"export CI=1 && npm test && git push", "export CI=1 && boxer run -c 'export CI=1\nnpm test' && git push"},
		{"git log --oneline | npm run changelog", "git log --oneline | boxer run -c 'npm run changelog'"},
		{"sh -c 'npm test && git push'", "sh -c 'boxer run -c '\\''npm test'\\'' && git push'"},
		{"npm test\ngit status\n", "boxer run -c 'npm test'\ngit status"},
		{"npm test; echo \"exit $?\"; git status", "boxer run -c 'npm test; echo \"exit $?\"'; git status"},
		{"npm test && git commit -m \"$(cat <<'EOF'\na & b; c\nEOF\n)\"", "boxer run -c 'npm test' && git commit -m \"$(cat <<'EOF'\na & b; c\nEOF\n)\""},
		{"for f in a b; do npm run $f; done; git add .", "boxer run -c 'for f in a b; do npm run $f; done'; git add ."},
	} {
		for _, in := range []Input{listed(c.line), star(c.line)} {
			if d := Decide(in); d.Action != Rewrite || d.Command != c.want {
				t.Errorf("%q\n got %+v\nwant %q", c.line, d, c.want)
			} else if d.Host != strings.Contains(c.want, "git ") {
				t.Errorf("%q: Host = %v", c.line, d.Host)
			}
		}
	}
	// intercept = ["*"] sends everything but passthrough and the shell's own builtins.
	for line, want := range map[string]string{
		"ls && git status":                  "boxer run -c 'ls' && git status",
		"git diff | head -20":               "",
		"git status && echo done":           "",
		"cd app":                            "",
		"export A=1":                        "",
		"echo hi":                           "boxer run -c 'echo hi'",
		"git diff > a.patch && cat a.patch": "git diff > a.patch && boxer run -c 'cat a.patch'",
		"cd /tmp && curl x":                 "boxer run -c 'cd /tmp && curl x'",
	} {
		d := Decide(star(line))
		if want == "" && d.Action != Allow || want != "" && d.Command != want {
			t.Errorf("%q: got %+v, want %q", line, d, want)
		}
	}
}

// A line that needs both sides at once is refused when a part of it needs this machine's logins, and
// goes to the sandbox whole when that part is only git's local work.
func TestLinesThatCannotBeDivided(t *testing.T) {
	for line, want := range map[string]Action{
		"for f in a b; do npm test && git push; done":     Block,
		"if npm test; then gh pr create; fi":              Block,
		"V=$(node -p 1); git push origin v$V":             Block,
		"cd /tmp && npm i && git push":                    Block,
		"if npm test; then git commit -m x; fi":           Rewrite,
		"for f in a b; do npm run $f && git add $f; done": Rewrite,
		"sh -c \"npm test && git push\"":                  Block, // what is in double quotes may not be what runs
		"bash -c 'if npm test; then git push; fi'":        Block,
		"eval 'npm test; git push'":                       Block,
		"npm run dev & git push; wait $!":                 Block, // a job of one side is not the other's to wait for
		"V=$(git rev-parse HEAD); npm run x $V; git push": Block,
		"npm test) && git push":                           Block,
	} {
		d := Decide(listed(line))
		if d.Action != want {
			t.Errorf("%q: %+v", line, d)
		}
		if d.Action == Rewrite && d.Command != "boxer run -c "+quoteSingle(line) {
			t.Errorf("%q was divided: %q", line, d.Command)
		}
	}
	if d := Decide(listed("if npm test; then git push && gh pr create; fi")); !strings.Contains(d.Reason, "git push, gh") {
		t.Errorf("the refusal does not name what needs the host: %q", d.Reason)
	}
}

// Whatever a line does, the divided line does too: the same programs in the same directories, in the
// same order, with the same output and status. Both run under bash, with `boxer run -c` standing in
// as a shell of its own that keeps nothing.
func TestADividedLineMeansWhatItDid(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	bin, work := filepath.Join(dir, "bin"), filepath.Join(dir, "work")
	for _, d := range []string{bin, filepath.Join(work, "a", "b")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// `npm 3 x` prints its words, directory and settings, and exits 3.
	fake := "#!/bin/sh\necho \"$(basename \"$0\") $* in $(basename \"$PWD\") E=$E\"\nexit \"${1:-0}\"\n"
	files := map[string]string{"npm": fake, "git": fake,
		"boxer": "#!/bin/sh\n[ \"$1 $2\" = 'run -c' ] || exit 99\nshift 2\nexec sh -c \"$1\"\n"}
	for n, s := range files {
		if err := os.WriteFile(filepath.Join(bin, n), []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(line string) string {
		cmd := exec.Command(bash, "-c", line+"\n")
		cmd.Dir = work
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + dir}
		b, err := cmd.Output()
		return fmt.Sprintf("%s[%v]", b, err)
	}
	words := []string{"npm 0 a", "npm 0 b", "npm 1 c", "git 0 d", "git 0 e", "git 2 f", "echo hi", "echo \"s=$?\"", "cd a", "cd b", "cd ..",
		"true", "false", "npm 0 'x; y && z'", "git 0 \"$(echo q)\"", "X=1", "npm 0 $X", "git 0 $X", "{ npm 0 g; }", "( npm 1 h )", "exit 4", "export E=5", "sh -c 'npm 0 o && git 1 p'",
		"set -e", "for i in 1 2; do npm 0 $i; done", "npm 0 i | cat", "git 1 j | cat", "Y=$(npm 0 k)", "git 0 $Y", "if npm 1 l; then npm 0 m; fi", "! npm 0 n"}
	glue := []string{" && ", " && ", " && ", "; ", "; ", " || ", " | ", "\n"}
	rng := rand.New(rand.NewSource(1))
	seen, divided := map[string]bool{}, 0
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for n := 0; n < 4000; n++ {
		line := words[rng.Intn(len(words))]
		for k := 1 + rng.Intn(5); k > 0; k-- {
			line += glue[rng.Intn(len(glue))] + words[rng.Intn(len(words))]
		}
		if strings.Contains(line, "| !") {
			continue // not a line bash takes
		}
		in := listed(line)
		in.Checkout = func(d string) bool { _, err := os.Stat(filepath.Join(work, d)); return err == nil }
		d := Decide(in)
		if seen[line] || d.Action != Rewrite || d.Command == "boxer run -c "+quoteSingle(line) {
			continue
		}
		seen[line] = true
		if divided++; divided > 400 {
			break
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			if a, b := run(line), run(d.Command); a != b {
				t.Errorf("%q\nbecame %q\n was %q\n  is %q", line, d.Command, a, b)
			}
		}()
	}
	wg.Wait()
	if divided < 300 {
		t.Errorf("only %d lines were divided", divided)
	}
}

func TestHooksNamesTheLinesWhoseGitCanRunThem(t *testing.T) {
	in := Input{Mode: "rewrite", Intercept: []string{"npm"}, Passthrough: []string{"git", "gh"}}
	for cmd, want := range map[string]bool{
		"git commit -m x": true, "git -C a push": true, "cd a && git merge b": true, "gh pr create": true, "npm t && git commit -m x": true,
		"git status": false, "git log | head": false, "ls": false, "npm test": false, "npm run push": false, "echo git commit": true,
	} {
		in.Command = cmd
		if got := Decide(in).Hooks; got != want {
			t.Errorf("%s: %v", cmd, got)
		}
	}
	in.Command = "boxer githook pre-commit"
	if d := Decide(in); d.Action != Block {
		t.Errorf("an agent may not call it itself: %+v", d)
	}
}

// boxer asks this of a repository's config, which a sandbox can write.
func TestGitRunsNamesSettingsThatStartAProgram(t *testing.T) {
	for key, val := range map[string]string{
		"core.sshcommand": "sh -c x", "core.pager": "less", "alias.x": "!rm -r y", "filter.lfs.smudge": "git-lfs smudge", "credential.helper": "!f",
	} {
		if !GitRuns(key, val) {
			t.Errorf("%s=%s runs a program", key, val)
		}
	}
	for key, val := range map[string]string{"user.name": "T", "remote.origin.url": "https://example.com/x.git", "alias.st": "status -s"} {
		if GitRuns(key, val) {
			t.Errorf("%s=%s runs nothing", key, val)
		}
	}
}

func TestNeedsHostNamesWhatWantsALogin(t *testing.T) {
	for line, want := range map[string]string{
		"npm test && git push": "git push", "gh pr create; npm ci": "gh", "git status && npm test": "", "npm test": "",
	} {
		if got := strings.Join(NeedsHost(line, []string{"git", "gh", "ssh", "boxer", "smolvm"}), ","); got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}
