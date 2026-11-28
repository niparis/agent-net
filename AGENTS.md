# AGENTS.md

Notes for coding agents working on this repository. For what the project is, read [README.md](README.md).

## herdr is how the owner reaches sessions

[herdr](https://herdr.dev/tui/docs/install/) is the primary way the owner opens and works in agent sessions. Every change to entering, starting, resuming or opening a session must keep these rules ([decision 0046](docs/decisions/0046-open-sessions-in-herdr.md)):

- **A session in herdr on another machine opens with `herdr --remote <host>`** whenever this machine has herdr, even when the TUI runs in a plain terminal such as Ghostty. herdr's remote client is the only path that carries the owner's clipboard, so image paste depends on it. Never fall back to `ssh` while a local herdr exists. (v0.4.72 to v0.4.90 broke this, and image paste failed.)
- **A TUI that runs in herdr** opens sessions as panes or tabs in that same herdr.
- **A TUI outside herdr, for a session on this machine,** hands over its own terminal; ctrl+] returns. It never opens a herdr pane the owner cannot see.
- **Workers never open a view by themselves.** The owner opens one with Enter.

The tests that hold these rules are in `internal/daemon/enter_herdr_test.go`. Run them for any change to `internal/daemon/enter.go`, `herdr*.go` or the TUI's enter path.

## Build and test

Go 1.27.3 or newer. If `go` is not on your `PATH`, add it first.

```
go build -o agent-net ./cmd/agent-net
go vet ./... && scripts/test.sh -- -timeout 30m # the full suite runs in CI
gofmt -l .                  # must print nothing
sh -n install.sh            # syntax check of the installer
bash -n scripts/test.sh
sh scripts/test-changed-test.sh # checks how test-changed.sh calls go test (fake go, about 10 s)
plugins/pi/typecheck.sh     # type-check the Pi extension (needs Pi installed)
plugins/claude/test-agent-net-workers.sh # validate and test Claude hooks (needs npm)
go -C tools/rulecheck vet ./... && go -C tools/rulecheck test -count=1 ./... # the rule checker and its fixtures
```

### Rule checks

`tools/rulecheck` is a separate Go module that checks rules which reviewers used to check by reading. CI and `scripts/test-changed.sh` run it.

- B4: no test calls `time.Sleep` with a constant duration over 2 seconds.
- B9: no em dash in a production Go string literal or in a Markdown file under `docs/`.
- B12: no call to the gateway or another process while a mutex of `internal/daemon` or `internal/gateway` is held. The sites that existed when the check was added are listed in `tools/rulecheck/lockcall.baseline`. That list may only shrink: when you fix a site, lower its count or remove its line.

Run it from the repository root: `go -C tools/rulecheck build -o "${TMPDIR:-/tmp}/rulecheck" . && "${TMPDIR:-/tmp}/rulecheck" -docs docs ./...`

Before handing back, run scripts/test-changed.sh and nothing wider. It runs
only the tests your diff needs: a comment-only or docs change runs no package
tests, a changed test file runs the tests it changed, a production file runs
its same-name test file, and the contract set always runs. Do not run a whole
package, a `-race` run, a repeat or load run, or a full suite. A brief may name
extra tests by pattern with `--run`; it never asks for a whole package or a
`-race` run. List what the script ran, with the production and test line counts,
in your hand-back. The merge queue's CI is the single test gate; the full
packages run there (decision 0164).

