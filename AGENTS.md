# AGENTS.md

Notes for coding agents working on this repository. For what the project is, read [README.md](README.md).

## Build and check

Go 1.27.3 or newer. If `go` is not on your `PATH`, add it first.

```
go build -o agent-net ./cmd/agent-net
gofmt -l .           # must print nothing
go vet ./...
scripts/test-changed.sh
```

- **Run `scripts/test-changed.sh` before you hand back, and nothing wider.** It runs only the tests your diff needs and checks temp cleanup when a file under `scripts/` changes. Never run a whole package, a `-race` run, a repeat or load run, or the full suite: the merge queue's CI is the single test gate ([decision 0164](docs/decisions/0164-merge-queue-is-the-single-test-gate.md)). List what the script ran in your hand-back.
- **Guidance text** changed: run `go test ./internal/guidance ./internal/agentfiles` with `-update`. **Tool, guidance or catalog text** changed: run `go generate ./internal/daemon/ctoskill ./internal/featuremap`.
- **SQL in `queries.sql` or a migration** changed: run `go generate ./internal/db/...`. It runs the sqlc that `scripts/sqlc.sh` pins.
- **A plugin or tool name** changed: run `plugins/claude/test-agent-net-workers.sh` and `plugins/pi/typecheck.sh`.
- **Entering or opening sessions** changed (`internal/daemon/enter.go`, `herdr*.go`, the TUI's enter path): keep [decision 0046](docs/decisions/0046-open-sessions-in-herdr.md), never fall back to `ssh` while a local herdr exists, and run `internal/daemon/enter_herdr_test.go`.
- `install.sh` changed: `sh -n install.sh`.
- If the sandbox blocks unix sockets, socket tests skip themselves and CI runs them. A new test helper that opens a unix socket calls `testsock.Skip(t)`.
- If the sandbox refuses openpty, pty tests skip themselves and CI runs them. A test that opens a pty calls `testpty.Skip(t)`.

## Rules

- **Never hold a daemon or gateway lock across a call** to the gateway, another process or the database. The rule checker (`tools/rulecheck`, B12) enforces it; `tools/rulecheck/lockcall.baseline` may only shrink.
- **Tests never touch the real user setup.** Point them at temp dirs with `AGENT_NET_CONFIG_DIR`, `AGENT_NET_STATE_DIR`, `AGENT_NET_SOCKET`, `AGENT_NET_GATEWAY_DATA`, `AGENT_NET_CLAUDE_SESSIONS_DIR` and a temp HOME. Never message sessions you did not start.
- **Tests stay light:** localhost only, no busy loops, no sleep over 2 seconds (use a polling helper).
- **Migrations are append-only.** Add a new one at the end; never rewrite a shipped one.
- **Prefer a capability check to a version gate.**
- **Bump the screen topics when you write a value a screen shows.**
- **Check an adapter fix on the real program,** not only on the fakes.
- Pure Go only: no cgo. SQLite is `modernc.org/sqlite`.
- Tests are required for new behaviour and every bug fix; write the failing test first.
- Never commit secrets, tokens, real node IDs, join strings or personal host names.
- Never hand-edit generated files or `CHANGELOG.md`.
- A change to what setup writes updates `docs/reference.md` and the uninstall code. A change to a limit or security check updates `docs/security.md`.
- Docs are plain English with short sentences. No em dash anywhere.

The full lessons, with what happened, are in [docs/lessons.md](docs/lessons.md).

## Layout

| Path | What |
|---|---|
| `cmd/agent-net` | the binary and its subcommands |
| `internal/gateway` | gateway: TLS, enrollment, directory, message store |
| `internal/db` | the gateway's SQLite engine, schema and migrations; `internal/db/<domain>` holds sqlc queries |
| `internal/daemon` | daemon: gateway link, local socket, caller checks, outbox, harness adapters |
| `internal/mcpserver` | the stdio MCP server for sessions |
| `internal/protocol` | types and limits shared by all parts |
| `internal/setup` | `setup`, `invite`, `uninstall`, service files |
| `internal/guidance` | the guidance text written to agent instruction files |
| `internal/tui` | the TUI |
| `plugins/` | the Pi, OpenCode and Claude Code plugins (embedded in the binary) |

## Where things are written down

[docs/README.md](docs/README.md) is the index. Read `docs/principles.md` before a design choice and `docs/decisions/` before you change an architectural one; add a numbered decision file when you make one. Releasing: [RELEASING.md](RELEASING.md).
