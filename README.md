# boxer

**Run many coding agents at once, and trust what they hand back.** Every git worktree gets its own
sandbox with its dependencies and dev server ready, so agents stop breaking each other. When one says it
is done, `boxer verify` runs the tests on what it committed.

[![CI](https://github.com/BarakChamo/boxer/actions/workflows/ci.yml/badge.svg)](https://github.com/BarakChamo/boxer/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/BarakChamo/boxer)](https://github.com/BarakChamo/boxer/releases)
[![License](https://img.shields.io/github/license/BarakChamo/boxer)](LICENSE)

<p align="center">
  <img src="site/public/hero.svg" alt="Three coding agents in three git worktrees, each running in its own boxer sandbox with its own dev server URL" width="860">
</p>

**[Documentation](https://barakchamo.github.io/boxer/docs)** ·
[Quickstart](https://barakchamo.github.io/boxer/docs/quickstart) ·
[Compared with](https://barakchamo.github.io/boxer/docs/comparison)

## Highlights

- **A sandbox per workstream.** One per git worktree by default, including worktrees the agent or
  an orchestrator creates, or one per agent session or subagent. Cleaned up when the work is done.
- **Ready at once.** A new worktree starts from the last one's `node_modules`, copy-on-write: 0.4 s with
  350 MB of it on docker, 11.4 s without.
- **Checks the commit, not the claim.** `boxer verify --with origin/main` runs the tests on the commit merged
  with main, in a clean worktree and sandbox.
- **Your agent doesn't change.** `npm test`, `pytest` and `make` run in the sandbox. Output and exit
  codes come back as usual.
- **No port clashes.** Each worktree's dev servers get their own ports, or named URLs like
  `https://fix-ui.myapp.localhost` with [portless](https://github.com/vercel-labs/portless).
- **MicroVM or container.** A smolvm microVM with its own kernel and a network allowlist by
  default, or a docker, podman or Apple container.
- **Fast.** 22 ms per command, against 29 ms for `docker exec`.
- **Works with your setup.** Your own images and devcontainer, and services like Postgres running
  in the sandbox.
- **Works with your tools.** Claude Code and Codex first, and Gemini CLI, Copilot CLI, OpenCode, pi, Grok,
  Kimi Code, Conductor, Paradev, T3 Code and more.

## Install

```sh
curl -sSL https://smolmachines.com/install.sh | bash                                  # smolvm
curl -fsSL https://raw.githubusercontent.com/BarakChamo/boxer/main/install.sh | sh    # boxer
```

Or `go install github.com/BarakChamo/boxer/cmd/boxer@latest`. macOS on Apple Silicon (Intel Macs with docker or podman), Linux on
x86-64 or arm64.

## Get started

```sh
cd your-repo
boxer init                   # writes boxer.toml from your lockfile
boxer trust --repo           # shows what in it reaches your machine, and approves it
boxer install claude-code    # or codex
git add boxer.toml .claude .mcp.json && git commit -m "Run agent commands in boxer"
```

Then:

1. **A session starts in a worktree.** boxer creates that worktree's sandbox, runs your `setup`,
   starts your dev server, and tells the agent where it is.
2. **The agent runs `npm test`.** The hook runs it in the sandbox. The agent sees the normal output.
3. **Another session starts in another worktree.** It gets its own sandbox, with its own ports,
   tools and processes.
4. **A worktree is deleted.** Its sandbox is removed.

```console
$ boxer ls        # two agent sessions, two worktrees (some columns left out)
NAME         STATE    BRANCH    SERVES
mild-lynx    running  add-auth  https://add-auth.myapp.localhost:1355
olive-comet  running  fix-ui    https://fix-ui.myapp.localhost:1355
```

`git`, `gh` and `ssh` stay on your machine. See the
[Quickstart](https://barakchamo.github.io/boxer/docs/quickstart).

## Works with

Claude Code and Codex are the two boxer is built around: they are tested with real models, and fixed first. The
rest are best effort. [What that means](https://barakchamo.github.io/boxer/docs/setup#how-well-each-is-supported).

| Agent | Setup |
| --- | --- |
| Claude Code | `boxer install claude-code` |
| Codex | `boxer install codex`, then trust the hooks and turn off Codex's own sandbox ([why](https://barakchamo.github.io/boxer/docs/setup/codex)) |
| Gemini CLI | `boxer install gemini-cli` |
| Copilot CLI | `boxer install copilot --user` |
| OpenCode | `boxer install opencode` |
| pi | `boxer install pi` |
| Grok | `boxer install grok` |
| Kimi Code, DSH | `boxer install kimi`, `boxer install dsh`, plus tool mode |
| fx, or any other agent | `boxer shell <harness>` runs the agent itself in the sandbox |

Orchestrators: [Conductor, Paradev, T3 Code, Paperclip, herdr, Multica and
OpenHands](https://barakchamo.github.io/boxer/docs/orchestrators).

`boxer uninstall <harness>` removes what `boxer install` wrote, and leaves the rest of each file as
it was.

## Find your path

| You are | Start here |
| --- | --- |
| Using Claude Code or Codex | [Quickstart](https://barakchamo.github.io/boxer/docs/quickstart) |
| Running Conductor, Paradev or another orchestrator | [Orchestrators](https://barakchamo.github.io/boxer/docs/orchestrators) |
| Managing containers with your own scripts and hooks | [Coming from your own scripts](https://barakchamo.github.io/boxer/docs/configure/from-scripts) |
| Using Docker, your own images, or services like Postgres | [Bring your Docker setup](https://barakchamo.github.io/boxer/docs/configure/docker) |
| New to containers and VMs | [What is boxer](https://barakchamo.github.io/boxer/docs), then the Quickstart |

## Configure your project

A `boxer.toml` at the repository root describes the sandbox. Without one, boxer picks an image from
your lockfile.

```toml
image = "mirror.gcr.io/library/node:24-alpine"
setup = ["npm ci"]                        # once per worktree
start = ["npx next dev --webpack -H 0.0.0.0 -p 3000"]   # 0.0.0.0; webpack reloads on host edits
ready = "wget -q -O /dev/null http://127.0.0.1:3000/"

[network]
allow_hosts = ["registry.npmjs.org"]      # everything else is blocked
ports = ["auto:3000"]                     # a free host port per worktree

[urls]
enabled = true                            # https://<branch>.<repo>.localhost:1355, needs portless
```

Settings that reach the host or widen the sandbox, such as `allow_hosts`, `ports` and `[urls]` here,
are held back until you approve them once with `boxer trust --repo` (again whenever they change), or
with `boxer trust` for one worktree. `boxer trust --show` lists them. Set `BOXER_TRUST=1` in CI.

[Examples](examples/) cover Next.js, Vite, Python, Go and monorepos.
[Configuration](https://barakchamo.github.io/boxer/docs/reference/configuration) lists every key.

## Backends

| Backend | Isolation | Egress allowlist |
| --- | --- | --- |
| smolvm (default) | own kernel per sandbox | yes |
| Apple `container` | own kernel per sandbox | no |
| docker, podman | one shared kernel | no |
| unkernel (experimental) | own kernel per sandbox, in WebAssembly | yes |

Set `backend = "docker"` and `network.mode = "on"` in `boxer.toml` to switch. You do not need
smolvm then. See [Backends](https://barakchamo.github.io/boxer/docs/backends) and
[Bring your Docker setup](https://barakchamo.github.io/boxer/docs/configure/docker).

## Documentation

- [What is boxer](https://barakchamo.github.io/boxer/docs) and the [Quickstart](https://barakchamo.github.io/boxer/docs/quickstart)
- [Set up your agent](https://barakchamo.github.io/boxer/docs/setup) and [your orchestrator](https://barakchamo.github.io/boxer/docs/orchestrators)
- [Set up your project](https://barakchamo.github.io/boxer/docs/configure/environment): images, dependencies, dev servers, URLs
- [Security](https://barakchamo.github.io/boxer/docs/concepts/security): what is isolated and what is not
- [CLI](https://barakchamo.github.io/boxer/docs/reference/cli), [Go package and JSON](https://barakchamo.github.io/boxer/docs/reference/building-on-boxer)
- [Evaluations](https://barakchamo.github.io/boxer/docs/evals) and [benchmarks](https://barakchamo.github.io/boxer/docs/evals/benchmarks)

## Development

```sh
make build    # bin/boxer
make test     # unit tests, race detector, coverage floors
make smoke    # every configuration path against a real sandbox
make docs-dev # the docs site on localhost
```

See [CONTRIBUTING.md](CONTRIBUTING.md) and [docs/architecture.md](docs/architecture.md).

## License

Apache-2.0. Report vulnerabilities as described in [SECURITY.md](SECURITY.md).
