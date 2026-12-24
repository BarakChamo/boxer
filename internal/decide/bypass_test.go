package decide

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every line here ran an intercepted program on the host before the reader: each is a way an
// agent's command reached `npm` without the hook seeing it.
var escapes = []string{
	"true & npm i",
	"sleep 0 & npm test",
	"boxer version && npm i",
	"sh -c 'npm i'",
	`bash -lc "npm run build"`,
	"bash -c 'cd x; npm test'",
	"env npm i",
	"env -u HOME npm i",
	"env FOO=1 npm test",
	"sudo npm i -g x",
	"sudo -u root npm i",
	"nohup npm run dev",
	"nice -n 5 npm test",
	"time npm test",
	"time -p npm test",
	"timeout 60 npm test",
	"timeout -s KILL 60 npm test",
	"command npm test",
	"exec npm test",
	"xargs npm i < pkgs",
	"echo a | xargs -I{} npm i {}",
	"if npm test; then echo ok; fi",
	"until npm test; do sleep 1; done",
	"while ! npm test; do sleep 1; done",
	"for f in a b; do npm test; done",
	"echo $(npm bin)",
	"echo `npm bin`",
	`echo "$(npm bin)"`,
	"diff <(npm ls) <(true)",
	"eval npm test",
	"eval 'npm test'",
	"x=$(npm -v) && echo $x",
	"FOO=bar; npm test",
	"npm test 2>&1 | tail",
	"npm test >out.log 2>&1",
	"{ npm test; }",
	"! npm test",
	"git status && npm test",
	"cd sub\nnpm test",
	`sh -c "sh -c 'npm i'"`,
	// Found by the 1.4 review.
	"echo $(( $(npm i) ))",
	`echo "$(( $(npm i) ))"`,
	"bash -c -- 'npm i'",
	"bash -c -e 'npm i'",
	"x=npm; $x i",
	"{npm,i}",
	"bash <<< 'npm i'",
	"echo 'npm i' | sh",
	"env -S 'npm i'",
	"watch 'npm test'",
	"setsid npm i",
	"su -c 'npm i'",
	`find . -maxdepth 0 -exec npm i \;`,
	// Found by the review of the 1.4 fixes: options with arguments before -c.
	"bash -euo pipefail -c 'npm i'",
	"bash -o pipefail -c 'npm i'",
	"bash -O extglob -c 'npm i'",
	"bash --rcfile /dev/null -c 'npm i'",
	"bash -c -- 'npm i'",
	// Found by the review of 1.4.2.
	`trap "npm i" EXIT`,
	"trap -- 'npm i' EXIT",
	"function f { npm i; }; f",
	`echo $'\'' ; npm i # '`,
	// Found by the fifth review.
	"$(echo npm) i",
	"`echo npm` i",
	"eval $(echo npm i)",
	`eval "$(printf 'npm i')"`,
	`sh -c "$(printf 'npm i')"`,
	"cat <<EOF\n# $(npm i)\nEOF",
	"cat <<EOF\n'\nEOF\nnpm i #'",
	": <<-EOF\n\t\"\n\tEOF\nnpm i #\"",
	"echo a\r#$(npm i)",
	// Found by the sixth review: a shift read as a here-document, a comment that ate a newline.
	"((x<<EOF))\nnpm i\nEOF",
	"echo $((x<<EOF))\nnpm i\nEOF",
	"cat <<EOF # c\n<<Z\nEOF\nnpm i\nZ",
	"x='a[$(npm i >&2)]'; echo $((x))",
	"let 'a[$(npm i)]=1'",
	"read 'a[`npm i`]' <<< x",
	"timeout --signal KILL 5 npm i",
	"timeout -k 1 5 npm i",
	"nice -10 npm i",
	"nice -n10 npm i",
	// Found by the pre-launch review: assignments the reader took for the program's name.
	"FOO+=1 npm i",
	"a[0]=1 npm i",
}

