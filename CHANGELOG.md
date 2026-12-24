# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.7.0] - 2026-12-24

Run `boxer install <agent>` again in each repository and commit the result: the hooks themselves have
changed. Codex then asks you to trust them once more, with `/hooks`.

### Added
- **`boxer restore` brings back uncommitted work that a command destroyed.** boxer now copies changed and untracked
  files out of the worktree before each command, `rm -rf src` and an agent's `git checkout .` included, and keeps them
  for a week, also when the worktree is deleted. Files git ignores, such as `.env`, are not copied. It adds about 7 ms
  to a command in a small repository; `snapshots = false` turns it off. The copies are your source code, readable
  only by you, in boxer's state directory.
- `boxer doctor` counts snapshots and smolvm's disk seeds in its storage line.

### Changed
- **A repository's hooks refuse commands where boxer is missing.** They used to fail, and Claude Code and
  Codex then ran the command on that person's machine. Now the agent is told how to install boxer, or to
  start with `BOXER_MODE=off` to go without. Hooks from `--user` and from the plugins are as they were.
- **`boxer verify` warns when a commit changes its own check**: its task, `setup`, image or environment is
  not the one in the branch it is verified against. The receipt has it as `changed_settings`. The result
  and the exit code are as before.
- Agents are told to reach a server from a command at `http://127.0.0.1:<its port>`, and that `boxer url`
  is for a browser and the host. A command that fails on the host's address is told the right one.
- **A worktree keeps the strictest settings it has had.** Narrowing or deleting `boxer.toml`, or checking out
  a commit from before it, used to bring back the defaults without a word, and `cat ~/.ssh/id_ed25519` then ran
  on the host. boxer now keeps `intercept`, `passthrough`, the network mode and `hook_permission` as they were,
  and says so, until a person runs `boxer trust`. Switching to a branch with a weaker `boxer.toml` asks too.
- **With `intercept = ["*"]`, `git` and the shell no longer open files outside the worktree** for a line that
  stays on the host: `git log > ~/x`, `git diff --no-index`, `--output`, `commit -F`. Such a line is refused.