If the sandbox blocks unix sockets (Claude Code's does on Linux), the script notices and the tests that need a socket skip themselves with a clear reason. It counts them in its summary and still exits 0 when nothing else failed. The merge queue's CI runs them. A new test helper that opens a unix socket must call `testsock.Skip(t)` (`internal/testsock`).

If you change guidance text, also run go test ./internal/guidance ./internal/agentfiles (both have golden fixtures; use -update). If you change tool, guidance or catalog text, run `go generate ./internal/daemon/ctoskill ./internal/featuremap` to refresh the generated CTO reference and feature map.

CI (`ci.yml`) runs `gofmt`, `go vet`, the daemon, gateway, setup, tui and command shards without `-race` for fast merge-queue feedback (`scripts/test.sh --package daemon|gateway|setup|tui|agent-net --shard-index I --shard-count N --no-race`; N is 5 for daemon, 6 for gateway and 1 for the others), the other Go packages in one job, `sh -n install.sh` and `sh scripts/test-changed-test.sh`. The full `-race` suite runs asynchronously on `main` in `race.yml`. All must pass. Tests use localhost only. No test may sleep for more than 2 seconds: use a polling helper with a timeout.

## Lessons learned

Short rules from the build. Each links to the full lesson, with what happened and where to read more, in [docs/lessons.md](docs/lessons.md).

- **Never hold a daemon or gateway lock across a call** to the gateway, another process or the database. [Details](docs/lessons.md#locks-across-calls)
- **Keep migrations append-only.** Add a new migration at the end and never rewrite one that has shipped. [Details](docs/lessons.md#migrations-are-append-only)
- **Prefer a capability check to a version gate.** Ask the peer whether it supports the feature. [Details](docs/lessons.md#prefer-capability-checks-to-version-gates)
- **Point setup tests at temporary HOME, XDG and `AGENT_NET_*` directories** so they never touch a real setup. [Details](docs/lessons.md#setup-tests-use-temporary-directories)
- **Run daemon and gateway tests outside the sandbox** before you accept a schema, daemon or store change. [Details](docs/lessons.md#run-daemon-and-gateway-tests-outside-the-sandbox)
- **Run the plugin tests before a plugin or tool name change.** Go tests alone do not see them. [Details](docs/lessons.md#run-the-plugin-tests-before-a-plugin-or-tool-change)
- **Treat CI as the single test gate.** Locally run only the tests your change needs. [Details](docs/lessons.md#ci-is-the-single-test-gate)
- **Keep tests light.** No busy loops, no load runs, and no sleep over 2 seconds. [Details](docs/lessons.md#tests-must-not-create-load)
- **Use a separate Go build cache and keep test temp files in RAM** where you can. [Details](docs/lessons.md#use-a-separate-go-build-cache)
- **Check an adapter fix on the real program,** not only on the fakes. [Details](docs/lessons.md#check-adapter-fixes-on-the-real-program)
- **Bump the screen topics when you write a value a screen shows.** [Details](docs/lessons.md#write-screen-values-so-screens-update)
- **Stack schema changes on one train in a fixed order** and keep each change's commits separate. [Details](docs/lessons.md#stack-schema-changes-in-a-fixed-order)

## Layout

| Path | What |
|---|---|
| `cmd/agent-net` | the binary and its subcommands |
| `internal/gateway` | gateway: TLS, enrollment, directory, message store (SQLite), install endpoints |
| `internal/daemon` | daemon: gateway link, local socket, caller checks, outbox |
| `internal/daemon/claude` | Claude Code adapter: session discovery, delivery, reply capture |
| `internal/mcpserver` | the stdio MCP server for Claude Code sessions |
| `internal/protocol` | types and limits shared by all parts |
| `internal/setup` | `setup`, `invite`, `uninstall`, service files |
| `internal/guidance` | the guidance text written to agent instruction files |
| `plugins/pi` | the Pi extension (TypeScript, embedded in the binary) |
| `plugins/claude/agent-net-workers` | the Claude Code plugin that shows a session's workers (embedded in the binary) |
| `install.sh` | the one-line installer, published with each release and on GitHub Pages |
| `scripts/dist.sh` | builds the Linux and macOS binaries from source |
| `scripts/diagram.py` | draws the README diagrams in `docs/img` |

## Conventions

- Match the style of the code around you. Keep changes small and focused.
- Tests are required for new behavior and for every bug fix. Add the test that fails first.
- Pure Go only: no cgo, so the four release binaries build from one machine. SQLite is `modernc.org/sqlite`.
- Docs are plain English: short sentences, concrete words, no marketing words. Do not use the em dash character anywhere. Use a plain hyphen.
- Never commit secrets, tokens, real node IDs, join strings or personal host names. Use throwaway values in tests and docs.
- Do not edit generated files by hand. Do not edit `CHANGELOG.md` if one appears: release notes are generated.
- Tests and manual runs must never touch the real user setup. Point them at temporary directories with `AGENT_NET_CONFIG_DIR`, `AGENT_NET_STATE_DIR`, `AGENT_NET_SOCKET`, `AGENT_NET_GATEWAY_DATA` and `AGENT_NET_CLAUDE_SESSIONS_DIR` (see [docs/reference.md](docs/reference.md)), and never send messages to sessions you did not start.
- If you change what setup writes to a machine, update `docs/reference.md` and the uninstall code together.
- If you change a limit or a security check, update [docs/security.md](docs/security.md).

## Where things are written down

- [docs/README.md](docs/README.md) is the index.
- Product principles: `docs/principles.md`. Read them before a design choice, and add to them when the owner sets a new one.
- Current docs: `docs/setup.md`, `docs/reference.md`, `docs/security.md`, `docs/troubleshooting.md`.
- Design history (decisions and early plans, not kept up to date): `docs/archive/`, `docs/decisions/`. Read `docs/decisions/` before you change an architectural choice, and add a new numbered file there when you make one.
- Releasing: [RELEASING.md](RELEASING.md).

## Screen previews

Run `scripts/screens.sh [directory]` to render the golden TUI scenes as ANSI files and PNGs. This uses the pinned Freeze developer tool and does not add it to the binary.
