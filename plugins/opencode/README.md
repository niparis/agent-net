# agent-net plugin for OpenCode

Connects OpenCode v2 sessions to the local agent-net daemon. OpenCode sessions can then list other agent sessions, message them, and receive their messages. See [docs/opencode.md](../../docs/opencode.md) for how it works.

- One OpenCode background service hosts all sessions, so one plugin instance serves many sessions. The plugin keeps one daemon connection per session (`hello` with `client:"opencode"`, `native_id` = the OpenCode session ID).
- A session registers when it shows up (`session.created`, or any later activity), and is dropped on `session.deleted` / `session.archived`. `session.execution.started` and `succeeded` / `failed` / `interrupted` send `busy` / `idle`, but only for the root session: a sub-agent's run does not change its root's status.
- `hello` carries `opencode_activity`, the time of the last real turn: a new prompt or the session going busy. A reload, discovery or a view claims no activity, so a session the owner stopped stays stopped until someone prompts it.
- Sub-agent sessions (with a parent) speak through their root session.
- A pushed message is delivered with `ctx.session.prompt({sessionID, text, delivery: "queue"})`: it wakes an idle session and waits behind a busy turn. The text has the same footers as the Pi extension.
- Tools: `agent_sessions_find`, `agent_machines_find`, `agent_announce`, `agent_message_send`, `agent_message_reply`, `agent_messages_find`, `agent_project_add`, `agent_projects_find`. Same parameters and same short text output as the Pi extension.
- Reconnects with backoff (1 s, doubling to 30 s) if the daemon is down. OpenCode works normally without it, and the tools answer "agent-net daemon not reachable".

## Install

`agent-net setup` writes the plugin to `~/.config/opencode/plugins/agent-net.ts` (or `$XDG_CONFIG_HOME/opencode/plugins/`) when that directory exists, and the generated catalog to `~/.config/opencode/agent-net/tools.gen.ts` beside it. The catalog is not in `plugins/`: OpenCode loads every file there as a plugin, and the catalog exports no plugin, so OpenCode fails the whole plugin load. OpenCode loads every file in `plugins/` by itself. OpenCode 2.2 hot-loads it within seconds. If the tools are missing in a session, restart the service when no session is busy:

```sh
opencode service restart
```

To develop it, link both files where setup writes them (setup leaves a symlink alone when it already holds the current file):

```sh
mkdir -p ~/.config/opencode/agent-net
ln -s "$PWD/plugins/opencode/agent-net.ts" ~/.config/opencode/plugins/agent-net.ts
ln -s "$PWD/plugins/opencode/tools.gen.ts" ~/.config/opencode/agent-net/tools.gen.ts
```

## Socket path

`$XDG_RUNTIME_DIR/agent-net/daemon.sock`, or `/tmp/agent-net-<uid>/daemon.sock` if `XDG_RUNTIME_DIR` is unset. Set `AGENT_NET_SOCKET` (in the environment of the OpenCode service) to use another path.

## Testing

```sh
plugins/opencode/typecheck.sh
```

It installs `@opencode/plugin` into a temporary directory (OpenCode bundles these types in its binary) and runs `tsc --noEmit`. For an end-to-end run, see "How to test" in [docs/opencode.md](../../docs/opencode.md).