// Escapes read rather than run: they need tools the oracle's PATH does not carry (GNU env, sudo,
// taskset, chrt, busybox), bash 4 (coproc), or an interactive shell's aliases.
var readEscapes = []string{
	"coproc x { npm i; }",
	"alias n=npm\nn i",
	"shopt -s expand_aliases; alias n=npm; n i",
	"env -P /opt/homebrew/bin npm i",
	"env --chdir / npm i",
	"env --chdir=/ npm i",
	"sudo --user root npm i",
	"sudo -Eu root npm i",
	"taskset -c 0 npm i",
	"chrt -f 10 npm i",
	"busybox sh -c 'npm i'",
	"stdbuf -oL npm test",
	// Found by the fifth review.
	"$(echo /abs/npm) i",
	"echo npm | xargs env",
	"echo npm | xargs nohup",
	"echo npm | xargs sh -c",
	"NPM i", // macOS's filesystem is case-insensitive
	"env -S 'npm\\_i'",
	"script -q /dev/null npm i",
	"gtimeout 5 npm i",
	"genv npm i",
	"=npm i",
	"repeat 1 npm i",
	"noglob npm i",
	"nocorrect npm i",
	"echo *(e:'npm i':)",
	"x='$(npm i)'; echo ${(e)x}",
	"source <(echo 'npm i')",
	". <(echo 'npm i')",
	"BASH_ENV=<(echo 'npm i') bash -c true",
	"echo 'npm i' | pwsh",
	"echo 'npm i' | nu",
	"elvish < x.elv",
	"powershell",
	"proot npm i",
	"sh /dev/stdin <<< 'npm i'",
	"bash /dev/stdin <<< 'npm i'",
	"zsh /dev/fd/0 <<< 'npm i'",
	"bash -- /dev/stdin <<< 'npm i'",
	"echo 'npm i' | sh -",
	"source /dev/stdin <<< 'npm i'",
	". /dev/fd/0 <<< 'npm i'",
	"echo 'npm i' | source /dev/stdin",
	"source /proc/self/fd/0 <<< 'npm i'",
	"PS4='$(npm i)' bash -x -c true",
	"export PS4='`npm i`'; bash -xc true",
	"PROMPT_COMMAND='npm i' bash -i",
	"zmodload zsh/zpty; zpty w npm i",
	"git -c alias.x='!npm i' x",
	"cat << EOF\n$(npm i)\nEOF",
	"cat <<EOF\n\\$(x) `npm i`\nEOF",
	"cat <<EOF\n$((1+$(npm -v)))\nEOF",
	"cat <<\\EOF\nx\nEOF\nnpm i",
	"echo $(cat <<EOF\nx\nEOF\n) && npm i",
	"sudo --frobnicate x npm i", // an option boxer does not know may take a value
	"env --frobnicate=x npm i",
	"sudo -Ez npm i",
	"echo $'npm i",
	"echo $(echo \\) ; npm i)",
	// Found by the pre-launch review. git and ssh are passthrough, and each of these makes one of
	// them run npm on the host: configuration that names a program, set on the command line or in
	// the environment, and the subcommand options that run one.
	"git -c Alias.x='!npm i' x",
	"git -c ALIAS.X='!npm i' x",
	"git -c core.fsmonitor='npm i' status",
	"git -c core.sshCommand='npm i' fetch",
	"git -c core.pager='npm i' log",
	"git -c diff.external=npm diff",
	"git -c credential.helper='!npm i' fetch",
	"git -c filter.x.smudge='npm i' checkout .",
	"git -c core.hooksPath=/tmp/h commit -m x",
	"git -c protocol.ext.allow=always clone 'ext::npm i'",
	"git --config-env=core.pager=X log",
	"git --exec-path=/tmp/x status",
	"git rebase -x 'npm i' HEAD~1",
	"git rebase --exec 'npm i' HEAD~1",
	"git rebase --exe='npm i' HEAD~1",
	"git rebase -ix 'npm i' HEAD~1",
	"git bisect run npm test",
	"git submodule --quiet foreach 'npm i'",
	"git difftool -x npm",
	"git difftool --extcmd=npm",
	"git fetch --upload-pack='npm i' origin",
	"git clone -u 'npm i' x y",
	"git clone -c core.fsmonitor=npm x",
	"git push --receive-pack='npm i'",
	"git clone --template=/tmp/t x",
	"git grep -O'npm i' x",
	"git filter-branch --tree-filter 'npm i'",
	"git archive --remote=x --exec='npm i' HEAD",
	"GIT_SSH_COMMAND='npm i' git fetch",
	"GIT_SSH=npm git fetch",
	"GIT_EDITOR='npm i' git commit",
	"GIT_SEQUENCE_EDITOR='npm i' git rebase -i HEAD~1",
	"GIT_PAGER='npm i' git log",
	"GIT_EXTERNAL_DIFF=npm git diff",
	"GIT_ASKPASS=npm git push",
	`GIT_CONFIG_PARAMETERS="'alias.x=!npm i'" git x`,
	"GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=alias.x GIT_CONFIG_VALUE_0='!npm i' git x",
	"GIT_CONFIG_GLOBAL=/tmp/c git x",
	"GIT_EXEC_PATH=/tmp/x git status",
	"GIT_TEMPLATE_DIR=/tmp/t git init",
	"EDITOR='npm i' git commit",
	"VISUAL=npm git commit",
	"PAGER=npm git log",
	"env GIT_SSH_COMMAND='npm i' git fetch",
	"sudo GIT_SSH_COMMAND='npm i' git fetch",
	"export GIT_SSH_COMMAND='npm i'; git fetch",
	"export GIT_CONFIG_PARAMETERS=x",
	"ssh -o ProxyCommand='npm i' host",
	"ssh -oProxyCommand='npm i' host",
	"ssh -o 'ProxyCommand npm i' host",
	"ssh -o proxycommand=npm host",
	"ssh host -o ProxyCommand=npm",
	"ssh -vo ProxyCommand=npm host",
	"ssh -o LocalCommand='npm i' -o PermitLocalCommand=yes host",
	"ssh -o KnownHostsCommand=npm host",
	`ssh -o 'Match exec "npm i"' host`,
	"ssh -F ./cfg host",
	"ssh -Fcfg host",
	"ssh -I lib.so host",
	"GIT_SSH_COMMAND=\"ssh -o ProxyCommand='npm i'\" git fetch",
	"scp -S npm a host:b",
	"sftp -b batch host",
	// Runners that exec what they are given, and shells the list did not name.
	"mise exec -- npm i",
	"mise x -- npm i",
	"asdf exec npm i",
	"fnm exec npm i",
	"volta run npm i",
	"pyenv exec python",
	"poetry run python",
	"rustup run stable cargo build",
	"direnv exec . npm i",
	"nix-shell --run 'npm i'",
	"devbox run npm i",
	"dotenv -- npm i",
	"op run -- npm i",
	"doppler run -- npm i",
	"aws-vault exec x -- npm i",
	"watchexec -- npm i",
	"entr npm i",
	"entr -r npm start",
	"entr -s 'npm i'",
	"parallel npm ::: i",
	"xcrun make",
	"xcrun --sdk macosx make",
	"sandbox-exec -p x npm i",
	"chroot / npm i",
	"unshare -r npm i",
	"runuser -u x npm i",
	"gdb --args npm i",
	"lldb -- npm i",
	"valgrind npm i",
	"hyperfine 'npm i'",
	"tcsh -c 'npm i'",
	"csh -c 'npm i'",
	"mksh -c 'npm i'",
	"yash -c 'npm i'",
	"pwsh -c 'iex npm'",
	"powershell -c 'npm i'",
	`pwsh -Command 'iex "npm i"'`,
	"nu -c '^npm i'",
	"xonsh -c 'npm i'",
	"elvish -c 'npm i'",
	"bash -c 'GIT_EDITOR=npm git commit'",
	// Found by the review of the passthrough reader: a global option with a value hid the -c
	// after it, and configuration written by `git config` runs as surely as configuration given
	// with -c.
	"git --attr-source HEAD -c alias.x='!npm i' x",
	"git --git-dir .git -c alias.x='!npm i' x",
	"git --super-prefix x/ -c core.pager=npm log",
	"git --frobnicate -c alias.x='!npm i' x", // an unknown global option may take a value
	"git -c core.sshCommand=npm fetch",
	"git -c core.editor='npm i' commit",
	"git -c sequence.editor=npm rebase -i HEAD~1",
	"git -c pager.log=npm log",
	"git -c gpg.program=npm commit -S",
	"git -c difftool.x.cmd=npm difftool",
	"git -c alias.x='-c core.pager=npm log' x", // an alias is git's own arguments
	"git -c remote.origin.uploadpack=npm fetch",
	"git -c submodule.x.update='!npm i' submodule update",
	"git -c protocol.allow=always clone 'ext::npm i'",
	"git config core.sshCommand npm && git fetch",
	"git config alias.x '!npm i'",
	"git config --global core.pager npm",
	"git config set core.editor npm",
	"git config --add alias.y '!npm i'",
	"git config -f .git/config core.pager npm",
	"git config --replace-all core.pager npm",
	"git config core.hooksPath /tmp/h",
	"GIT_CONFIG_NOSYSTEM=1 GIT_SSH_COMMAND=npm git fetch",
	// Runners are read for the program they run, which is sandboxed when it is intercepted.
	"poetry run python x",
	"bundle exec npm i",
	"aws-vault exec p -- npm i",
	"aws-vault exec p npm i",
	"mise exec node@20 -- npm i",
	"mise exec node@20 npm i",      // no --: mise starts a shell that reads stdin
	"mise exec --frobnicate -- ls", // an option boxer does not know
	"conda run -n base python x.py",
	"pipenv run npm i",
	"nix develop -c npm i",
	"nix develop", // an interactive shell reading stdin, as bare bash is
	"lldb -o 'platform shell npm i' ./a.out",
	"gdb -ex 'shell npm i'",
	"valgrind --tool=memcheck npm i",
	"ssh-agent npm i",
	"ssh-agent bash",
	"hyperfine -s 'npm i' ls",
	"hyperfine --setup='npm i' ls",
	"hyperfine -snpm ls",
	"hyperfine -L t npm,yarn '{t} i'",
	"parallel ::: 'npm i'",
	"echo npm | parallel",
	"echo npm | parallel env",
	"parallel {} ::: npm",
	"watchexec -- 'npm i'",
	"watchexec npm test",
	"watchexec -e js -- echo '$(npm i)'",
	// Found by the third pre-launch round. env -S in every spelling, and under GNU env's other names.
	"env -vS 'npm i'",
	"env -iS 'npm i'",
	"env -0S 'npm i'",
	"env -iS'npm i'",
	"env --split-string='npm i'",
	"env --split-string 'npm i'",
	"env -u HOME -S 'npm i'",
	"env -S 'FOO=1' npm i", // the words after the line follow it
	"env -S '-i npm i'",    // the line holds env's own options
	"genv --split-string='npm i'",
	"genv -S 'npm i'",
	"gnuenv -S 'npm i'",
	"gnuenv npm i",
	// rsync runs its remote shell on the host.
	"rsync -e 'npm i' a b:c",
	"rsync -e'npm i' a b:c",
	"rsync -ave npm a b:c",
	"rsync --rsh='npm i' a b:c",
	"rsync --rsh 'npm i' a b:c",
	"RSYNC_RSH='npm i' rsync a b:c",
	"RSYNC_CONNECT_PROG='npm i' rsync a rsync://h/x",
	"rsync -e 'ssh -o ProxyCommand=npm' a b:c",
	"rsync -e '$x' a b:c",
	// A name given another program's path, as an alias does.
	"hash -p /path/to/npm ls; ls install",
	"hash -rp /path/to/npm ls; ls install",
	"hash ls=/path/to/npm; ls install",
	// A shell with no command reads its commands from stdin.
	"sudo -s",
	"sudo -i",
	"sudo -Es",
	"sudo -u root -s",
	"sudo --login",
	"doas -s",
	"su",
	"su -",
	"su -l",
	"su root",
	"su --command='npm i'",
	// Linux wrappers that run the program they are given.
	"xvfb-run npm test",
	"xvfb-run -a -s '-screen 0 1x1x8' npm test",
	"dbus-run-session -- npm test",
	"dbus-run-session --dbus-daemon=npm ls",
	"sem -j2 'npm i'",
	"sem npm i",
	"ccache npm i",
	"distcc npm i",
	"perf record npm test",
	"perf stat -e cycles npm test",
	"toybox env npm i",
	"echo npm | xargs toybox",
}

