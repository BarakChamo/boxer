package decide

import "testing"

var defaults = Input{
	Mode:        "rewrite",
	Intercept:   []string{"npm", "bun", "node", "python", "pytest", "cargo", "go", "make"},
	Passthrough: []string{"git", "gh", "ssh", "boxer"},
}

func with(cmd string, f func(*Input)) Input {
	in := defaults
	in.Command = cmd
	if f != nil {
		f(&in)
	}
	return in
}

func TestDecide(t *testing.T) {
	cases := []struct {
		name string
		in   Input
		want Decision
	}{
		{"passthrough", with("git status", nil), Decision{Action: Allow}},
		{"unlisted stays on host", with("ls -la", nil), Decision{Action: Allow}},
		{"intercepted", with("npm test", nil), Decision{Action: Rewrite, Command: "boxer run -c 'npm test'"}},
		{"path prefix", with("./node_modules/.bin/node x.js", nil), Decision{Action: Rewrite, Command: "boxer run -c './node_modules/.bin/node x.js'"}},
		{"env prefix", with("CI=1 bun run check", nil), Decision{Action: Rewrite, Command: "boxer run -c 'CI=1 bun run check'"}},
		{"compound wrapped whole", with("cd apps/api && bun test | tail", nil), Decision{Action: Rewrite, Command: "boxer run -c 'cd apps/api && bun test | tail'"}},
		{"compound all passthrough", with("git add -A && git commit -m x", nil), Decision{Action: Allow}},
		{"already boxed", with("boxer run -c 'npm test'", nil), Decision{Action: Allow}},
		{"quotes escaped", with("node -e 'console.log(1)'", nil), Decision{Action: Rewrite, Command: `boxer run -c 'node -e '\''console.log(1)'\'''`}},
		{"subshell and negation prefixes", with("( ! npm test )", nil), Decision{Action: Rewrite, Command: `boxer run -c '( ! npm test )'`}},
		{"only environment assignments", with("FOO=1 BAR=2", nil), Decision{Action: Allow}},
		{"mode off", with("npm test", func(i *Input) { i.Mode = "off" }), Decision{Action: Allow}},
		{"mode tool blocks with fix", with("npm test", func(i *Input) { i.Mode = "tool" }), Decision{
			Action: Block,
			Reason: "this repository runs commands in a sandbox; use the boxer_run tool or `boxer run`",
			Fix:    "boxer run -c 'npm test'",
		}},
		{"star intercepts unlisted", with("ls", func(i *Input) { i.Intercept = []string{"*"} }), Decision{Action: Rewrite, Command: "boxer run -c 'ls'"}},
		{"star respects passthrough", with("git log", func(i *Input) { i.Intercept = []string{"*"} }), Decision{Action: Allow}},
		{"empty", with("   ", nil), Decision{Action: Allow}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Decide(c.in)
			got.Hooks = false // TestHooksNamesTheLinesWhoseGitCanRunThem
			if got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

// A project's own tool run by its path goes where its interpreter goes; a script does not.
func TestToolsRunByProjectPath(t *testing.T) {
	list := []string{"node", "python", "gradle", "mvn"}
	for c, want := range map[string]bool{
		"./node_modules/.bin/vitest run":        true,
		"node_modules/.bin/tsc -p .":            true,
		"../../node_modules/.bin/eslint .":      true,
		".venv/bin/pytest -q":                   true,
		"./gradlew test":                        true,
		"./mvnw -q verify":                      true,
		"vendor/bin/phpunit":                    false, // php is not in this list
		"./build.sh":                            false,
		"cat node_modules/.bin/vitest":          false,
		"git add node_modules/.bin/vitest || :": false,
	} {
		if got := Decide(Input{Command: c, Mode: "rewrite", Intercept: list}).Action != Allow; got != want {
			t.Errorf("%q: sandboxed = %v, want %v", c, got, want)
		}
		if got := NamedByPath(c, list); got != want {
			t.Errorf("%q: named by path = %v, want %v", c, got, want)
		}
	}
}