- A new page, [Leave an agent running](https://github.com/BarakChamo/boxer/blob/main/site/content/docs/use/unattended.mdx).

### Fixed
- **Deleting a cached image frees all of its disk space.** smolvm keeps a ready-made disk for each one, which `boxer gc`
  left behind. Those left by earlier versions stay; the
  [`boxer gc` reference](site/content/docs/reference/cli.mdx) says how to remove them.
- With `sandbox_git`, a Claude Code session that began before the setting was approved ran the repository's git
  hooks on the host. They now run in the sandbox.
- After an agent sets a program in git's configuration, such as `core.editor`, the refusal gives the command
  that takes it out again.
- A failed read of a file under a dot-directory of the home directory no longer suggests copying it into the
  worktree.
- `boxer up --recreate` of a sandbox from boxer 1.4 no longer says its own port is another process's when the
  backend is slow to give it up.
- A `boxer verify` that ends in an error keeps the earlier result for that commit, `--markdown` says which
  settings were held back, and a refused one names a worktree that exists and the commands that approve it.
- The receipt's `image_id` is the image that ran, with `image_setup` done.
- Hints say `boxer trust --repo` when the repository already has the setting and boxer holds it back.
- `boxer trust` says when the sandbox needs `boxer up --recreate`.
- `boxer doctor` warns about an agent that is only partly installed, and no longer says that docker and
  podman repeat `image_setup` for every worktree.

## [1.6.1] - 2026-12-24

If you use Copilot CLI, run `boxer install copilot --user` again after upgrading. If you use DSH or
Paperclip, follow the steps below: without them an agent's commands run on the host.

### Fixed
- **DSH ran every command on the host.** DSH 0.3 no longer installs the bridge that runs boxer's hooks, and
  only prints a warning. `boxer install dsh` and the setup page now say how to add it. If you use DSH, do that.
- **Paperclip's new runner does not load boxer's hooks**, so commands run on the host. The Paperclip page now
  says to use its `legacy` runner, which does.
- **Copilot's `boxer_run` could work on the wrong repository.** Where `GITHUB_WORKSPACE` is set, Copilot
  starts MCP servers there, whatever folder it works in itself. Run `boxer install copilot --user` again.
- A signal that reached the npm launcher just as it started boxer ended the launcher and left boxer running.
- The CI page says how to let Gemini CLI pass `BOXER_TRUST` to boxer in GitHub Actions.

## [1.6.0] - 2026-12-24

1.5.0 was never published, so this release also carries everything under 1.5.0 below. It adds to stable
contracts, so it is a minor release under [docs/release.md](docs/release.md). Upgrading from 1.4.2: run
`boxer trust` once in each repository (or `boxer trust --repo`; in CI, `BOXER_TRUST=1`), run
`boxer install opencode` again if you use OpenCode, and `boxer up --recreate` where a second harness is
to run inside the same sandbox.

### Added
- **unkernel backend (experimental).** `backend = "unkernel"` runs each sandbox on a Linux kernel
  compiled to WebAssembly, in a Node process: a kernel per sandbox and the egress allowlist, with no
  hypervisor, daemon or root. It is slow at compute, boots only Alpine or Debian, and its guest
  programs crash now and then. See [Backends](site/content/docs/backends.mdx).
- `boxer init` writes a starter `boxer.toml` for the lockfile it finds and the backend that is
  installed; `--print` shows it. It never overwrites a file.
- `hook_permission` and `network.enforce_sni` configuration keys.
- composer and mix projects are detected, and `gradlew` and `mvnw` count as `gradle` and `mvn`.
- `doctor` names a smolvm version outside the range boxer is tested with, and a session is told which
  of the project's tools still run on the host.
- `install.sh` checks the release's signature when `cosign` is on `PATH`.

- **Lines that mix both sides are taken apart.** `npm test && git commit -m x && git push` used to go
  to the sandbox whole and fail at the first `git`. Now `npm test` runs in the sandbox and git on the host,
  as typed, so the harness's own rules still apply to it. A line that cannot be divided safely is refused
  with its parts named, or stays whole when it needs nothing from the host.
- `sandbox_git`: git works in a linked worktree's sandbox, what it commits comes back, and the
  repository's git hooks run in the sandbox instead of on the host.
- `mount_at = "host"` mounts the worktree at the path it has on this machine.
- A command that fails for want of a program or file that is only on this machine says so, with a fix.
- **`setup_inputs`: a new worktree starts in under a second.** boxer clones what `setup` made in an earlier
  worktree with the same inputs, copy-on-write, and skips `setup`. With 350 MB of `node_modules`, `up` went
  from 11.4 to 0.4 s on docker and from 25.1 to 0.65 s on smolvm. `boxer init` writes it.
- docker and podman keep the result of `image_setup` as an image, so it runs once per host, as on smolvm.
- **A harness that stops calling boxer's hooks is noticed.** Its MCP server warns the model, and `status` and
  `doctor` warn you, instead of commands running on the host in silence. A nightly job runs the newest release of
  seven harnesses against boxer.
- `boxer init` sets a minimum age of three days for new releases in npm projects.
- **`boxer verify` runs the tests on the commit, not on the agent's worktree.** In a new worktree and sandbox, both
  removed after; `--with origin/main` tests what merging would give. It keeps a receipt, and `--markdown` prints it
  for a pull request.
- **`boxer trust --repo`** approves the configuration for every worktree that starts from the default branch. Until
  now each new worktree waited for a `boxer trust` of its own.
- `boxer init` writes a `test` task when the project names its tests.
- `boxer install paradev` and `boxer install codex-app` have those apps create the sandbox with a worktree and
  remove it with the worktree.

### Changed
- `boxer init` writes `intercept = ["*"]`, `mount_at = "host"` and `sandbox_git = true`: everything but
  `git`, `gh` and `ssh` runs in the sandbox. Existing configurations are not changed.
- **Inside mode mounts only the harness it launches.** A sandbox made for one harness refuses another
  with cause `HARNESS_NOT_MOUNTED` and `fix: boxer up --recreate`, where it used to hold every
  installed harness's credentials.
- docker and podman sandboxes run with `--pids-limit 4096` and without `NET_RAW`, so raw-socket tools
  such as `tcpdump` fail there.
- `boxer run` in a sandbox that is already running no longer asks smolvm or docker about it first:
  27 to 18 ms on smolvm, 53 to 36 ms on docker. The benchmarks are measured again with it.
- A missing backend's fix names another one that is installed.
- Built with Go 1.26.12, which clears three standard-library vulnerabilities that `govulncheck` reports.

### Fixed
- **Several worktrees starting at once on smolvm could fail with `CREATE_FAILED`**, about one in five when each was
  the first to use a cached environment. boxer now waits and tries again.
- **A worktree deleted and made again at the same path kept a dead sandbox.** Every command in it failed, and
  `boxer up` said it was running. It now gets a new one.
- **Alpine 3.25 images could install nothing on smolvm.** They fetch from `cdn.alpinelinux.org`, which the
  `alpine` preset left out.
- `boxer install all git` and `boxer install conductor claude-code` left out all but the first name.
- **A run right after another could read old files.** For up to 60 ms on smolvm and on docker for Mac, and
  up to a second on unkernel and Apple `container`, the sandbox still saw a file as it was before the host
  changed it. A run that follows another within that time now waits it out, or drops the cache.
- **OpenCode 2 ran every command on the host.** It does not load plugins written for OpenCode 1, and
  says so only in its log. The plugin now works in both. Run `boxer install opencode` again;
  `doctor` warns about the old file.
- Claude Code offered `boxer_run` only after a tool search, so tool mode could start with a refused
  shell command. The tool now asks to be listed from the start.
- The Codex setup note left out `--trust`, without which `codex exec` ignores the project's hooks.
- `gc` deleted the sandboxes of a worktree on an unplugged drive. It keeps them for a week.
- `install` and `uninstall` could overwrite or remove files boxer did not write.
- The git hook ran on every checkout; it runs only when a worktree is created.
- A capsule's patch left out untracked and binary files.
- The npm launcher did not pass signals on, so a stopped `boxer` left its command running.
- An allowed host that did not resolve during `up` stayed unreachable for the sandbox's life. boxer
  retries it, and says which hosts were left out.
- yarn's cache was mounted where yarn does not look for it.
- Messages from `prep` and from creating a sandbox could garble each other in what the MCP server returns.

## [1.5.0] - 2026-10-08

Fixes from five rounds of pre-launch testing of 1.4.2 against real smolvm, docker, podman and Apple
container, each finding reproduced and covered by a test that fails without the fix. This release
adds to stable contracts (a flag, JSON fields, causes, exit codes), so it is a minor release under
[docs/release.md](docs/release.md). Upgrading: approve each repository's configuration once more
with `boxer trust` (or set `BOXER_TRUST=1` in CI).

### Added
- `boxer down --volumes` deletes this worktree's named volumes, even after its sandbox is gone;
  `down --json` reports `volumes_removed`.
- `status --json` reports `drift`: settings fixed at create time that `boxer.toml` has since
  changed. `up`, `run` and `status` warn about them with `fix: boxer up --recreate`.
- `gc --json` and `gc --dry-run` report what smolvm left behind (`leftover` rows): pack machines,
  boot processes and machine directories no listing shows.
- Causes `INTERRUPTED` (boxer was signalled during provisioning; exit 130 or 143) and
  `UNTRUSTED_CONFIG` (a held-back backend whose fallback is not installed), and `CONFIG_INVALID`,
  `BACKEND_UNAVAILABLE` and `NO_SUCH_SCOPE` on more commands, and `LOCK_FAILED` when a scope's
  lock cannot be taken.
- `boxer trust` is listed in `boxer --help`, and `trust --show` says whether the configuration is
  approved.

### Changed
- **Approvals must be given again.** The trust digest covers more keys, and approvals are kept per
  worktree, so a configuration approved under 1.4.2 is held back until `boxer trust` runs once more.
- Only what a repository's `boxer.toml` or `devcontainer.json` adds is held back. Your own
  `~/.config/boxer/boxer.toml` and `BOXER_*` variables never are.
- The hook refuses a tool call it cannot read (empty, truncated or non-JSON input; a command, tool,
  event or `cwd` of the wrong type), where 1.4.2 allowed it. A harmless type change, such as a
  numeric session id, is still read.
- On Kimi and DSH, which have no rewrite hook, an intercepted program under another name (`pip3`)
  or started by a runner (`poetry run python`) is refused, since a PATH shim never sees it.
- `boxer.toml` refuses values it used to misread: unknown memory units (`4BIG` meant 4G), negative
  timeouts, a zero `ready_timeout`, unsafe `mount_at` paths, port 0, and duplicate or overlapping
  host ports. A repository `boxer.toml` or `devcontainer.json` that links outside its repository
  is refused.
- A program the sandbox does not have exits 127, and one it cannot execute 126, on every backend,
  with one `boxer:` line instead of the runtime's. Interrupting `run` or `up` exits 130 or 143.
- `up` waits for `ready` again after a `NOT_READY`; `run` does not.
- `pkg/boxer.Open` returns a configuration that does not load as a `*boxer.Error` with cause
  `CONFIG_INVALID`.
- `gc --json` always includes `stopped`; refusals leave out empty `scope` and `worktree` lines.
- `boxer trust --show` names the host variables and the held values, and exits 1 while approval is
  pending. An agent cannot approve: the hook refuses `boxer trust` (but not `--show`) and setting
  `BOXER_TRUST`, `BOXER_BACKEND`, `BOXER_ISOLATION`, `BOXER_SMOLFILE`, `BOXER_URLS` or
  `BOXER_PORTLESS` on a command line, and boxer's messages tell an agent to ask the person.
- More values are refused at load: a task `timeout` of zero or less, a `network.dns` that is not an
  address, a relative mount target, an `image` with whitespace, a malformed task name, and a
  `boxer.toml` or `devcontainer.json` that is not a regular file or is over 1 MB.
- An unknown `BOXER_OUTPUT` warns; `pack ls` prints times in UTC.
- A task that reaches its `timeout` exits 124, as timeout(1) does, says so, and its command is
  stopped in the sandbox. `image = "-"` is refused. `allow_hosts` and `allow_presets` are held back
  only under `network.mode = "allowlist"`, where they have an effect. `ls --json` prints nothing
  when a backend does not answer.

### Security
- Built with Go 1.26.11, which fixes the standard-library vulnerabilities `govulncheck` reports
  for 1.26.6 in `net/http`, `net/textproto` and `crypto/tls`, and the two it reports for 1.26.9
  in `net/http` (GO-2026-6859) and `crypto/x509` (GO-2026-6809).
- **Trust is applied before anything reads the configuration.** A refusal carried keys the guest
  wrote: `mode = "off"` beside an unresolvable scope or `require_worktree = "require"` let
  intercepted commands run on the host without `boxer trust`. `telemetry.path`, the shims, `logs`,
  `watch` and `gc` read the unapproved configuration too.
- More keys are held back until approved: `network.ports`, `network.dns`, `backend`, `isolation`,
  `integration = "inside"` (which mounts the host's harness credentials), `cache`, `smolfile`,
  `[urls]`, `telemetry.endpoint`, `enforcement = "hook"`, a shorter `idle_timeout` and a smaller
  `packs_keep_last` (which would evict other repositories' packs), and every devcontainer
  `${localEnv:NAME}`: in any form but `"NAME": "${localEnv:NAME}"` it put any host variable into
  the guest. Until approved, a held host variable resolves as unset.
- Test reports (`[results] auto`, a task's `junit`) are read only from inside the worktree.
- `boxer integrations` no longer writes anything; with `CLAUDE_CONFIG_DIR`, `CODEX_HOME` or
  `COPILOT_HOME` set it wrote boxer's hooks into the real files.
- The command reader:
  - reads passthrough `git` and `ssh` for the program they are told to run. A git key or variable
    that names a command (editor, pager, ssh command, fsmonitor, credential helper, filter, diff or
    merge driver, `!` alias, in any letter case: `Alias.x='!npm i'` got past the 1.4.2 check) is
    read as one, through `-c`, `git config` and `GIT_*` variables. Keys and options it cannot
    follow (`include.path`, `--config-env`, `rebase -x`, `bisect run`, an unknown global option
    such as the `--attr-source` that hid a later `-c`), `ssh -o ProxyCommand=`, `LocalCommand=`
    and `-F` are sandboxed.
  - matches intercepted programs by their versioned and alias names (`pip3`, `python3.12`,
    `node22`, `nodejs`, `go1.22`, `uvx`, `pnpx`, `yarnpkg`, `gmake`, `cargo-*`, `corepack`), and
    reads runners (`mise exec`, `poetry run`, `bundle exec`, `aws-vault exec`, `watchexec`,
    `parallel`, debuggers) for the program they start: `poetry run python` is sandboxed,
    `poetry run black .` is not.
  - sandboxes a shell or `source` reading its script from stdin (`sh /dev/stdin <<< 'npm i'`), a
    prompt variable with a substitution (`PS4='$(npm i)' bash -x`), non-POSIX shells with or
    without arguments (`echo 'npm i' | pwsh`), `proot`, Copilot's PowerShell commands, and
    `FOO+=1 npm i`.
- The security page says plainly that interpreters and schedulers boxer does not intercept
  (`perl -e`, `osascript`, `expect`, `at`, `tmux send-keys`) run on the host, with what they start,
  and so do the programs task runners (`just`, `task`, `turbo`, `nx`) start.
- **An agent could approve its own planted configuration** by running `boxer trust` or
  `BOXER_TRUST=1 boxer up`, which the hook let through as passthrough.
- The reader also catches `env -S` in every spelling (and under `genv`), `rsync -e`/`--rsh`/
  `RSYNC_RSH`, `hash -p`, bare `sudo -s`/`-i`, `su` and `doas -s`, and `xvfb-run`,
  `dbus-run-session`, `sem`, `ccache`, `distcc`, `perf` and `toybox`. `command -v` and harmless
  git keys (`url.*.insteadOf`, `remote.*.url`, `submodule.recurse`, `merge.tool`,
  `core.hooksPath=/dev/null`) stay on the host.
- `auto_reclaim`, a shorter `reclaim_every` and `prep.target` are held back until approved, and so
  are a repository's local-path `image` (which smolvm boots as a host directory) and a lower
  `min_free_gb`.
- Approval cannot reach `boxer` through `xargs` or `parallel`, nor be set through a variable whose
  name is built at run time, and `boxer trust` shows and approves the same read of the
  configuration. The held-back refusal and warning send an agent to the person, and the skill
  says approval is the person's.
- **Round five, trust:** a repository could undo the operator's `intercept_also` (so `terraform`
  ran on the host), boot a host `.tar`/`.tgz` archive as its image, and turn the disk check off
  with `min_free_gb = nan`, all without approval; and `boxer trust` showed a devcontainer mount or
  port with `${localEnv:...}` resolved empty while approving the host's value. Each is now held
  back or refused, and `trust --show` writes `${localEnv:NAME}` where a host value goes.
- `gc` reclaims only build tags this state directory recorded building; it deleted any `boxer-*`
  tag it had no record of, other boxers' and other test runs' included.
- `shim install` never replaces or writes through a file it did not write, such as an installer's
  symlink to the real program or your own `npm`, and prunes only its own shims.
- A FIFO or other special file as `boxer.toml`, `devcontainer.json` or a test report hung boxer,
  the hook included; the file boxer checks is now the one it reads. Test-report patterns that are
  absolute or contain `..` are refused before matching, so a warning no longer lists host paths.

### Fixed
- The documented docker CI job runs again: a held-back network on docker or podman is `off`, not
  a refused `allowlist`.
- `capsule new` writes the patch for a dirty worktree again; 1.4.2's git hardening made `git diff`
  fail on git 2.50, silently.
- `boxer run` no longer hangs on smolvm when stdin is `/dev/null`, as it is under most agents.
- Interrupting `run` stops the command in the sandbox on every backend; on Apple container it hung.
  Interrupting setup stops it in the sandbox, and it runs again on the next command.
- `up --recreate` and `--rebuild` check the backend can make the new configuration and get its
  image before deleting the sandbox; one that cannot leaves the sandbox as it was.
- An interrupted create or image cache leaves no smolvm machine, directory, staging directory,
  boot process or pack lock. `down` and `gc` reclaim ones earlier releases left, including the
  `_boot-vm` processes smolvm leaves for a deleted machine.
- A changed `setup` list runs on the next command; a changed `start` list says `boxer restart`.
- Drift is reported only when a setting changed, not its spelling or order.
- `down`, `stop` and `rm`, by name or by filter, report an unavailable backend with
  `BACKEND_UNAVAILABLE` and a fix that names the runtime this machine has (OrbStack, Docker.app,
  colima) and a `DOCKER_HOST` or `CONTAINER_HOST` that points elsewhere. podman no longer reports a
  missing program as podman not answering.
- Rebuilds no longer leak image tags on any backend, and run records name the full tag.
- A devcontainer `remoteUser` created by `onCreateCommand` works; a missing one is named.
- `boxer-bash` works when stdin is not a terminal, as harnesses run it, on docker, podman and
  Apple container.
- `boxer install` and `uninstall` edit JSON in place, keeping key order, indent, line endings, BOM
  and number precision; a refusal or failed write leaves every file of every harness named as it
  was. A user hook that mentions boxer is kept, an older AGENTS.md section is refreshed, a disabled
  git hook is not enabled, JSONC and a Codex `config.toml` it would break are refused with a fix,
  a symlinked settings file is edited at its target, and boxer groups older releases left on
  other events are removed.
- `boxer integrations` reports each harness by its own entries in the current worktree, and finds
  the git hook where git runs it. Under husky 9, `boxer install git` writes `.husky/post-checkout`,
  and the documented husky snippet no longer fails on `git checkout -- file`.
- smolvm failures report smolvm's own error lines rather than its last progress line. The MCP
  server answers an oversized request with an error and keeps serving.
- Error lines: `NO_SUCH_TASK` points to `boxer tasks` (or a `[tasks]` table), a bare repository is named as one, a host
  port clash names the port, `run -c` without a line prints run's usage, `shim install --harness`
  takes `claude-code` and `gemini-cli`, and `gc` says when it has nothing to reclaim.
- `evals/smoke.sh` keeps its state apart from the host's: its exit trap ran `boxer down --all`,
  which deleted every boxer sandbox on the machine, and its `gc --all` cells reaped the
  operator's stopped sandboxes and packs. Those cells now skip by name on a host with others.
- **Round three, lifecycle:** an interrupted `up` deletes the sandbox it had begun, always prints
  an `INTERRUPTED` refusal, and leaves no machine or boot process holding its ports; `down` ends a
  sandbox's leftover boot process even when smolvm no longer lists it; `up --recreate` keeps the
  sandbox when a fixed host port is in use, and every backend refuses a busy host port before
  creating; a failed command names only the egress refusals it caused; smolvm reports a program it
  cannot execute as 126; the stop after an interrupt is bounded, and a second signal ends boxer.
- **Round four:** one-to-one port ranges and IPv6 forwards work again (1.5.0's port check refused
  them), a port held through a wildcard listener counts as busy, every backend checks host ports
  before creating, and `up --recreate` stops a running sandbox only when it cannot otherwise tell
  which ports it holds. A signal during start services or the ready wait exits 130 or 143 with an
  `INTERRUPTED` refusal, deleting only a sandbox the command created; interrupting a `build`
  cancels the builder and drops its tag, and `gc` reclaims leftover build tags. `fork --prepare`
  relaunches services. A missing runtime is reported as not installed; `gc`, `url` and `watch`
  report an unavailable backend with a cause and fix. Repeated egress refusals are named, and a
  preset and its own hosts are not drift.
- Two boxers with different state directories, such as a hook and an MCP warm-up whose harness
  strips `XDG_STATE_HOME`, no longer provision the same sandbox at once: a lock under the user
  cache directory keeps them apart. One's start used to end the other's boot with SIGTERM.
- Install refuses values of the wrong type rather than dropping them, a FIFO no longer hangs
  install or `integrations`, rollback removes a file it created through a dangling symlink,
  `install conductor` writes the shims it names, and only boxer's own dialect names count as its
  hooks.
- **Round five, lifecycle:** an interrupted create on smolvm is removed reliably and a later `up`
  takes over one left half-made; interrupting a create that adopted another boxer's sandbox no
  longer deletes it; `up --recreate` and `down` then `up` on docker wait for the old sandbox's
  ports instead of failing about half the time, and a foreign `[::]` holder keeps the sandbox.
  `url`, `status` and MCP report a forward on the address it names (`[::1]`). smolvm refuses an
  addressed forward as `UNSUPPORTED` (it cannot bind one) and its argument errors are shown. Fork
  children report no ports. The warning about a sandbox left on a previous backend lasts until it
  is removed. Locks fall back to a per-user directory and fail as `LOCK_FAILED`; task timeouts
  return within the documented grace.
- Install and shims: `shim install` is transactional, never writes through or waits on its marker
  file, and prunes only unedited shims; uninstall keeps `null` and non-command hook entries;
  `install` refuses to write through a symlink to a missing file; JSON indent and line endings and
  TOML line endings are kept more faithfully.
- `--json` refusals keep `error.scope`, empty when no scope resolved, as 1.4.2 printed it. MCP
  answers `null`, `{}` and non-object requests with -32600 and refuses an unknown task as
  `NO_SUCH_TASK`.
- `boxer run --tty` gives the guest a terminal again when the host has one; 1.5.0's guest-terminal
  fallback for `boxer-bash` had taken it from every interactive run. `boxer-bash` falls back to `sh`
  on an image without bash.
- A plain `up` after a Dockerfile edit names the image the sandbox actually runs and says to
  `--rebuild`; `up --recreate` with `build` keeps the image it just built.
- Fixed port forwards appear in `status --json`, `boxer url` and MCP `boxer_status`.
- No drift warning for another spelling or order of the same ports, mounts or hosts, for memory in
  other units, or for `network.dns` where the backend ignores it.
- Install and uninstall: rolling back through a symlinked file keeps the target's mode and puts a
  removed link back; a rollback restores directory modes; husky 9 hooks without an executable bit
  are accepted; boxer's section in a CRLF AGENTS.md is found; a file's missing final newline is
  kept; `shim install DIR --harness` honours the flag; a multi-harness refusal's fix repeats the
  whole command; in a linked worktree `integrations` reports Codex from the main repository.
- MCP: a relative `cwd` is taken from the worktree, a batch gets `-32600`, and runs include the
  JUnit summary. `capsule replay` compares hosts with presets expanded. A docker context other than
  the runtime's own is named in the fix when docker does not answer. The MCP tests no longer
  re-execute their own binary, which left a directory behind on every run.
- The release gate's skill validator is `skills-ref` from PyPI; `@agentskills/skills-ref` does not
  exist on npm, and CI hid the failure. Several tests that failed only on a loaded host under
  `-race` wait long enough now.

## [1.4.2] - 2026-10-08

Fixes from the third through sixth full reviews, each finding reproduced or covered by a test.

### Security
- **Trust on change.** Code in the sandbox can rewrite the worktree's `boxer.toml` and
  `devcontainer.json`, which boxer reads on the host. The keys that reach the host — `prep`,
  `mounts`, `build`, `mode`, `enforcement`, `passthrough`, `intercept`, `secrets`,
  `env_passthrough`, `network`, `on_sandbox_unavailable`, `telemetry.path` and `[harness.*]` — are
  held back until a person approves the configuration with `boxer trust`. The sandbox still runs
  with boxer's defaults meanwhile. `BOXER_TRUST=1` approves everything, for CI.
- boxer's own `git` runs with `core.fsmonitor`, hooks, the pager and external diff turned off, so a
  `.git/config` written from the guest cannot run a command when boxer reads the worktree's state.
- The command reader no longer reads `<<` inside arithmetic (`((x<<N))`, `$((x<<N))`) as a
  here-document, and a comment after a here-document operator no longer swallows the next line.
- The MCP `cwd` cannot escape the server's repository through `<mount>/..`.
- `intercept = ["*"]` stays a wildcard when `intercept_also` adds a name; before, `terraform` ran
  on the host.
- A bare or `/proto` port forward binds `127.0.0.1`; only an address you write publishes on every
  interface.

### Security (reader, continued)
- A substitution in program position (`$(echo npm) i`, `` `echo npm` i ``, `eval $(...)`) ran npm
  on the host: it left an empty word that was taken for no program at all. Such a name is now
  unreadable, so the line is sandboxed.
- Here-document bodies are read as text, with their substitutions read when the delimiter is
  unquoted; a quote or comment in a body no longer hides the line after it. An apostrophe in a
  commit message written with `$(cat <<'EOF' ...)` is no longer misread either.
- Also caught: `xargs` handing its input to a bare wrapper or shell, a carriage return before `#`,
  upper-case names on macOS (`NPM i`), `env -S` escapes, BSD `script`, the Homebrew `g` tools,
  zsh's `=npm`, `repeat`, `noglob`, `nocorrect`, glob qualifiers, `${(e)...}` and `zpty`,
  `source <(...)`, `BASH_ENV=`, and `git -c alias.x='!...'`.
- The hook no longer lets commands through when it cannot read the directory, Copilot's arguments,
  or a `BOXER_INSIDE` other than boxer's own `1`.
- `boxer_run` runs only in the server's own repository.
- `capsule replay` never applies a capsule's mounts, nor a network wider than the repository's.
- `boxer shell -e KEY=VALUE` passes the value by name, out of the command line.
- The command reader follows `trap` lines, function bodies, `coproc`, `$'...'` quoting, `$(...)`
  inside array indexes (which arithmetic runs, even from a quoted string), `taskset`, `chrt` and
  `busybox`, and long and combined wrapper options (`sudo --user root`, `sudo -Eu root`,
  `env --chdir`, `timeout --signal KILL`). A wrapper option it does not know, or an `alias`, makes
  the line unreadable, so it is sandboxed.
- Setting a containment variable is refused in more forms: `+=`, `printf -v`, `read`, an index,
  a nameref, and after `!`, `if`, `{`, `sudo`, `command`, `builtin`, `trap` and `watch`.
- Kimi and DSH no longer let a line through to the shims when it changes where a name is looked
  up: `PATH=... npm`, `export PATH=...`, `hash -p`, `command -p`, `env -P`.
- Secrets on docker, podman and Apple container are passed by name through the CLI's environment.
  A secret of several lines arrives whole; through the env-file it was cut short, and the runtime's
  error quoted the rest.
- A devcontainer's `"NAME": "${localEnv:NAME}"` becomes a secret instead of being baked into the
  environment pack.
- A harness cache made in one repository is not used by another with a different `image_setup`.
- `intercept`, `intercept_also` and `passthrough` names, `[env]`, `secrets` and `env_passthrough`
  names, `mount_at`, ports and counts are validated; a program name reaches the shims' scripts.
- Claude Code's `Monitor` tool runs shell commands and is now routed through the hook like `Bash`.
  Kimi's `Shell` tool is refused in the same way as its other shell tool.
- `require_worktree` and an unresolved scope refuse a command even under
  `on_sandbox_unavailable = "passthrough"`, and a broken `boxer.toml` sandboxes every command
  rather than none.
- The pi and OpenCode plugins refuse a command when boxer cannot be run or answers with something
  they cannot read, rather than letting it through.
- `user` in `boxer.toml` must be a user name or `uid[:gid]`; it reaches the guest's shell unquoted.

### Fixed
- `boxer shell` could hang when a harness install hit a dropped connection: the install lock is now
  released around the restart it triggers.
- A session or agent id that starts with `--` is quoted in the rewritten command; a repository's
  secret named by both `[env]`/`secrets` and `-e` is passed once.
- A backend that is not answering reaches `up`, `run`, `status` and `restart` with a
  `BACKEND_UNAVAILABLE` cause and a fix, not raw text. `capsule replay` refuses a local-path image.
  `boxer shell` with an unknown harness exits 2. Several wrong fix-lines are corrected.
- A sandbox whose setup was interrupted is set up again by the next command. One whose setup
  failed stays usable, so the agent can find out why, and `boxer up` tries again.
- `pack use` checks the pack before it deletes the sandbox. `down`, `status` and `restart` refuse
  a name given where a flag belongs (`boxer down swift-crab` deleted this worktree's sandbox). A
  two-word name that matches two sandboxes is refused. `rm` with a filter needs `-y` outside a
  terminal, as documented.
- Fork children are not provisioned again on their first command, and a partial fork reports the
  children it made. gc does not judge a sandbox by another repository's rules when its own cannot
  be read.
- The MCP server answers while a `boxer_run` is going, negotiates its protocol version, and runs a
  task by name (`task`), since there is no `boxer` in the guest to run `boxer run --task`.
- A rewritten command carries `--harness` when a `[harness.<name>]` table applies, and quotes the
  session and agent IDs.
- PATH shims outside a repository run their program on the host; shims for programs no longer
  listed are removed; a passthrough program gets no shim; the PATH a shim hands on keeps every
  other entry as written.
- Inside mode installs a harness under the sandbox's lock, creates its config directory so it is
  mounted, and keys the harness cache by `setup` too.
- An invalid program name in `intercept` lists is dropped with a warning rather than failing every
  command; env names may hold anything but `=`, whitespace and control characters.
- `url` on a stopped sandbox, `watch --interval 0`, `integrations add --user NAME`,
  `pack save --harness X NAME`, `backends --probe` with `BOXER_BACKEND` set, and a host command
  ended by a signal (now 128 plus the signal) all do what they say.
- gc judges each sandbox by its own repository's `idle_timeout` and `idle_action`; the sweep a
  command started used that command's, so one repository could delete every other's sandboxes. A
  parent whose fork child is in use is kept, and a recreated sandbox can be reclaimed again.
- `down --scope` and `fork rm` forget the sandbox's state like every other delete, and `stop`
  clears the branchable mark.
- `run --scope <fork child>` no longer runs `prep` and `setup` into the parent's worktree again.
- `--rebuild` with `build` on smolvm drops the cached environment; old image archives are swept.
- A guest deadline runs the command in the foreground, so SIGINT reaches it, and finds children
  whose process name has spaces. The start marker includes the kernel's boot id.
- `boxer run --tty` ends when the guest does; it waited for the next keystroke after the guest had
  exited.
- A runtime CLI ended by a signal is a backend failure, not a command that exited -1.
- docker's pull output is no longer read as a lost race, and only smolvm's last line is taken for
  its own error.
- `boxer_run` output is bounded to its first and last 64 KB. `pkg/boxer` accepts nil streams.
- Installing over an older boxer replaces its hook group rather than adding a second one; an edit
  whose end marker is gone is refused rather than truncating the file; a user-level install with no
  home directory is refused. No state is ever kept relative to the current directory.
- `[harness.claude]` and `[harness.claude-code]` configure the same harness, and an unknown
  harness name is an error. A worktree of a bare repository reads no configuration beside it. A
  devcontainer.json with a byte-order mark loads.
- A sandbox left on another backend after `backend` changed is named when the new one is created.
- Services were never launched again after a sandbox was stopped and started on docker, podman
  and Apple container (idle reclaim, `boxer stop` then `boxer up`): the start marker survived in
  the container's `/tmp`. It now records the boot it belongs to.
- `boxer restart` left a second copy of a service that ignored TERM, and did not wait for a
  service that took a moment to shut down, so the relaunch could find its port still in use. It
  now waits up to 5 seconds for the service and everything it started, then kills what is left.
- A command that timed out on Alpine or busybox left its children running; on an image with no
  `timeout` it had no deadline in the guest at all. Both now end the command's whole process tree.
- Services launch without `nohup`, which some minimal images lack.
- `boxer gc` no longer stops or deletes a sandbox a command is provisioning, and the command that
  starts the sweep marks its sandbox used first.
- Packs are written aside and moved into place whole, so another worktree never boots a half-written
  one. gc skips a pack a create is using, and `boxer pack save` and the harness cache hold the
  sandbox while they stop it.
- An `auto:` port is never one a stopped sandbox already holds.
- gc keeps URL routes registered in the last hour, which belong to a sandbox still starting.
- Run records and URL routes are written atomically.
- gc keeps the volumes of a missing worktree for 7 days, so a moved repository or an unplugged
  drive does not lose a database. A sandbox with no worktree label is not taken for one whose
  worktree is gone.
- A broken pack saved by name with `boxer pack save` is reported, not deleted.
- `make clean-evals` removes only the evals' own sandboxes.
- `boxer ls`, `stop` and `rm` exit 1 when a backend does not answer, instead of reporting an empty
  host. `down --all` goes on past a sandbox it cannot delete, and `rm --volumes` reports a
  sandbox it removed even when its volumes could not be.
- Scope-bound commands refuse flags they do not read (`restart --scope` restarted the current
  worktree instead), and `install`/`uninstall git|conductor --user` are refused.

### Documentation
- A page for running boxer in CI.
- `down`, `stop` and `rm` rows can carry `error`; gc's `volumes` and `stopped` rows are described.
- `up --json` and `run --json` say which refusals they print as JSON.
- New quickstart platform table and install details, and an allowlist section on what it does not
  cover.

## [1.4.1] - 2026-10-06

Fixes from a full review of 1.4.0 (six reviewers, each finding verified and covered by a test).

### Security
- A line that sets a `BOXER_*` variable is refused by the hook. `BOXER_INSIDE=1 boxer run -c 'npm i'`
  ran on the host, and `export BOXER_MODE=off` would have switched off a persistent shell.
- The command reader also catches `$(...)` inside `$(( ))`, options after `sh -c` (`bash -c -- 'x'`),
  shells reading their commands from stdin (`bash <<< 'x'`, `echo x | sh`), program names that are
  still dynamic (`$x i`, globs, braces), and the wrappers `env -S`, `watch`, `setsid`, `su -c`,
  `script -c`, `flock` and `find -exec`. Each case is checked against a real bash.
- Kimi and DSH, which can only block, let a sandboxed command through on the assumption that PATH
  shims would catch it. They now do so only when shims are on the harness's `PATH` and the program
  is named bare; otherwise the hook refuses with the `boxer run` line.
- Inside mode passed the harness's API keys and tokens as `-e KEY=value`, visible to any local user
  in the process list. They are now passed by name, and the repository's `[env]`, `secrets` and
  `env_passthrough` reach the harness too.
- `boxer down --scope`, `boxer fork rm` and `pkg/boxer` `Stop` and `Delete` refuse a machine boxer
  cannot prove it made, as `boxer rm` does. smolvm's delete cascades to a machine's branches.

### Fixed
- The `post-checkout` hook from `boxer install git` made `git checkout -- file` exit 1. It now
  keeps the hook's own status, refuses to edit a hook in another language, and warns when the
  hook exits before boxer's block.
- `boxer uninstall` keeps the user's own hooks that share a group with boxer's, keeps files another
  installed harness still uses (`.mcp.json`'s server, the shared skill, the `AGENTS.md` section), and
  leaves an `opencode.json` that only holds `$schema` rather than deleting what may be the user's.
- `boxer install`: a block at the very end of a file no longer panics; `{}` is accepted as JSON;
  `&`, `<` and `>` are written as they are; Conductor's settings stay valid TOML, with the
  executable paths above the user's tables; Codex in a worktree of a bare repository no longer
  writes outside it.
- A sandbox create that fails for any reason but a broken pack keeps the shared pack.
- A scope lock whose file the sweep deleted could have two holders. The lock now checks it holds
  the file at the path.
- A long `boxer run` or harness session keeps its last-used time fresh, so idle reclaim no longer
  stops it mid-run. A second harness no longer stops a running sandbox to cache itself.
- Builds are tagged per worktree, so two worktrees building at once cannot boot each other's image.
- `boxer pack save` writes the new pack beside the old one and moves it into place only when it is
  whole.
- smolvm's own failures during a command (`vm not found`, a dropped agent connection) are reported
  as errors, not as the command's exit code. `boxer run` exits 1 when the backend fails, never with
  the backend's own status. smolvm `Delete` of a machine already gone is success.
- Apple `container`: a guest's own `Error: ...` output is no longer taken for the runtime failing.
- docker: a container removed while `boxer ls` or `gc` lists them no longer fails the listing.
- docker and Apple `container`: a `[tasks]` timeout now kills the command in the guest (exit 137)
  instead of leaving it running there.
- Configuration:
  - a devcontainer `build` gives way to a boxer.toml `image` or `smolfile`;
  - a devcontainer command array is quoted word by word;
  - comments are stripped without touching strings;
  - a worktree's own devcontainer wins over the repository's;
  - the build context defaults to the devcontainer's folder, and the legacy `context` key is read;
  - `[harness.<name>]` tables merge across layers;
  - a `BOXER_*` value that does not parse is an error;
  - doctor names the source of nested overrides;
  - a misspelled table (`[netwrok]`) is an error;
  - `cpus`, the durations, `prep.target`, `cache.managers` and `network.ports` are validated;
  - malformed addresses and IPv6 zones in `allow_hosts` are refused.
- PATH shims follow `mode = "off"` and `enforcement = "hook"` or `"audit"`, and run their program
  on the host.
- gc only treats a worktree as gone when it is absent, not when it cannot be read.
- The agent brief said git, gh and ssh always run on the host. A line that also runs an intercepted
  program runs whole in the sandbox, and the brief now says so.
- Docs: inside mode's real boundary (the worktree and harness config are writable from the guest),
  what triggers automatic reclaim, the telemetry example, and several smaller corrections.

## [1.4.0] - 2026-10-06

### Security
- The hook read a command by splitting on `&&`, `||`, `|` and `;` and taking each part's first
  word, so many shapes ran an intercepted program on the host: `true & npm i`,
  `sh -c 'npm i'`, `env npm i`, `sudo npm i`, `timeout 60 npm test`, `if npm test; then`,
  `echo $(npm bin)`, `eval npm test`, and any line that started with `boxer`. It now reads the line
  with shell quoting: separators including `&`, command substitution, `sh -c` and `eval`, common
  wrappers and compound commands. Text in quotes is text, and a line it cannot read goes to the
  sandbox. A test runs every case through a real bash with recording stubs on PATH and requires the
  two to agree.

### Changed
- On smolvm, Apple `container` and podman on a Mac, boxer sets `WATCHPACK_POLLING=true` and
  `CHOKIDAR_USEPOLLING=1` in the sandbox unless `[env]` sets them. Next.js saw none of five edits
  made on the host without it, on all three, and every one with it. `boxer doctor` warns a Next.js
  project that Turbopack has no polling that works there, and the Next.js examples use
  `next dev --webpack`.
- In tool mode, the MCP server sends boxer's brief as its `instructions`, and `boxer_run`'s
  description names what this repository's shell tool refuses. Copilot and Kimi tool-mode cells had
  needed a correction in every recorded run; with this, they passed 6 of 6, against 1 of 6 without.

### Fixed
- The docs said smolvm passes host edits to file watchers. That was measured with chokidar only;
  Next.js's watchers see none of them.
- `boxer restart` on docker under Ubuntu's AppArmor could not stop a service: AppArmor refuses a
  signal from one `docker exec` to a process another started, even as root. It now restarts the
  container when a service will not stop. Found by the Linux smoke suite, which had not run since
  1.1.
- The configuration reference said a line with any passthrough program is not wrapped. A line that
  also runs an intercepted program is wrapped whole, and now says so.

## [1.3.0] - 2026-09-30

### Added
- `network.allow_hosts` accepts addresses, CIDR blocks (`10.0.0.0/8`, IPv6 too) and inclusive
  address ranges (`10.0.0.10-10.0.0.40`), enforced by smolvm as address rules on every port.

### Changed
- A wildcard (`*.example.com`) or a port (`host:443`) in `network.allow_hosts` is now an error at
  load. smolvm accepted a wildcard and then allowed nothing, so a sandbox that looked configured
  could reach none of those hosts. A port was refused by smolvm at create.

### Fixed
- `pkg/boxer` `Delete` also removes the run record, last-used stamp, lock and URLs, as
  `boxer rm` does. It used to delete only the machine.

## [1.2.0] - 2026-09-30

### Added
- `start` services are supervised. A service that exits non-zero is restarted after 1 s, then 2, 4
  and up to 30 s. After five quick crashes in a row, boxer stops and the start log says so.
  `restart = "never"` turns it off. Each restart is a line in `/tmp/boxer-start.log`.
- `boxer restart` stops the `start` services and launches them again without recreating the
  sandbox.
- `volumes = ["name:/guest/path"]`: named directories kept on the host per scope and mounted
  read-write. They survive `rm`, `--recreate` and idle reclaim, and are deleted with their worktree
  by `gc`, or by `boxer rm --volumes`. Tested with Postgres on smolvm, including crash recovery
  after a `kill -9`.
- `idle_action = "stop" | "delete"` chooses what idle reclaim does to a sandbox whose worktree still
  exists.
- `build = "Dockerfile"` and `build_context`. boxer builds the Dockerfile on the host and boots the
  result. docker, podman and Apple `container` build into their own store. smolvm boots a
  `docker save` archive built by the host's docker. devcontainer `build.dockerfile` and `dockerFile`
  now map to it instead of being refused.
- `[network] allow_presets` expands npm, yarn, pypi, crates, rust, go, rubygems, maven, gradle,
  debian, alpine and github into the hosts each one needs.
- `intercept_also` adds programs to the default `intercept` list without restating it. `boxer
  doctor` suggests it for Ruby and JVM projects.
- `boxer uninstall <harness>|all|git|conductor [--user]` removes what `boxer install` wrote. Files
  boxer merged into keep everything else.
- `pkg/boxer`: `ListAll` lists sandboxes on every installed backend, with the new
  `Machine.Backend` field. `Ports` and `URLs` read a machine's forwarded ports and their URLs.
- Smoke cells for supervision, `boxer restart`, volumes, `build`, presets and file watching. File
  watching was measured on each backend. On Apple `container` and on podman on a Mac, host edits do
  not reach inotify, and the troubleshooting guide gives the polling fix.

### Changed
- Idle reclaim now stops a sandbox whose worktree still exists, instead of deleting it. Set
  `idle_action = "delete"` for the 1.1 behaviour.

### Fixed
- The test suite's fake smolvm isolates boxer's state directory itself. A test that used the fake
  without a repository wrote a fake pack into the developer's real pack cache.
- A local image archive on smolvm no longer tries to build a pack at every create. smolvm refuses
  to pack an archive, so each create printed the refusal and paid for the attempt.

## [1.1.0] - 2026-09-29

### Added
- `boxer url --all` and `boxer open --all` list, or open, every running sandbox's servers.
- `boxer watch -A` watches every installed backend, as `ls -A` lists them.
- Image detection for Ruby (`Gemfile.lock`), Maven (`pom.xml`) and Gradle (`build.gradle`,
  `build.gradle.kts`). They win over a `package.json` kept for assets.
- `scripts/linux-smoke.sh` runs the smoke suite on Linux from a Mac, in a throwaway Lima VM with
  nested virtualization, against smolvm, docker and podman installed natively. smolvm on Linux had
  never been run before; it needs `/dev/kvm`, which nested virtualization provides on Apple M3 and
  later. The VM is deleted afterwards.
- Smoke cells: a forwarded port answers on loopback and not on the host's LAN address; the proxy
  boxer started stops with the last route; `gc --all` reports a stopped sandbox and keeps a running
  one.

### Changed
- `boxer capsule inspect --json` uses the manifest's snake_case field names, like every other
  `--json` shape. It is new since 1.0.
- The documentation site and READMEs were reorganised around setup paths: one page per agent and
  per orchestrator, a Quickstart, pages for Docker users and for people coming from their own
  scripts, and a comparison with the alternatives. Tests now fail when a CLI flag, `boxer.toml` key,
  `BOXER_*` variable or `pkg/boxer` identifier is missing from its reference page.

- `[cache]` is now off by default. The read-only host cache sits where each tool writes its own,
  so installing any package the host had not cached failed (`npm install` with `EROFS`). It is
  opt-in, with that limit documented.

### Deprecated
- `require_linked_worktree` and `reuse_existing`. Neither ever had an effect. They still load, with a
  warning naming what to use instead, and will be removed in 2.0.

### Fixed
- **A slow first boot lost the agent's session brief.** The session-start hook waits for the sandbox,
  and boxer installed it with a 120 s limit, which image pull plus `setup` plus `ready` could
  exceed. The agent killed the hook and started without the brief. Every provisioning hook now
  allows 600 s. Re-run `boxer install <harness>` to pick it up; `boxer doctor` flags the old files.
- The pnpm and poetry cache paths were macOS-only, so Linux hosts never got those caches.
- A secret listed in `secrets` but not set on the host was dropped silently. boxer now names it once.
- The devcontainer `build` refusal gave smolvm advice on every backend. It now says what to do on
  each.
- **`start` services and the `ready` probe got none of `[env]`, `env_passthrough` or `secrets`.**
  `setup`, `image_setup` and `boxer run` always did, and the docs said `start` did too. A dev server
  or database that read `DATABASE_URL` or a secret started without it. Found by setup simulations
  on Rails and Django, and verified on smolvm.
- **A `boxer.toml` that failed to parse turned the sandbox off.** The hook allowed every command,
  so intercepted commands ran on the host without a word. It now refuses any command the default
  `intercept` list would sandbox, naming the error. `BOXER_MODE=off` still lets you through.
- **`image_setup` ran as the image's user, not root,** on every backend, so an image ending in
  `USER node` could not install system packages. It now runs as root, as documented.
- **The docs' own `[env]` example was invalid TOML.** It put `env_passthrough` and `secrets` after
  `[env]`, which makes them part of that table, and the file failed to load.
- **`boxer up --rebuild` did not re-run `setup` without an environment pack,** which is always the
  case on docker, podman and Apple `container`, and on smolvm with no `image_setup`.
- **`boxer install codex` and `boxer install dsh` deleted the user's own hooks.** They copied the
  bundled `hooks.json` over an existing `.codex/hooks.json` or `.dsh/hooks.json`. Both now merge,
  as `.claude/settings.json` always did, and a second install adds nothing.
- **A task's `env` table was parsed and never applied.** It now reaches the command.
- **Apple `container` ignored a task's `timeout`.** It is now enforced, as on smolvm, docker and
  podman. A timed-out command no longer waits for a child process that still holds its output.
- **docker, podman and Apple `container` raced on a shared output buffer.** Callers that pass one
  writer for stdout and stderr (the MCP tool, the setup probe) had two goroutines write to it at
  once. The streams are now serialised.
- **`boxer watch` ran forever once its reader went away.** It now exits when a write fails.
- **`[harness.<name>]` accepted any `enforcement` or `isolation` value.** Both are now checked
  against the same values as the top-level keys, so a typo is an error instead of a silent
  fallback.
- `make clean-evals` now also removes the matrix transcripts and traces in `$TMPDIR`.

- **smolvm on Linux lost every `start` service a moment after `boxer up`.** With no workload
  given, smolvm launches the image's own `CMD` as the first container and execs join it; for
  `node` or `python3` that is a REPL that exits on its closed stdin, taking the services and
  `/tmp` with it. On macOS it exits before boxer starts anything; on Linux it exits after. boxer
  now gives every smolvm machine an idle workload, so execs share one container from the start.
  Found by the first smolvm run on Linux (Ubuntu, nested KVM), which passed 84 of 88 cells; with
  this and the next fix, 88 of 88.
- **A devcontainer user on smolvm on Linux could not create files in the worktree** although it had
  the host's uid: smolvm's Linux file server runs as the host user and refuses a new file in a
  group that user is not in, and the guest user's primary group was the image's. boxer now gives
  the user the worktree owner's gid as well as its uid.
- **docker, podman and Apple `container` put forwarded ports on the local network.** Their `-p`
  publishes on every interface, so a sandbox's dev server answered on the Mac's LAN address.
  Ports now bind `127.0.0.1`, as they already did on smolvm; a spec that names an address keeps it.
  Measured before and after on all three.
- **The portless proxy outlived every sandbox.** boxer started it and never stopped it. It now
  stops a proxy it started once no route is left, and never touches one the user started.
- **Worktrees started together could be given `http://` URLs for an `https://` proxy.** With no
  proxy running, each `boxer up` started one and asked it for names while another was still
  coming up, and portless answered with the wrong scheme. Found on Linux, where three worktrees
  started at once got two `http://` names and one `https://`. Starting, registering on and
  stopping the proxy now take a per-user lock, and boxer waits for the proxy to listen before
  asking it for names.
- **The first request to a new URL could get portless's 404.** A freshly started proxy loads its
  routes asynchronously; boxer now waits (up to 3s) until the name is served before reporting it.
- **`boxer gc --all` deleted running sandboxes.** It made every sandbox count as idle, so any running
  sandbox that had ever run a command was deleted, including one an agent was using. `--all` now
  switches the idle rule off and takes only stopped sandboxes, as its help text always said.
- **The Go API's `List`, `Stop` and `Delete` ignored `backend` in `boxer.toml`.** They always used
  `BOXER_BACKEND` or smolvm, so a docker-configured caller saw nothing. They now pick the backend the
  same way the CLI does.
- `boxer help` listed `boxer ls` twice and left out `gc --all`.
- `TestUnresolvableAllowlistHostsAreDropped` failed on networks whose resolver answers every name,
  `.invalid` included; it now skips there and says why.
- The install page listed a Homebrew tap and an npm package that are not published. It now gives
  the npm tarball attached to the release.
- **The first `boxer shell` on a host killed the dev server.** Caching a harness install as a pack
  stops the machine, which empties the guest's `/tmp` and ends every `start` service; boxer
  restarted the machine and not the services. `boxer pack save` did the same. Services now come
  back after any snapshot. This was the "inside cells are flaky with URLs on" finding: it only ever
  happened on a host's first round, and the URLs runs went first. Found by an autopsy that saw the
  sandbox running with its `/tmp` empty; verified by running the inside cells with a cold cache in
  both modes, 10 of 10 each.
- **boxer did not work on Linux with SELinux.** The first run of the smoke suite on a Linux host —
  Fedora CoreOS, rootless podman — failed nearly every cell: SELinux denies a container an
  unlabelled bind mount, so the guest saw `Permission denied` on `/workspace`. On a Linux host with
  SELinux enforcing, boxer now adds the shared relabel (`:z`) to every docker and podman mount. It
  never does on macOS, where the mount crosses into the runtime's VM over virtiofs.
- **A non-root `user` could not write the worktree on rootless podman.** Rootless podman maps you to
  the container's root, so `remoteUser: "node"` saw a root-owned worktree. boxer now checks, as the
  user, whether it can write — rather than trusting a per-backend flag — and fixes what it finds:
  on smolvm it gives the user the mount owner's uid, on rootless podman it recreates the sandbox
  once with `--userns=keep-id` so the user is you. Files it writes are owned by you on the host.
- **The smoke suite timed a warm run with `/usr/bin/time`,** which minimal Linux hosts do not ship,
  so the cell failed for a missing timer. It uses python now.
- **`setup`, `start` and `ready` lost the image's `PATH`.** They ran through a login shell, and
  Alpine's `/etc/profile` assigns `PATH` outright, so every directory an image added — golang's
  `/usr/local/go/bin`, a Rust toolchain, a venv — vanished: `go run .` in `start` failed with
  "go: not found" while `boxer run -- go version` in the same sandbox worked. Node images keep
  node in `/usr/local/bin`, so nothing built on them noticed. Found by running the Go example.
- **A setup step that failed under the allowlist sent people to the wrong fix.** npm reports
  `ENOTFOUND` for a host it was never allowed to resolve, and boxer said "fix the `setup` list".
  It now names the refused host and the `allow_hosts` line to add, as `boxer run` already did.
- **The `[prep]` tripwire flagged sharp,** which since 0.33 ships per-platform prebuilt binaries
  that the platform flags select correctly — proven by rendering an image in an Alpine guest from
  a sharp installed on a Mac. A package whose lock entry carries platform optional dependencies is
  no longer flagged; one that really compiles (better-sqlite3, node-pty) still is.
- **`boxer rm --all` reached every backend.** A unit test's `rm --all` deleted another test's
  container on the real docker daemon. `--all` is the configured backend; `-A` is every backend.
- **`boxer backends --probe` threw away the reason a probe failed**, and tested a network mode
  nobody runs. It now quotes what the sandbox printed and uses boxer's default mode where the
  backend supports it.
- **A freshly started docker sandbox could see a stale worktree mount.** On OrbStack, a container
  created moments after the same path was removed and re-added — an orchestrator reusing a task
  name — failed its first command with `chdir to cwd ("/workspace") … no such file or directory`
  and `setup` failed for no reason of its own (3 in 5 in a tight loop). The staleness can last
  the container's whole life and can flap — readable on one exec, gone on the next — so waiting was
  not enough. boxer now proves the mount by writing through it, twice running, before anything
  else; and when a sandbox it has just created never passes, it recreates it once, because a new
  container gets a new mount. 60 of 60 afterwards, 4 of them saved by the recreate. Not
  reproducible without the tight timing, which is why it hid.
- **docker's "OCI runtime exec failed" was reported as exit 127.** The runtime could not start the
  process, and boxer passed its status through as the command's — indistinguishable from "command
  not found". It is recognised by its message now, like the daemon's own errors.
- **A non-root `user` could not write the worktree on smolvm.** smolvm mounts it owned by the host
  uid with no mapping (501:755 on a Mac), so `user = "node"` — or a devcontainer's `remoteUser` —
  read the tree and wrote nothing: `npm install` in `setup` failed on its first file. boxer now
  gives that guest user the host's uid, once per VM, which is devcontainer's
  `updateRemoteUserUID`. docker, podman and Apple's `container` map ownership and needed nothing.
- **A worktree recreated at the same path skipped `setup`.** The setup and prep markers lived in
  boxer's state keyed by path, so an orchestrator that removed `feature-a` and later added a new
  `feature-a` got a sandbox that believed it was set up and had no dependencies. The markers now
  live in the worktree's own git directory and go with it.
- **One retired hostname stopped every inside sandbox from starting.** smolvm resolves each
  allowlisted host at create and refuses the whole machine if one fails; `statsig.anthropic.com`
  stopped resolving, it was on the inside placement's list, and every inside sandbox failed with
  `CREATE_FAILED`. The host is gone from the list, and an allowlisted host that does not resolve
  is now left out with a warning naming it instead of failing the create.
- **Inside placement was told to run a `boxer` it does not have.** The brief, skill and
  `AGENTS.md` sent an in-guest agent to `boxer status --json`, which does not exist in the guest,
  for URLs the guest cannot reach — the portless proxy is on the host's loopback. Inside, they now
  say the server is at `127.0.0.1:<port>`, and the harness is launched with `BOXER_PORTS` and
  `BOXER_URLS` so it can tell a person the host-side address.
- **`boxer-eval --tier matrix --list` ran the matrix.** It scaffolded a base repository and started
  live sandboxes; stopping it left them running. `--list` lists, for matrix and sdlc, and an
  interrupted matrix or sdlc run now brings down its own sandboxes and removes its scratch.
- **A discarded output made boxer report the wrong exit code.** `isTerminal` tested
  `os.ModeCharDevice`, which is true of `/dev/null`, so `boxer run … </dev/null >/dev/null` asked the
  runtime for a TTY with no terminal behind it. docker refuses that before the command runs and
  exits 1, and boxer reported the 1 as the command's status: `boxer run -c "exit 4"` returned 1.
  This was the `capsule replay` failure that every attempt to observe had closed — capturing the
  output to look at it made stdout a file, and the TTY request went away. Found by making the cell
  print its evidence, then proven against a build with the old check (exit 1) and the fix (exit 4).
- **A container runtime's own failure is no longer a guest exit status.** docker and Apple's
  `container` exit 1 for "no such container" and "is not running", podman 125 — statuses a command
  could also have. boxer now recognises the runtime's message at the head of stderr and reports an
  error, so no exit code is recorded for a command that never started (contract rule 2).
- **devcontainer `${...}` variables were passed through literally.** A bind mount of
  `${localWorkspaceFolder}/data` mounted an empty directory named after the variable, and
  `${localEnv:TOKEN}` handed the guest the literal text. Both looked configured. An unresolvable
  variable is now named, and an env value or mount that depends on one is dropped.
- **`forwardPorts` became a fixed host port**, so the second worktree of any repository with a
  devcontainer failed to start on a busy address. It is now `auto:`, as the specification's
  `requireLocalPort: false` default means.
- **boxer's host state was never removed.** A few weeks of use left 1,078 last-used stamps, 2,016
  locks, 528 run records and 222 setup markers for sandboxes that no longer existed. Deleting a
  sandbox now removes its machine state at once; `gc` sweeps what belongs to no sandbox after a
  week, and removes a lock only when nobody holds it. The setup marker survives `down`, because it
  describes the worktree — `down` then `up` must not re-run `npm ci` into an installed tree.
- **The brief called every sandbox a microVM**, including a docker container, which claims a
  stronger boundary than the agent has.

### Added
- **`examples/`**: Next.js (from `boxer.toml` and from a devcontainer), Vite, FastAPI with uv, Go,
  a two-service monorepo, host-side `[prep]`, and the docker backend. The test suite parses every
  one; every one but the monorepo pattern was brought up on a real sandbox and served through its
  URL.
- **A command line for seeing and managing what boxer has on a machine.**
  - `boxer ls` now says what a person needs in order to act: the backend, the branch and its
    distance from upstream, whether the worktree is clean, dirty or gone, and where it serves.
    `-A` lists every installed backend at once; `--pr` adds each worktree's pull request.
  - `boxer stop` and `boxer rm` act by name, by filter (`--gone`, `--stopped`, `--all`) or by
    choosing from a list (`-i`), and `rm` takes boxer's host state with the sandbox.
  - `boxer backends` reports every backend — installed, answering, how many sandboxes, what it
    can enforce — and the misconfigurations that cost real time here: a podman machine on the
    `libkrun` provider, which cannot bind-mount; Apple's `container` service not running.
    `--probe` creates, uses and deletes a real sandbox on each, the only check that proves one works.
  - `boxer integrations` reports, per harness, orchestrator and tool, whether it is on PATH and
    whether boxer is wired into this repository and this user, and whether the installed files are
    out of date. It asks boxer's own installer which files it writes, so the two cannot disagree.
    `boxer integrations add skill|plugin` installs through `npx skills` and `npx plugins`, which
    already find boxer's skill and plugin in the repository.
  - `boxer url` / `boxer open` print or open this worktree's server; `boxer completion` for bash,
    zsh and fish.
  - Output adapts to who is reading: colour, tables, hints and confirmation prompts for a person
    at a terminal; plain text, `next:` lines and no prompt, ever, for an agent or a pipe — a
    command that would ask a person refuses an agent and says what to pass. `BOXER_OUTPUT=json`
    gives every command with a JSON form that form without a flag.
  - The presentation lives in `internal/cli`, and a test fails if anything in the core imports it.
- **Stable URLs for dev servers, through portless: `[urls] enabled = true`.** Each forwarded port
  gets a name that is the same for the life of the sandbox — `https://fix-ui.myapp.localhost:1355`
  for the worktree on `fix-ui` — instead of an `auto:` host port that differs in every worktree.
  boxer points [portless](https://github.com/vercel-labs/portless) at the port the sandbox already
  publishes (`portless alias`), registers the name when the sandbox starts, and removes it when the
  sandbox is deleted by `down`, `gc` or `down --all`; `gc` also removes a route whose sandbox
  disappeared without boxer. Two things portless does not do, boxer does, both found by running it:
  `portless get` applies the worktree prefix and `portless alias` does not, so registering the name
  `get` returned gave a 404; and a detached worktree gets no prefix at all, so it collided with the
  main checkout. boxer registers the full prefixed name, and uses the sandbox's two-word name for a
  detached worktree or a name another sandbox — or a person — already holds. Verified on all four
  backends: three worktrees of one repository started together, each serving guest port 3000,
  each reachable at its own URL, and `down` removing exactly one route. Off by default.
- **Agents are told where a dev server is.** The brief, the skill, `AGENTS.md` and the
  `boxer_status` tool now say to read `urls` (or `ports`) from `boxer status --json` rather than
  assume `localhost:<port>`, which is wrong in every worktree once `auto:` is in use. `status`,
  `ls --json` and `brief --json` carry the URLs and the configured forwards. A live `server`
  scenario in the adherence tier checks that an agent told nothing else finds its own worktree's
  server, by name when names exist. Its first run found a real defect: codex called `boxer_status`
  exactly as told, and was given the port, because the harness launched boxer's MCP server with a
  different `XDG_STATE_HOME` from the one that registered the name. A port boxer's registry does
  not name is now looked up in portless's own route table, under `$HOME`, by host port; `down`
  removes routes to the sandbox's ports the same way, and `down --all` prunes dead routes.
- **`user`**: the guest user `setup`, `start` and every command run as. `image_setup` stays root.
- **More of devcontainer.json.** `${localWorkspaceFolder}`, `${containerWorkspaceFolder}`,
  `${localEnv:NAME[:default]}` and `${containerEnv:NAME}` (in `remoteEnv`) are resolved;
  `remoteUser`/`containerUser` set `user`; `hostRequirements.cpus`/`memory` raise the defaults;
  `portsAttributes.label` names the URL and `requireLocalPort` keeps a port fixed; `appPort` is read.
  `runArgs`, `privileged`, `capAdd`, `securityOpt`, `workspaceMount`, `overrideCommand: false`,
  `postAttachCommand`, `init` and a required GPU are refused by name instead of silently ignored.
- **Four backends: `backend = "smolvm" | "docker" | "podman" | "container"`.** The sandbox host is
  now an interface with four implementations rather than a struct with one, and they do not fall
  into two tidy buckets — which is what makes the capability model worth having:

  | | boundary | egress allowlist | environment cache |
  | --- | --- | --- | --- |
  | `smolvm` (default) | a kernel per sandbox | yes | packs |
  | `container` (Apple) | **a kernel per sandbox** | no | no |
  | `docker` / `podman` | one shared kernel | no | no |

  Apple's `container` runs one lightweight VM per container on Virtualization.framework, so it has
  smolvm's boundary with docker's inputs and refusals — it belongs to neither group, and needed no
  new concepts to support, which is the best evidence the interface is the right shape. boxer's sandbox
  host is now an interface with two implementations rather than a struct with one. smolvm stays
  the default and the only one that gives a kernel per sandbox; a container starts faster, uses
  ordinary OCI images, and runs where there is no hypervisor — including Linux CI.

  **They are not interchangeable for containment, and boxer says so rather than implying
  otherwise.** `network.mode = "allowlist"` is boxer's default and a large part of what it
  promises; an OCI daemon has "no network" and "the whole internet" and nothing between. So the
  container backends **refuse** that setting by name instead of starting a sandbox that reads as
  enforced and is not. `boxer doctor` prints the capability table, boundary first:

  ```
  backend:   docker (29.4.0) — one shared kernel
    worktree mount     yes
    egress allowlist   no    — network.mode = "allowlist" is refused; use "off" or "on"
    environment cache  no    — image_setup runs again for every worktree
    fork               no    — needs a backend that can branch a running machine
  ```

  What a backend cannot do is refused by name, never silently degraded: packs, forks, named packs,
  egress reporting and disk accounting each say which backend to use instead. The same 65-cell
  smoke suite runs on every one of them (`BOXER_BACKEND=podman make smoke`), with capability-gated
  cells skipped *by name* so the output doubles as a test of that table. Measured: smolvm 65/0,
  podman 56/0/9, docker and Apple `container` 56/0/9 individually.

  Benchmarked across all four, one backend at a time on a wiped host, three samples each: a single
  Next.js worktree reaches HTTP 200 in 3.6 s on podman, 4.5 s on docker, 8.2 s on Apple
  `container` and 8.5 s on smolvm. The two kernel-per-sandbox backends agreeing within 0.3 s is
  the point — the ~4.6 s is the cost of the boundary, not of smolvm. At three worktrees the spread
  falls to 27% as the compiles, not the sandboxes, become the bottleneck.
- **`[prep]` — commands that run on the host, in the worktree, before the sandbox exists.** This
  is devcontainer's `initializeCommand`, which boxer previously ignored. A dependency install on
  the host is roughly twice as fast as the same install in a guest, and boxer derives the guest's
  platform triple from the image and offers it as `$BOXER_TARGET_FLAGS`, so
  `npm ci $BOXER_TARGET_FLAGS` fetches Linux binaries on a Mac. Verified end to end: an Alpine
  guest resolves `@next/swc-linux-arm64-musl` from an install run on macOS.

  Opt-in, because it is only safe for packages that ship **prebuilt** platform binaries. Anything
  that compiles at install time builds for the host whatever the flags say, and fails much later
  inside the guest as `invalid ELF header`. `boxer doctor` warns by name when it finds one, and
  `setup` — which runs in the guest and is always right — stays the default answer.
- **Host package caches are mounted read-only into the guest**, detected from the same lockfiles
  that pick the image. The install still happens in the guest, so every binary is still chosen for
  the guest's platform; only the download is saved. On by default because it can change a duration
  and not a result. `[cache] enabled = false` turns it off.
- **`updateContentCommand`** from a devcontainer is now read, appended to `setup` ahead of
  `postCreateCommand`, in specification order.

### Fixed
- **boxer recorded an exit code for commands that never ran.** When the backend itself failed —
  the container not yet running, the daemon unreachable — `Exec` returned an error *and* a code of
  1, and the run record stored that 1 as though the command had exited with it. Nothing exited
  with anything; the command had not run. A stale record is recoverable, a fabricated one is not,
  and `capsule replay` was the only thing that noticed, because it is the only feature that
  compares a recorded exit against a fresh one. Runs that error are no longer recorded.
- **`Start` waits for a container to be running before boxer's first `exec`.** `docker start`
  returns when the daemon has accepted the start, which is not a promise that the process is up.

  This entry used to say that race was why `capsule replay` failed when unobserved — 5 of 5 runs
  failed unobserved, 3 of 3 passed observed — and that waiting fixed it. That diagnosis was wrong.
  The failure came back, and the real cause was the `/dev/null` TTY bug under *Fixed* above: "every
  attempt to observe it passed" because observing meant capturing stdout, which stopped boxer
  asking for a TTY. The wait is kept because it is correct, not because it fixed anything measured.
- **`boxer ls`, `gc`, `down --all` and `watch` always talked to smolvm**, whatever `backend` said.
  With a container backend they asked smolvm for its machines, were told there were none, and
  reported nothing to reclaim while containers accumulated — `gc` cannot clean up what it does not
  look at. Found by running the smoke suite against a second backend, which is the whole reason to
  have one.
- **`require_worktree = "require"` did not hold below the repository root.** `git rev-parse
  --git-common-dir` answers relative to the *current directory*, and boxer resolved it against the
  toplevel instead — so from `src/` in a main checkout the common directory came back as a path
  two levels above the repository, which does not match the git directory, which is how boxer
  decides it is in a *linked* worktree. Every worktree-linked decision inverted below the root:
  `require` passed where it should have refused, `worktree.manage = "detect"` did not collapse to
  the repository sandbox, `isolation = "repo"` hashed a different sandbox name per directory
  depth, and repository-level configuration was looked for in the wrong directory. Resolved
  against the current directory now, as git intends, with a regression test that runs `Resolve`
  from a subdirectory.
- **Discovering the repository cost more than the command being sandboxed.** Every boxer command
  began by spawning `git rev-parse`, which is ~6ms on a small repository and 9-18ms on a large
  one, against ~15ms for the guest command itself. boxer now reads the two ordinary layouts — a
  `.git` directory and a `.git` file pointing at a linked worktree — from the filesystem directly,
  in about 45 microseconds, and hands back to git for anything else: any `GIT_*` override, a bare
  repository, a symlinked or unrecognisable `.git`. A warm `boxer run -- true` went from 39ms to
  **29ms**, of which 25ms is now smolvm's two process launches and under 1ms is boxer's own code.
  A differential test asserts the fast path either agrees with git exactly or declines to answer,
  because its result is hashed into the sandbox name.
- **The readiness probe waited a fixed 250ms between attempts**, which on average threw away half
  of that after the service was already answering. It now starts at 25ms and backs off to the same
  250ms ceiling, so a service that comes up quickly is noticed quickly and one that takes a minute
  is polled no harder than before.
- **Provisioning several sandboxes at once destroyed the cache they shared.** smolvm keeps its
  machine records in SQLite, so concurrent `machine create` calls lose a race and one of them is
  told `database is locked`. boxer read that as a corrupt environment pack: it deleted the pack
  every other sandbox was about to boot from and pulled the image from the registry instead. Since
  boxer's whole shape is one sandbox per worktree, several provisions arriving together is the
  ordinary case rather than a corner — four parallel `boxer up` calls took **27 seconds each**
  instead of 2.7, and left no pack behind. `vm.Create` now waits out the lock, which is safe
  because a create that lost the race did not happen, and a lock error never condemns a pack. A
  10x improvement on the case boxer exists for.
- **Every smolvm call paid for a bash wrapper.** The `smolvm` on PATH is a script whose whole job
  is to set a library path and exec the real binary beside it, and that costs a shell process per
  call: 22.6 ms through the wrapper against 10.1 ms direct. A warm `boxer run` makes two calls, so
  this was ~25 ms of a 57 ms command — more than everything else boxer does. boxer now goes
  straight to the binary when it can see the exact layout the wrapper has (a `smolvm-bin`
  executable and a `lib` directory beside the resolved script) and otherwise runs whatever is on
  PATH, which is always correct if slower. `boxer run -- true` went from 57 ms to 38 ms.
- **Every DNS lookup in a sandbox took 415 milliseconds.** smolvm points a networked guest at
  public resolvers unless told otherwise, so every hostname was an internet round trip from inside
  the VM and nothing cached it — the same name resolved a second later cost the same again. boxer
  now points the guest at the host's own caching resolver, which is already caching for everything
  else on the machine: lookups went to 1-4ms, and 0ms once warm. A dev server resolves several
  names while starting, so this was seconds on every bring-up. `network.dns` overrides it, a
  loopback resolver is never passed through (inside the guest it would name the guest), and
  `network.dns = "off"` restores smolvm's default.
- **The default guest images were the largest ones published.** Lockfile detection chose
  `node:24-bookworm` — the full Debian image, not the slim one — and a microVM starts by attaching
  the image's filesystem, so image size is start-up latency. `boxer up` took 9.5s on that image
  against 2.5s on `node:24-bookworm-slim`: six seconds on every start, for compilers almost
  nothing uses. Every detected image is now its slim variant. Alpine is faster still and
  deliberately not the default, because musl breaks a dependency that ships only a glibc binary in
  a way that is hard to read.
- **Every warm run made a third smolvm call it did not need.** `boxer run` shelled out to
  `smolvm machine status` twice: once in `Ensure` to check the sandbox is there, and once *after
  the command had returned*, to read a single label for the run record — state the first call had
  already fetched in the same process. Each smolvm invocation costs about 19 ms of CLI start-up
  before it does anything, so this was 19 ms of agent latency for a cache nothing blocks on. The
  machine is now memoised for the life of the command and the memo is cleared wherever boxer
  changes the machine.
- **Every run waited for `git status` after its command had already finished.** The run record
  collected the worktree's git state once the command returned, which put `git rev-parse` and
  `git status --porcelain` — 17 ms on an empty repository, 26 ms on this one — between the agent
  and its result, for a cache nothing blocks on. It now runs alongside the command, which is also
  the more correct answer: a capsule replays the tree as it was when the command ran.

  Together the two fixes took a warm no-op from ~93 ms to ~57 ms, a 39% cut, with no change to
  what boxer does. [bench/](bench/) has the measurement and the remaining breakdown.
- **The smoke suite compared scope slugs instead of scope keys.** `boxer doctor` prints
  `swift-crab (sb-7e1852e4a3c3)`, and five cells took field 2, which became the slug when slugs
  landed. Equality checks still passed for the right reason, but the two *inequality* checks —
  that separate worktrees get separate sandboxes — were comparing display strings drawn from a
  pool of 4096, so they could have passed by luck. All five now go through one `scopekey` helper.
  The same mistake in the new benchmark made every raw-smolvm sample fail in a flat 20 ms, which
  would have published "raw smolvm is 4.6x faster than boxer" had the harness not counted
  failures.
- **A shim on `bash` sandboxed the host's own tooling and hung.** `intercept` is a list of program
  names, and nothing stopped it naming a shell. Every `#!/usr/bin/env bash` script on the host then
  resolved through the shim — smolvm's own launcher among them — and the sandboxed copy waited
  forever for a sandbox it had no business being in. A stranded `boxer run -- bash … smolvm machine
  status` was found still running two days after the eval that started it. `sh` was already
  excluded; `bash` is now too, and a test holds both. An interactive guest shell has always been
  `boxer-bash`, which is what to install instead.
- **The egress-denial reporting was written against a guessed schema and reported nothing.**
  smolvm returns `{"timestamp","operation","dest"}`, and every event it returns is already a
  denial; boxer was decoding `{host,port,allowed,at}`, which left every host blank. Now correct,
  proved against a real guest by two smoke cells, and scoped to the failing command's own window
  rather than everything the machine remembers.
- **Forwarded secrets were visible to `ps`.** `env_passthrough` was passed as `-e KEY=value`, which
  put every forwarded value into smolvm's argument vector, where any other process on the host
  could read it. Both lists now go through smolvm's `--secret-env`, which passes the variable's
  name and lets smolvm read the value itself. `secrets` was declared in the configuration and
  never read at all; it works now, and reaches `setup` and `image_setup` as well as ordinary
  commands.
- **Codex was not sandboxed in a linked worktree.** Codex resolves project configuration to the
  main repository, so the hooks `boxer install codex` wrote into a worktree were never read and
  every command ran on the host. Orchestrators work almost entirely in linked worktrees, which made
  this the ordinary case rather than a corner. The installer now writes the hooks to the main
  repository as well, and says so.
- **Input written before the sandbox attached was discarded.** A sandbox takes seconds to attach,
  and opening the guest terminal flushed whatever was queued on the caller's. A harness that
  configures its shell immediately after spawning it — OpenHands writes the prompt it parses
  command results out of one second in — lost that configuration every time and then waited for
  output that could never end. `boxer run --tty` now asks for a terminal explicitly and captures
  stdin from the moment it starts.
- **A boxer shim could be resolved by boxer itself.** The smolvm launcher runs `uname`, so a
  `uname` shim on PATH became `boxer run -- uname` inside a boxer already working on that sandbox,
  and the session deadlocked until it was killed. Shim directories are marked, and boxer drops them
  from its own PATH before starting anything.

### Added
- **A bring-up benchmark, because the per-command one answers a different question.**
  `make bench-devserver` scaffolds a pinned Next.js app, serves it and times how long until the
  port returns HTTP 200, across four named scenarios and with every condition pinned: the same
  image and the same 10 vCPU / 8 GB for boxer and Docker alike, a private npm cache per install,
  an identical lockfile, the build cache cleared before every start, and a worktree copy per
  contender. Each of those is pinned because leaving it loose produced a different, plausible,
  wrong answer. This is the harness that found the DNS and image defects below; starting a
  session now costs 7.5 s against Docker's 10.2 s and 7.2 s for no sandbox at all.
- **Performance benchmarks, committed with their harness.** `make bench` measures boxer against
  no sandbox at all, macOS seatbelt (the mechanism behind Codex's and Claude Code's native
  sandboxes), `codex sandbox`, Docker cold and warm, and raw `smolvm machine exec` — the last of
  which isolates boxer's own cost from the platform's. The harness, the method, the raw samples
  and the rendered results are all in [bench/](bench/) so a performance claim can be checked
  rather than believed. Firecracker is documented as not runnable on this project's macOS host
  rather than estimated.

- **Named packs.** `boxer pack save|ls|use|rm <name>` keeps a prepared guest as an artifact
  someone meant to keep — a toolchain assembled by hand, a state worth returning to. `gc` sweeps
  the automatic pack cache by age and count and never touches a named one. A named pack carries
  what is installed, not what is running: smolvm's real `.smolcheckpoint` includes RAM but is
  refused on any machine holding a host mount, and boxer always mounts the worktree.
- **Forking.** `boxer fork` branches the running sandbox into copy-on-write children that start
  from its memory and disks rather than booting — warm workers for work that shards cleanly.
  Children share the parent's worktree, because smolvm refuses to branch a machine whose mount is
  staged, so two children writing one file race as two host processes would; a second git
  worktree is still the way to get an isolated copy. Preparing is explicit because it restarts
  the sandbox. `boxer run --scope <name>` drives a child; `boxer gc` reclaims one whose parent is
  gone.
- **Test results.** `boxer run --junit junit.xml`, a task's own `junit` list, or a `[results]`
  table, and a failed run answers "which tests failed?" instead of leaving a log. Parsing is on
  the host, reading the file the guest just wrote, because the worktree is mounted rather than
  copied. Counts come from the cases and never from the `tests=` attributes, which are the part
  that lies, and a report older than the run is ignored. `--fail-on-test-failures` turns a green
  exit into 1 and never replaces a non-zero one.
- **Capsules.** Every run leaves a record — command, directory, exit code, image, pack, HEAD,
  dirty flag, output tails, test summary — under `$XDG_STATE_HOME/boxer/runs`, reported as
  `last_run` by `boxer status --json`. `boxer capsule new` turns it into a committable
  `capsule.toml` (plus a patch when the tree was dirty), and `boxer capsule replay` runs it again
  and says whether the failure reproduced. Exit 0 means it did: a capsule is a question, not a
  test.
- **Tasks say what they are for.** A `[tasks]` entry can be a table — `cmd`, `description`,
  `junit`, `timeout`, `env` — and the string form keeps working. The description is what
  `boxer tasks` prints and what the brief hands the agent, because choosing the right task is the
  decision an agent actually has to make. `timeout` bounds the command with smolvm's own
  `--timeout`.
- **Sandboxes have names.** `swift-crab` beside `sb-7e1852e4a3c3`, in `ls`, `status`, `doctor`,
  `watch` and every refusal, and accepted anywhere `--scope` is. Derived from the same hash, so
  nothing stores it and every boxer agrees on it.
- **Egress denials are named.** A command that fails under `network.mode = "allowlist"` now says
  which host the allowlist refused, and `boxer doctor` lists them. Inside the guest a blocked host
  is an ordinary DNS or connect error with no policy in it, so this was the one diagnosis the
  sandbox could not give you itself.
- **A published skill and a discovery index.** `skills/boxer/SKILL.md` at the installer path skill
  managers read, and `.well-known/agent-skills/index.json` on the docs site with a SHA-256 digest
  of the exact published bytes. Both are rendered from the same template as the plugin, and CI
  rejects drift between the three.
- **fx**, Vercel Labs' native coding agent, as an inside-mode harness. fx has no hooks, its shell
  cannot be denied headlessly, and it resolves commands past a PATH shim, so inside the guest is
  the level at which boxer genuinely contains it. Its installer is fetched and run under bash — the
  script uses `set -o pipefail`, which the guest's `/bin/sh` rejects — with the Keychain disabled,
  because a VM has none.
- **`boxer doctor` reports enforcement that will not hold.** A login shell rebuilds PATH — on macOS
  `path_helper` puts the system directories first — so PATH shims silently miss for a harness that
  runs commands through `zsh -lc`. boxer cannot out-rank `path_helper`; it can say so, and now
  names the enforcement to use instead.
- **A matrix evaluation tier**: the same development workload at every integration level, across
  nine harnesses and three orchestrators, with each cell scored on thirteen weighted claims rather
  than passed or failed as a whole. Every run is archived with the conditions it was made under.
- **A documentation site** built with Fumadocs, under `site/`. `make docs`.

### Added
- **Environment packs.** `setup` was run once per VM and never cached, so every worktree repeated
  `bun install` from scratch while a pack of the bare image sat beside it. The result of setup is
  now packed and keyed on the image plus the setup commands, so a second worktree of the same
  repository starts with dependencies already installed — measured at 0.7 s against 2.9 s, and the
  saving grows with the size of the install. Changing a setup line changes the key, exactly like a
  Docker layer.
- `boxer up --rebuild` drops the cached environment and runs setup again, and `packs_keep_last`
  (5 by default) bounds the pack cache by count as well as by age — an environment that changes
  often leaves a pack per version, all of them younger than `idle_timeout`.
- **`start` and `ready`.** `setup` installs a service, `start` launches it detached at every VM
  start, and `ready` is polled until it exits zero before boxer reports the sandbox up. A dev
  server or a database now runs in the sandbox and answers the host through a forwarded port,
  verified against a real microVM. No supervision and no dependency graph: a dead process makes the
  next command fail and says where its output is.
- **`env` and `mounts`.** `env` reaches every command including setup, and travels into the
  environment pack; secrets stay in `secrets` and `env_passthrough`, which are read from the host
  at run time and never snapshotted. `mounts` adds host directories beside the worktree, with `~`
  expanded, usually for a shared dependency cache.
- **A flow tier**: one development session end to end — scaffold a pinned Next.js app in the
  sandbox, serve it, reach it from the host, speak MCP to a server running in the guest, restart and
  find the dependencies still there. Passes in 54 s warm, 3 m 34 s cold. `make eval-flow`; it runs
  on demand and before a release, never in the default gate. It proves a capability boxer had and
  had never claimed: an MCP server that must live beside the code runs in the sandbox, addressed by
  an ordinary `.mcp.json` entry through `boxer run`.
- **Devcontainers are read.** A repository with `.devcontainer/devcontainer.json` gets its image,
  lifecycle commands, ports, environment, bind mounts and workspace folder without restating any of
  it, and `doctor` says which file each value came from. What needs an image build (`features`,
  `build`/`dockerFile`) or multi-container orchestration (`dockerComposeFile`) is refused by name
  with what to do instead. The file is parsed as the JSON-with-comments it actually is.
- **A core a user interface can sit on.** A sandbox now records which harness, session and agent it
  belongs to, so a listing names "claude-code/4f2a9c" instead of a hash the identity was hashed
  into. `boxer ls --resources` measures what each one costs: allocation from smolvm, resident
  memory and CPU from its process, and disk from its data directory in allocated blocks, the way
  `du` counts, because the disks are sparse and their length is not their cost. `boxer watch`
  streams state changes as line-delimited JSON, so an interface tails one process instead of
  polling. No interface ships; these shapes are in `docs/api.md` and stable from 1.1.
- `boxer doctor` reports the environment's cache key and whether it is cached yet, so "will this
  worktree have to run setup again" is answerable without watching a VM boot.

## [1.0.0] - 2026-09-18

First public release. What is stable, and what breaking it would cost, is in
[docs/release.md](docs/release.md): the command line and its flags, the `--json` shapes, the exit
codes and error contract, the skill and plugin layout, the MCP tool names, `pkg/boxer`, and the
configuration keys.

Evidence for this release, all run on 2026-09-18 on Apple Silicon with smolvm 1.16.1: unit tests
with the race detector and per-package coverage floors on Linux and macOS; lint and vulnerability
scan clean; smoke 53/53; T1 67 pass, 0 fail, 1 skip, run twice with identical per-cell verdicts;
T2 live 42 pass, 0 fail, 14 named skips for $0.19; adherence 80 of 96 live cells across four
models with one harness verdict, the known Grok one. `v1.0.0-rc.1` proved the publishing path:
signed checksums that verify against the release workflow's identity, and all four install routes
exercised against the published release.

### Added
- Storage reclaims itself. Any command that provisions a sandbox starts a background sweep, at
  most once every `reclaim_every` (6 hours by default), deleting sandboxes whose worktree is gone,
  sandboxes idle past `idle_timeout`, and packs nothing references. `auto_reclaim = false` turns
  it off, and `BOXER_NO_RECLAIM=1` does the same for one run.
- `min_free_gb` (5 GB by default): boxer refuses to write a pack when free space is below it and
  pulls the image instead. A cache is worth less than a working disk.
- `boxer gc --all` reclaims every stopped sandbox and every unreferenced pack whatever their age,
  and `gc` now reports how much it freed.
- `boxer doctor` prints the footprint: sandboxes, packs, bytes cached and bytes free, with a
  warning when free space is under the margin.
- `make clean-evals` reclaims the evaluation suite's scratch repositories and pack cache, which
  live outside boxer's state and which nothing reclaimed before.
- The remote, and with it the first proof of the publishing path: `v1.0.0-rc.1` published four
  platform archives, four SBOMs, the plugin, skill and npm tarballs, and a signed `checksums.txt`
  that verifies against the release workflow's OIDC identity.

### Fixed
- Copilot CLI could not reach any model from inside a sandbox: its model client reads the system
  trust store rather than node's bundled one, and a slim image has no CA certificates. Its guest
  install now adds them, as Codex's already did. Found by running the inside cell that the harness
  table had claimed for a release without ever exercising.
- A release could not have succeeded: the Homebrew cask named a tap token this repository does not
  have, so the first tag would have failed with every artifact already built. The tap push is now
  skipped when the token is absent.
- A candidate tag published as the latest release, which is what `install.sh` and Homebrew hand to
  anyone asking for the current version. Candidates are prereleases.
- CI's linter could never have run: the configuration declares version 2 while the workflow
  installed version 1 through an action that only installs version 1.
- The toolchain carried five known standard-library vulnerabilities, four of them reachable.

### Added
- `[tasks]` in `boxer.toml` with `boxer tasks` and `boxer run --task <name>`: the repository names
  the commands it wants run, so whether work is sandboxed no longer depends on the intercept list
  matching a shell line the agent composed.
- `boxer brief [--json]`: the resolved brief for a checkout, so published content can stay static
  and still tell an agent what this repository expects. Hooks inject the same text, and the MCP
  server serves it as a resource.
- The skill ships its `scripts/` layer, per the Agent Skills specification: `run`, `task`,
  `status` and `brief` call the installed CLI, so every harness has a deterministic command path
  with no per-harness code.
- An opt-in event stream (`[telemetry]`) with file, stderr and OpenTelemetry sinks, `boxer logs`,
  an event tail on `boxer status --json`, and command lines elided unless asked for. Off by
  default: with no table, boxer writes no log and nothing to the network. Schema in
  `docs/events.md`.
- Apache-2.0 licence, contribution guide, security policy and code of conduct.
- `npm/bin/boxer.js`, the launcher `package.json` had always declared but the repository never
  contained, so packed tarballs installed a command that could not run.
- `scripts/install-routes.sh` and a CI job running it on Linux and macOS: `install.sh` and the npm
  package against a release staged on the machine, each of them also with a tampered checksum that
  must abort.
- Release artifacts: darwin/amd64 binaries, reproducible builds (`-trimpath` and a commit-derived
  timestamp), a syft SBOM per archive, keyless cosign signing of `checksums.txt`, the skill as its
  own tarball, and a Homebrew tap.
- `make release-gate`, the mechanical half of the release gate, enforced on the tag before
  anything is published.
- User-facing documentation: `docs/install.md`, `docs/configure.md`, `docs/integrate.md` and
  `docs/troubleshooting.md`, with `docs/architecture.md` and a `docs/README.md` index.

### Changed
- Published content is static. The package and the skill are byte-identical for every user but for
  the release version, `boxer install` copies them verbatim, and `doctor` reports drift instead of
  editing installed files in place. Configuration reaches the agent at runtime through
  `boxer brief`.
- An unknown top-level table in `boxer.toml` is a warning rather than an error, so a repository
  that adopts a newer boxer's table still loads under an older binary. A misspelled scalar key
  stays fatal.
- `docs/release.md` now states what is stable at 1.0 and what is not, sets a deprecation window of
  one minor release, and gives the release gate as a runnable checklist.
- The README opens with a two-minute quickstart and the five integration levels.

### Fixed
- A truncated pack (an interrupted pack write) made every sandbox on the host fail with an I/O
  error that named neither the pack nor a fix. An empty pack is now rewritten, and a broken one is
  deleted at create time and the image pulled instead.
- `boxer install` reported success having written nothing when a copy or an append failed.

## [0.2.0] - 2026-09-18

### Added
- Worktree timing: `warm_on_session_start`, `worktree.manage`, `boxer install git` (a post-checkout
  hook that warms the sandbox when a worktree is created), and a `doctor` signal report.
- One Agent Plugins 1.0.0 package with per-client views, validated against the vendored schemas.
- MCP lifecycle signals: `initialize` warms the scope, EOF records last use, and a guest path in
  `boxer_run`'s `cwd` maps back to the host worktree.
- An adherence evaluation tier measuring whether a live model follows the injected brief, with a
  two-model rule that separates a harness fault from a model's behaviour.
- Gateway spend tracking and a per-run budget for live evaluations.
- `boxer shim install --shell` writes `boxer-bash`, so any harness with a configurable shell binary
  is sandboxed with no boxer code (verified with OpenHands).
- `boxer down --scope NAME` takes a sandbox down by name from anywhere.
- Per-host harness packs: the first `boxer shell <harness>` pays the install, later worktrees start
  in seconds.

### Changed
- DeepSeek Harness support was rebuilt from the installed product: it has no `.dsh/hooks.json`, and
  integrates through a profile patch, an MCP client entry and the Claude Code hook bridge.
- Grok's missing session-start context is recorded in its dialect, so tool mode there expects one
  denial instead of failing.

### Fixed
- Codex guest installs lacked CA certificates, so TLS to a model provider failed silently.
- A guest install could be packed while broken, because npm exits 0 without optional native
  binaries; installs now keep optional packages and verify the entry point before packing.
- Two boxer processes racing smolvm now wait for the winner instead of failing.

## [0.1.0] - 2026-09-17

### Added
- First working slice: a microVM per git worktree, hooks in eight dialects, an MCP run tool, agent
  skills, project and user installs, `rewrite`/`tool`/`off` modes, and an inside mode where the
  harness itself runs in the guest (`boxer shell`, `boxer acp`).
- Evaluation suite: a scripted model server, a deterministic tier across every harness, and a live
  tier.