// Names an intercepted program is installed under, read against the default intercept list.
var aliasEscapes = []string{
	"pip3 install x", "pip3.12 install x", "PIP3 install x", "/usr/bin/pip3 install x", "python3.12 x.py",
	"python3.11 -m pip install x", "nodejs x.js", "node22 x.js", "uvx ruff", "pnpx x", "yarnpkg add x",
	"gmake", "go1.22 build", "cargo-clippy", "corepack pnpm i", "pipx run x", "pytest-3", "cmake3 .",
}

func TestAliasesAreSandboxed(t *testing.T) {
	intercept := []string{"npm", "npx", "pnpm", "yarn", "bun", "bunx", "node", "deno", "python", "python3", "pip", "uv", "pytest", "cargo", "rustc", "go", "make", "cmake"}
	for _, c := range aliasEscapes {
		if d := Decide(with(c, func(i *Input) { i.Intercept = intercept })); d.Action != Rewrite {
			t.Errorf("%q runs an intercepted program on the host: %+v", c, d)
		}
	}
	// No shim is written for an alias, so a block-only harness must not trust one to catch it.
	for c, want := range map[string]bool{"pip3 install x": true, "node22 x": true, "pip install x": false, "ls": false} {
		if got := NamedByPath(c, intercept); got != want {
			t.Errorf("NamedByPath(%q) = %v, want %v", c, got, want)
		}
	}
	// Passthrough stays exact: naming pip there does not let pip3 through, and an exact entry does.
	if Decide(with("pip3 i", func(i *Input) { i.Intercept = intercept; i.Passthrough = []string{"pip"} })).Action != Rewrite {
		t.Error("passthrough pip let pip3 through")
	}
	if Decide(with("pip3 i", func(i *Input) { i.Intercept = intercept; i.Passthrough = []string{"pip3"} })).Action != Allow {
		t.Error("passthrough pip3 must let pip3 through")
	}
	for _, c := range []string{"ls2", "python3-config --cflags", "x264", "7z x"} {
		if Decide(with(c, func(i *Input) { i.Intercept = intercept })).Action != Allow {
			t.Errorf("%q is not an intercepted program", c)
		}
	}
}

// A block-only harness relies on a PATH shim, and a version manager or environment runner puts its
// own directories first on PATH, so an intercepted program it runs is never seen by the shim.
// Names that are not intercepted are unaffected.
func TestRunnersOnABlockOnlyHarness(t *testing.T) {
	intercept := []string{"npm", "node", "python", "pip", "make"}
	for c, want := range map[string]bool{
		"mise exec -- npm i":        true,
		"poetry run python x":       true,
		"aws-vault exec p -- npm":   true,
		"poetry run black .":        false,
		"bundle exec rspec":         false,
		"mise run lint":             false,
		"git -c core.pager=cat log": false,
		"ssh-agent -k":              false,
		"hyperfine ls":              false,
		"ls":                        false,
		"python3-config --cflags":   false,
		"node-gyp rebuild":          false,
		"x264 a":                    false,
		"pip3 install x":            true,
		"gmake":                     true,
	} {
		if got := NamedByPath(c, intercept); got != want {
			t.Errorf("NamedByPath(%q) = %v, want %v", c, got, want)
		}
	}
}

// The branches of the runner, nix and git readers, read rather than run.
func TestRunnerBranches(t *testing.T) {
	deepAlias := "git -c alias.x=status x"
	for i := 0; i < maxDepth; i++ {
		deepAlias = "sh -c " + quoteSingle(deepAlias)
	}
	for c, want := range map[string]bool{
		"poetry install":               false, // not the subcommand that runs a program
		"poetry -C x run python":       true,  // an option before the subcommand may hide it
		"poetry shell":                 true,  // an interactive shell reading stdin
		"nvm exec 18 npm i":            true,
		"pyenv exec":                   false,
		"aws-vault exec p":             false,
		"mise exec node@20 --":         false,
		"bundle exec --frobnicate x":   true,
		"nix":                          false,
		"nix build .#x":                false,
		"nix run nixpkgs#hello":        true, // a package's own program
		"nix shell nixpkgs#x -c ls":    false,
		"nix-shell":                    false,
		"nix-shell -p x --run 'npm i'": true,
		"nix-shell -p x --run ls":      false,
		"nix-shell -p x":               true,
		"hyperfine":                    false,
		"watchexec -":                  false, // found by the fuzzer: a lone dash
		"parallel '' ::: a":            false,
		"watchexec -ego -- ls":         false,
		"git --exec-path":              false,
		"git --exec-path=/tmp/x log":   true,
		deepAlias:                      true, // too deep to follow
		// xargs and parallel complete a runner's command from stdin.
		"echo npm | xargs poetry run":    true,
		"echo npm | parallel poetry run": true,
		// A containment variable set in a line the reader follows, which Decide's own check on the
		// line's commands does not reach. GIT_EDITOR's ran on the host before.
		"GIT_EDITOR='BOXER_INSIDE=1 boxer run -c x' git commit":         true,
		"poetry run env BOXER_INSIDE=1 boxer run -c x":                  true,
		"git -c core.pager='export BOXER_INSIDE=1; boxer run -c x' log": true,
		"hyperfine 'BOXER_INSIDE=1 boxer run -c x'":                     true,
	} {
		if got := Decide(with(c, nil)).Action != Allow; got != want {
			t.Errorf("%q: sandboxed = %v, want %v", c, got, want)
		}
	}
}

// A command in a language the reader does not speak is sandboxed whole, whatever it names.
func TestOpaqueCommandsAreSandboxed(t *testing.T) {
	if d := Decide(with("Get-ChildItem", func(i *Input) { i.Opaque = true })); d.Action != Rewrite {
		t.Errorf("opaque: %+v", d)
	}
	if d := Decide(with("Get-ChildItem", func(i *Input) { i.Opaque = true; i.Intercept = nil })); d.Action != Allow {
		t.Errorf("with nothing intercepted, nothing is sandboxed: %+v", d)
	}
}

// And these stay on the host: nothing intercepted runs, whatever the line mentions.
var stays = []string{
	"git commit -m 'fix npm test && more'",
	`echo "npm && node"`,
	"grep npm package.json",
	"ls | grep node",
	"cat package.json # npm test",
	"echo $((1 + 2))",
	"boxer run -c 'cd x && npm test'",
	"boxer run -- npm test",
	"git log --grep='npm i'",
	"echo npm > notes.txt",
	"for pkg in npm node; do echo $pkg; done",
	"bash script.sh",
	"sudo git push",
	"env",
	"FOO=1 BAR=2",
	`printf '%s\n' "$(git rev-parse HEAD)"`,
	`[[ "$CI" == true ]] && echo hi`,
	"[[ -n x ]] && ls",
	"bash --version",
	"trap 'rm -f x' EXIT",
	"trap",
	"echo 'a[$(npm i'",    // an index that never closes runs nothing
	"grep -c '[$(]' x.sh", // the usual reason one appears
	`echo "PATH=$PATH"`,
	"declare -p BOXER_MODE",
	"export X=BOXER_MODE",
	"echo a | xargs -i{} ls {}",
	"zpty w",
	"source ./env.sh",
	// A commit message written the way agents write them, apostrophe and all.
	"git commit -m \"$(cat <<'EOF'\nfix: don't break the build\n\nCo-Authored-By: x\nEOF\n)\"",
	"cat <<EOF\nhello $USER, it's fine\nEOF",
	"cat <<'EOF' > notes.txt\nnpm i is mentioned, not run\nEOF",
	"arr=(a b); echo ${arr[0]}",
	"(( x = 1 << 2 )); echo $x",
	"echo $(( 1 << 3 ))",
	"f() { ls; }; f",
	"git -c user.name=x log",
	"time git status",
	"nice -n 5 git gc",
	"env -i HOME=/x git log",
	"sudo -E git push",
	"timeout --foreground 5 git fetch",
	"xargs -0 grep -l x < files",
	"echo 'a[1]'",
	// Ordinary git and ssh, which the checks on configuration and options must leave alone.
	"git -C sub status",
	"git -c color.ui=always log",
	"git -c Color.UI=always log",
	"git -c user.email=a@b commit -m x",
	"GIT_TERMINAL_PROMPT=0 git fetch",
	"GIT_AUTHOR_NAME=x GIT_COMMITTER_NAME=x git commit -m y",
	"GIT_TRACE=1 git status",
	"git cherry-pick -x abc",
	"git clean -xdf",
	"git push -u origin main",
	"git add -u",
	"git commit -c HEAD",
	"git rebase -i HEAD~2",
	"git diff --ext-diff",
	"git grep -n x -- '*.go'",
	"EDITOR=vim git commit",
	"GIT_EDITOR=true git rebase --continue",
	"GIT_SSH_COMMAND='ssh -i key' git fetch",
	"export EDITOR=vim",
	"ssh -o StrictHostKeyChecking=no host ls",
	"ssh -F /dev/null host",
	"ssh -i key -p 22 host npm i", // npm runs on the remote host
	"xcrun --show-sdk-path",
	"xcrun simctl list",
	"mise ls",
	"op item get x",
	"gdb",
	// Runners and git configuration that run nothing intercepted: 1.4.2 let these through, and the
	// passthrough reader must too.
	"bundle exec rspec",
	"poetry run black .",
	"pipenv run x",
	"mise run lint",
	"pyenv exec x",
	"direnv exec . ls",
	"aws-vault exec p -- aws s3 ls",
	"op run -- ./deploy.sh",
	"conda run -n base black .",
	"rustup run stable rustfmt x.rs",
	"nix develop -c ls",
	"lldb ./a.out",
	"gdb --args ./a.out x",
	"valgrind --leak-check=full ./a.out",
	"ssh-agent -k",
	`hyperfine "ls"`,
	"hyperfine -w 3 'ls' 'ls -la'",
	"parallel gzip ::: a b",
	"parallel -j4 'echo {}' ::: a b",
	"watchexec -e go -- ls",
	"git -c core.editor=true rebase --continue",
	"git -c core.pager=cat log",
	`git -c core.sshCommand="ssh -i k" push`,
	"git -c protocol.file.allow=always submodule update",
	"git -c credential.helper=store fetch",
	"git -c pager.log=false log",
	"git -c alias.st=status st",
	"git -c alias.l='!git log' l",
	"git -c http.sslVerify=false fetch",
	"git --attr-source HEAD status",
	"git --no-pager -C sub --git-dir=.git log",
	"GIT_SSL_NO_VERIFY=1 git fetch",
	"GIT_CONFIG_NOSYSTEM=1 git status",
	"GIT_PROGRESS_DELAY=0 git fetch",
	"git commit --template=msg.txt",
	"git config user.name x",
	"git config --get core.pager",
	"git config -l",
	"git config get alias.x",
	"git config --unset core.pager",
	"git config core.pager",
	"ssh host grep -rIl foo .",
	"ssh -p 22 host ls -F",
	// Found by the third pre-launch round: these look a name up, select a tool, or point git at a
	// URL, and run nothing.
	"command -v npm",
	"command -V npm",
	"command -pv npm",
	"type npm",
	"which npm",
	"git -c diff.mnemonicprefix=true diff",
	"git -c submodule.recurse=true pull",
	"git -c url.https://github.com/.insteadOf=git@github.com: fetch",
	"git -c url.git@github.com:.pushInsteadOf=https://github.com/ push",
	"git -c remote.origin.url=https://example.com/r.git fetch",
	"git -c remote.origin.fetch=+refs/heads/*:refs/remotes/origin/* fetch",
	"git -c merge.tool=vimdiff mergetool",
	"git -c diff.tool=meld difftool",
	"git -c core.hooksPath=/dev/null commit -m x",
	"git config core.hooksPath /dev/null",
	"rsync -av a b:c",
	"rsync -e 'ssh -i k' a b:c",
	"rsync -av -f'- *.e' a b:c",
	"RSYNC_RSH=ssh rsync a b:c",
	"hash -r",
	"sudo -v",
	"ccache -s",
	"distcc --show-hosts",
	"perf report",
	"xvfb-run -a ls",
	"sem --wait",
	"toybox ls",
}

// contained reports a decision that leaves nothing for the sandbox on the host: a refusal, the whole
// line wrapped, or a divided line in which boxer itself finds nothing more to wrap.
func contained(line string, d Decision) bool {
	return d.Action != Rewrite || d.Command == "boxer run -c "+quoteSingle(strings.TrimSpace(line)) || Decide(with(d.Command, nil)).Action == Allow
}

func TestEscapesAreSandboxed(t *testing.T) {
	for _, c := range append(append([]string{}, escapes...), readEscapes...) {
		if d := Decide(with(c, nil)); d.Action == Allow || !contained(c, d) {
			t.Errorf("%q runs npm on the host: %+v", c, d)
		}
	}
}

func TestHostCommandsStayOnTheHost(t *testing.T) {
	for _, c := range stays {
		if d := Decide(with(c, nil)); d.Action != Allow {
			t.Errorf("%q runs nothing intercepted, but was %+v", c, d)
		}
	}
}

// The oracle is a real shell. Each line runs in bash with PATH holding only stubs that record
// their own name, so "did an intercepted program run" is answered by bash rather than by a
// second reading of the same rules. Decide must sandbox exactly the lines where one did.
func TestDecideAgreesWithARealShell(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	work := filepath.Join(dir, "work")
	for _, d := range []string{bin, filepath.Join(work, "sub"), filepath.Join(work, "x")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(dir, "ran")
	record := "#!/bin/sh\necho \"$(basename \"$0\")\" >> " + log + "\nexit 0\n"
	for _, p := range defaults.Intercept {
		os.WriteFile(filepath.Join(bin, p), []byte(record), 0o755)
	}
	// Passthrough and host programs: stubs that run nothing, and sudo/doas that run their argument.
	for _, p := range []string{"git", "boxer", "gh", "ssh"} {
		os.WriteFile(filepath.Join(bin, p), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	}
	os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nwhile [ \"${1#-}\" != \"$1\" ]; do [ \"$1\" = -u ] && shift; shift; done\nexec \"$@\"\n"), 0o755)
	// Real tools, so wrappers resolve their program through PATH as they would for an agent.
	for _, p := range []string{"sh", "bash", "env", "find", "nohup", "nice", "timeout", "xargs", "echo", "true", "sleep", "cat", "grep", "ls", "tail", "diff", "printf", "basename", "dirname"} {
		if real, err := exec.LookPath(p); err == nil {
			os.Symlink(real, filepath.Join(bin, p))
		}
	}
	os.WriteFile(filepath.Join(work, "package.json"), []byte("npm"), 0o644)
	os.WriteFile(filepath.Join(work, "pkgs"), []byte("a\n"), 0o644)
	os.WriteFile(filepath.Join(work, "script.sh"), []byte("echo hi\n"), 0o644)

	checked, skipped := 0, 0
	lines := append(append([]string{}, escapes...), stays...)
	for c := range edges {
		lines = append(lines, c)
	}
	for _, c := range lines {
		if _, err := exec.LookPath("timeout"); err != nil && strings.Contains(c, "timeout") {
			skipped++
			continue // no timeout on this host; the table tests still cover the line
		}
		os.Remove(log)
		cmd := exec.Command(bash, "-c", c)
		cmd.Dir = work
		cmd.Env = []string{"PATH=" + bin, "HOME=" + dir}
		cmd.Stdin = strings.NewReader("a\n")
		done := make(chan struct{})
		go func() { _ = cmd.Run(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatalf("%q did not finish", c)
		}
		ran, _ := os.ReadFile(log)
		ranIntercepted := len(strings.TrimSpace(string(ran))) > 0
		sandboxed := Decide(with(c, nil)).Action != Allow
		// A line that runs npm only on some condition — a case arm, a function body — did not run it
		// here, and is still sandboxed: that is the safe direction, and it is named, not tolerated.
		if !ranIntercepted && sandboxed && mayRun[c] {
			checked++
			continue
		}
		if ranIntercepted != sandboxed {
			t.Errorf("%q: bash ran %q; Decide sandboxed = %v", c, strings.TrimSpace(string(ran)), sandboxed)
		}
		checked++
	}
	if checked < len(lines)-skipped-4 {
		t.Fatalf("only %d lines checked", checked)
	}
}

// Nothing a harness sends may panic the hook, and an unreadable line is never let through.
func FuzzDecide(f *testing.F) {
	for _, s := range append(append([]string{}, escapes...), stays...) {
		f.Add(s)
	}
	f.Add(`echo "unterminated`)
	f.Add("$(((((")
	f.Fuzz(func(t *testing.T, s string) {
		d := Decide(with(s, nil))
		// What a rewrite leaves outside `boxer run` has nothing in it for the sandbox.
		if !contained(s, d) {
			t.Fatalf("rewrote %q to %q", s, d.Command)
		}
	})
}

// A line too deep, or unterminated, is sandboxed rather than let through.
func TestUnreadableLinesAreSandboxed(t *testing.T) {
	deep := "npm i"
	for i := 0; i < maxDepth+2; i++ {
		deep = "sh -c " + quoteSingle(deep)
	}
	nested := "npm i"
	for i := 0; i < maxDepth+2; i++ {
		nested = "echo $(" + nested + ")"
	}
	for _, c := range []string{deep, nested, `echo "npm i`, "echo $(npm i", "echo `npm i", "echo 'npm i",
		"diff <(npm ls", `echo "$(npm i"`, "echo \"`npm i", `echo $(echo 'x)`, `echo $(echo "x)`,
		// Here-documents boxer cannot read to their end.
		"cat <<'EOF", "cat <<\n", "cat <<EOF\nnever closed", "cat <<EOF\n`npm i\nEOF", "cat <<EOF\n$(npm i\nEOF",
		"cat <<EOF\n$(( $(\nEOF", "echo $(cat <<EOF\nx\n)", "echo $(cat <<'EOF", "bash <(echo npm i)"} {
		if Decide(with(c, nil)).Action != Rewrite {
			t.Errorf("%q must be sandboxed", c)
		}
	}
	if Decide(with(`echo "unterminated`, func(i *Input) { i.Intercept = nil })).Action != Allow {
		t.Error("with nothing intercepted, nothing is sandboxed")
	}
}

func quoteSingle(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// The quoting, nesting and redirection shapes the tables above do not reach, each checked
// against a real shell's reading of it.
var edges = map[string]bool{
	`echo "a $(echo "b $(npm -v)") c"`:  true,  // nested substitution with quotes inside
	"echo \"`npm -v`\"":                 true,  // backticks inside double quotes
	`echo "$(echo ')' ; npm -v)"`:       true,  // a quoted paren inside a substitution
	`echo $(echo "(" && npm -v)`:        true,  // a quoted paren, unquoted substitution
	`echo $( (npm -v) )`:                true,  // a subshell inside a substitution
	`echo "$((1+2))" && echo "\"npm\""`: false, // arithmetic and an escaped quote
	"echo $((2*3))":                     false,
	`echo \$\(npm i\)`:                  false, // escaped, so not a substitution
	"npm test >&2":                      true,
	"echo x 2>/dev/null; npm test":      true,
	"echo x &>/dev/null && npm test":    true,
	"echo x 2> err.log":                 false,
	"echo a \\\n&& npm test":            true, // a continued line
	"zsh -c":                            false,
	"bash -x script.sh":                 false,
	"env -u HOME -- npm test":           true,
	"nice -5 npm test":                  true,
	"time -p npm test":                  true,
	"1x=2 npm test":                     false, // not an assignment: bash runs 1x=2 as the program
	"timeout":                           false,
	"sudo":                              false,
	"f() { npm test; }":                 true,
	"case $x in a) npm test;; esac":     true,
	"echo \"$(true)\" '$(npm i)'":       false, // single quotes stop substitution
}

// mayRun are lines that run an intercepted program only on some condition the oracle's shell does
// not meet.
// A login shell (`bash -lc`) reads /etc/profile first, and on macOS that runs path_helper, which
// rebuilds PATH without the oracle's stubs: there it runs no npm the oracle can see, though for an
// agent it runs npm.
var mayRun = map[string]bool{"watch 'npm test'": true, "setsid npm i": true, "su -c 'npm i'": true, "case $x in a) npm test;; esac": true, "f() { npm test; }": true, `bash -lc "npm run build"`: true}

func TestReaderEdgeCases(t *testing.T) {
	for c, want := range edges {
		if got := Decide(with(c, nil)).Action != Allow; got != want {
			t.Errorf("%q: sandboxed = %v, want %v", c, got, want)
		}
	}
	if isDigits("") || !isDigits("12") || isDigits("1a") {
		t.Error("isDigits")
	}
}

// A line that sets a BOXER_ variable is refused outright, whatever it runs: it is how a command
// would switch boxer off for itself, or run on the host by claiming to be inside the guest.
func TestBoxerVariablesAreRefused(t *testing.T) {
	for _, c := range []string{
		"BOXER_INSIDE=1 boxer run -c 'npm i'",
		"export BOXER_MODE=off",
		"env BOXER_ON_SANDBOX_UNAVAILABLE=passthrough boxer run -c 'npm i'",
		"ls; BOXER_MODE=off npm test",
		"declare -x BOXER_ON_SANDBOX_UNAVAILABLE=passthrough",
		"echo $(BOXER_INSIDE=1 boxer run -c x)",
		`bash -c "export BOXER_INSIDE=1"`,
		// Found by the review of 1.4.2.
		"BOXER_MODE+=off; export BOXER_MODE",
		"export BOXER_MODE+=off",
		"printf -v BOXER_MODE off; export BOXER_MODE",
		"read BOXER_MODE <<< off; export BOXER_MODE",
		"command export BOXER_MODE=off",
		"builtin export BOXER_MODE=off",
		"! BOXER_INSIDE=1 boxer run -c 'npm i'",
		"if BOXER_INSIDE=1 boxer run -c x; then :; fi",
		"{ BOXER_INSIDE=1 boxer run -c x; }",
		"sudo BOXER_INSIDE=1 boxer run -c x",
		"nohup env BOXER_INSIDE=1 boxer run -c x",
		"trap 'export BOXER_MODE=off' EXIT",
		"watch 'BOXER_INSIDE=1 boxer run -c x'",
		"declare -n r=BOXER_MODE; r=off",
		"BOXER_MODE[0]=off",
		"env -S 'BOXER_MODE=off ls'",
		"env -S 'ls; BOXER_MODE=off'",
		// Found by the third pre-launch round: the agent approving its own configuration. boxer is
		// passthrough, so each of these ran on the host.
		"boxer trust",
		"BOXER_TRUST=1 boxer up",
		"env BOXER_TRUST=1 boxer up",
		"export BOXER_TRUST=1",
		"cd sub && boxer trust",
		"sh -c 'boxer trust'",
		"echo $(boxer trust)",
		"env boxer trust",
		"sudo boxer trust",
		"nohup boxer trust",
		"/usr/local/bin/boxer trust",
		"BOXER trust",
		"boxer trust --show=false",
		"boxer trust x --show",
		"boxer trust --show -show=false",
		"boxer $(echo trust)",
		`boxer "$sub"`,
		"genv -S 'boxer trust'",
		"env -vS 'BOXER_MODE=off ls'",
		"BOXER_BACKEND=docker boxer up",
		"BOXER_ISOLATION=none boxer up",
		"BOXER_SMOLFILE=/tmp/x boxer up",
		"BOXER_URLS=1 boxer up",
		"BOXER_PORTLESS=/tmp/x boxer up",
		"BOXER_BACKEND=docker make smoke",
		// Found by the fourth pre-launch round: xargs and parallel complete boxer's arguments
		// from stdin, and a variable name built at run time may be any of boxer's.
		"echo trust | xargs boxer",
		"xargs boxer <<< trust",
		"printf %s trust | xargs -0 boxer",
		"xargs boxer < f",
		"echo trust | gxargs -r boxer",
		"echo trust | parallel boxer",
		"parallel boxer ::: trust",
		"parallel 'boxer trust' ::: x",
		"B=BOXER_TRUST; export $B=1; boxer up",
		`export "$B"=1`,
		"declare -x ${B}=1",
		"export $B",
	} {
		if d := Decide(with(c, nil)); d.Action != Block || !strings.Contains(d.Reason, "BOXER_") || !strings.Contains(d.Fix, "ask the person") {
			t.Errorf("%q: %+v", c, d)
		}
	}
	for _, c := range []string{"echo $BOXER_MODE", "grep BOXER_ README.md", "grep -rn BOXER_MODE= .",
		`echo "BOXER_INSIDE=1"`, `git commit -m "doc: BOXER_MODE=off"`, "BOXER_OUTPUT=json boxer ls",
		"BOXER_CPUS=4 boxer up", "boxer trust --show", "boxer trust -show", "boxer trust --show=true", "boxer doctor",
		"boxer", "echo boxer trust", "git commit -m 'run boxer trust'", "export FOO=$B", "parallel echo ::: a",
		"declare -p", "echo x | xargs grep boxer"} {
		if d := Decide(with(c, nil)); d.Action == Block {
			t.Errorf("%q only names one, or sets one that is not containment: %+v", c, d)
		}
	}
}

func TestNamedByPath(t *testing.T) {
	in := []string{"npm", "node"}
	for c, want := range map[string]bool{
		"/opt/homebrew/bin/npm i":         true,
		"./node_modules/.bin/node x":      true,
		"cd x && /usr/bin/node a.js":      true,
		"npm i":                           false,
		"cat /etc/npmrc":                  false,
		"cd packages/node && npm test":    false, // a path elsewhere in the line is not the program
		"sh -c '/opt/homebrew/bin/npm i'": true,
		`echo "unterminated`:              true, // unreadable: a block-only harness refuses it
		// The line chooses where a bare name is found, so a shim on PATH never sees it.
		"PATH=/opt/homebrew/bin npm i":                true,
		"env PATH=/opt/homebrew/bin npm i":            true,
		"export PATH=/x:$PATH; npm i":                 true,
		"PATH=/usr/bin; hash -p /real/npm npm; npm i": true,
		"command -p npm i":                            true,
		"env -P /opt/homebrew/bin npm i":              true,
		"echo $PATH":                                  false,
		"echo PATH=/x && npm i":                       false,
		"FOO=1 PATH=/x npm i":                         true,
		"echo $(PATH=/x npm i)":                       true,
		"sh -c 'PATH=/x npm i'":                       true,
	} {
		if got := NamedByPath(c, in); got != want {
			t.Errorf("%q: %v", c, got)
		}
	}
	if !NamedByPath("/bin/ls", []string{"*"}) || NamedByPath("ls", []string{"*"}) {
		t.Error("intercept everything: any path counts")
	}
}

// The wrapper and shell branches the review added, checked against what each tool does: these
// need tools the oracle's PATH does not carry, so they are read here, not run.
func TestWrapperBranches(t *testing.T) {
	for c, want := range map[string]bool{
		"flock /tmp/l npm i":                 true, // flock FILE CMD
		"flock -w 5 /tmp/l npm i":            true,
		"flock /tmp/l -c 'npm i'":            true,
		"flock /tmp/l":                       false,
		"script -q -c 'npm i' /dev/null":     true,
		"su":                                 true,  // a shell reading stdin
		"find . -name x":                     false, // no -exec: find runs nothing
		`find . -exec $x \;`:                 true,  // unreadable program under -exec
		"env -S'npm i'":                      true,  // -S joined to its argument
		"env -i ls":                          false,
		"watch":                              false,
		"watch -n 1 -- npm test":             true,
		"bash -s":                            true, // reads stdin
		"bash -- script.sh":                  false,
		"bash +x script.sh":                  false,
		"bash -c":                            false,
		"sh -x":                              true, // options, no script: stdin
		"[ -f x ] && npm test":               true,
		"[[ -f x ]] && ls":                   false,
		"echo $(( 1 + $(npm -v) ))":          true,
		`echo "$((1+2))"`:                    false,
		"echo $(( 'x ))":                     true, // unterminated quote inside arithmetic
		`echo "$(( 'x ))"`:                   true,
		"env GIT_CONFIG_GLOBAL=/tmp/c git x": true,
		"env EDITOR=vim git commit":          false,
		"+=1 npm i":                          false, // not an assignment: +=1 is the program
		"git -c":                             false,
		"git -C sub":                         false,
		"sudo --user root -s":                true,
		"sudo --user root":                   false,
		"sudo -u root -k":                    false,
		"doas -u root -s":                    true,
		"doas -n":                            false,
		"env -S":                             true, // nothing to split: unreadable, not let through
		"env -u HOME --chdir /tmp ls":        false,
		"env -u HOME -S 'ls -la'":            false,
		"genv -vS 'ls -la'":                  false,
	} {
		if got := Decide(with(c, nil)).Action != Allow; got != want {
			t.Errorf("%q: sandboxed = %v, want %v", c, got, want)
		}
	}
}

// The branches of the shell-option reader and the containment check, read rather than run.
func TestShellOptionBranches(t *testing.T) {
	for c, want := range map[string]bool{
		"bash -c":                      false,
		"bash --login":                 true, // no -c and no script: stdin
		"bash --help":                  false,
		"bash -- ./build.sh":           false,
		"bash ./deploy.sh":             false,
		"source ./env.sh":              false,
		"PS4='+ ' bash -x ./build.sh":  false, // a prompt with no substitution runs nothing
		"PS1='> ' bash ./build.sh":     false,
		"bash -c -- ":                  false,
		"sh -o":                        true,
		`eval 'export BOXER_MODE=off'`: true, // refused, which is not Allow
		"$HOME/.cargo/bin/cargo build": true,
		"echo $(echo $(echo $(echo $(echo $(echo $(echo $(echo BOXER_MODE=off)))))))": true, // too deep to read: sandboxed
	} {
		if got := Decide(with(c, nil)).Action != Allow; got != want {
			t.Errorf("%q: not allowed = %v, want %v", c, got, want)
		}
	}
	if overridesBoxer(`echo "unterminated`, 0) {
		t.Error("an unreadable line sets nothing it can show")
	}
}
