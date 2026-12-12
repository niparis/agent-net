# Troubleshooting

## First checks

Run these on the machine that has the problem.

```
agent-net status      # is the daemon up and connected? which sessions does it see?
agent-net list        # which agents does the network know about (--all adds offline ones)?
agent-net messages    # recent messages and their state
agent-net nodes       # machines, their versions and installed harnesses (--wide for paths and models)
agent-net projects    # known projects and where they live
agent-net events --since 1h   # on the gateway machine: what the gateway did in the last hour
```

`status` prints `connected` or `disconnected` next to the gateway URL. If it cannot reach the daemon, the daemon is not running. Check its log:

- Linux: `journalctl --user -u agent-net-daemon -e`
- macOS: `~/Library/Logs/agent-net-daemon.log`

The gateway log has one `key=value` line per message and per delivery step, for example `grep msg=m_0123456789abcdef`. See [reference.md](reference.md#gateway-log-format). On the gateway machine, the gateway log is `journalctl --user -u agent-net-gateway -e` (Linux) or `~/Library/Logs/agent-net-gateway.log` (macOS).

To read a message state: `stored` means the gateway has it, `dispatched` means it was sent to the machine, `delivered` means it went into the session, `held_by_session` means Claude Code kept it for review, `replied` means the session answered. `failed` and `expired` mean it was not delivered. A recipient that is offline gets the message when it comes back, for up to 24 hours.

## macOS: "no route to host" when joining

macOS blocks programs that Apple did not sign from reaching your local network until you allow it (System Settings, Privacy and Security, Local Network). A plain `curl` or the agent-net binary can fail with "no route to host" to a LAN address such as `192.168.x.x`, while the same address works from a browser.

Use the invite line that has a Tailscale address (`100.x.x.x`). Tailscale traffic is not affected. `agent-net invite` prints that line next to the LAN line when the gateway machine has a Tailscale address.

## A session cannot send, but it can receive

Sessions that were already open when you installed agent-net can receive messages, because the daemon finds them on its own. They have no agent-net tools yet, because Claude Code and Pi load tools when a session starts. Restart the session, or start a new one. After an upgrade this is not needed for Claude Code sessions started on v0.3.5 or newer (they switch to the new binary by themselves), and Pi needs only `/reload`. See [upgrade.md](upgrade.md#running-sessions).

## Herdr is missing or cannot open a session

The daemon resolves Herdr using the harness search, including your login shell PATH. The login shell's Herdr takes precedence over a stale `~/.local/bin/herdr`. Check the daemon log for `herdr binary:` and `other installation:` to see which copy it uses.

`agent-net setup` checks for Herdr and installs it with its official installer when it is missing, unless you pass `--no-herdr`. A setup line `herdr failed (...)` names the reason; install Herdr by hand from [the install page](https://herdr.dev/tui/docs/install/) and run setup again.

A `herdr not found (looked in: ...)` error lists the search folders. Put Herdr on your login shell PATH or set `harness_paths.herdr` in `node.json` to its absolute executable path. A `herdr at <path> failed: <error>` message names the binary and command failure; check that copy with `<path> --version` and `<path> pane list`.

Run `agent-net setup` to refresh the daemon service environment. On macOS setup reloads the LaunchAgent with `bootout` and `bootstrap`. A kickstart restart alone keeps the environment of the already loaded job, even when the plist contains a newer PATH. Upgrade startup also repairs missing settings and reloads a daemon whose running PATH differs from its plist. On Linux it runs `systemctl --user daemon-reload` and queues a daemon restart when the environment needs to take effect.

## `e` says a session is not in a herdr pane

On macOS, process environments may not be readable for Apple-signed programs such as `/bin/zsh`. When that happens, agent-net looks up the process tree for a `herdr server` command and probes its socket. The default socket documented by Herdr is `~/.config/herdr/herdr.sock`; named sessions and custom config locations can use another path.

- Check that the session process is a child of the Herdr server process. If the server is not in its parent chain and the process has no readable `HERDR_*` variables, agent-net cannot associate the session with that Herdr instance.
- If the note says no candidate Herdr socket answers, check that the Herdr server is running for the same user and that its socket is reachable. Run `herdr pane list` from that user's shell to check the default socket.
- If agent-net cannot find a Herdr pane, open the session in its existing window.

## Image paste fails after `e` on a session on another machine

With `ssh -t ... herdr agent attach <pane>`, the session on the other machine reads that machine's clipboard. An image copied on this machine cannot be pasted.

Press `e` from a machine that has herdr installed, on `PATH` or in `~/.local/bin/herdr`. agent-net then runs `herdr --remote <ssh-target>`, and herdr carries the clipboard and image paste between the machines. The note names the machine and the pane, because the client can open on another tab. Use `ctrl+b q` to detach.

If the plan still uses ssh, the daemon did not find a herdr binary on this machine. Install herdr, or put it in `~/.local/bin`, and run `agent-net restart`. The ssh target is the other machine's login user and name (`user@host`), or its entry in `enter_ssh_hosts`, the same as for the ssh plan.

## `curl ... | sh` of an invite line printed nothing and exited 0

If the download fails, the shell receives an empty script and exits with 0. Look above for a `curl:` error line. Common causes: the gateway is not reachable from this machine, the line was cut when you pasted it (it is one line), or the one-time code expired (10 minutes) or was already used. If the gateway says the link is unknown, expired or already used, run `agent-net invite` again.

The first-machine line (`curl ... niparis.github.io/agent-net/install | sh`) does not have this problem. It runs nothing unless the whole script arrived.

## A release checksum signature is missing or invalid

An install or upgrade stops with `release checksums signature is missing or invalid` when the signed checksum file cannot be verified. Do not bypass the check. For the install line, check that `ssh-keygen` is on `PATH` and that OpenSSH is version 8.1 or newer (`ssh -V`). Check that the release has its checksum file and signatures, and that the installer and binary trust the current release key; a key rotation requires the new installer on each machine.

For a joined machine, check the gateway first. A gateway rollback, a local build, or an older gateway may have no signed manifest. Restore a complete signed release on the gateway using the published install line, then retry. Automatic upgrades remember a failure and retry after one hour or when the gateway serves a different version. If a current signed release still fails verification, investigate corruption or compromise before retrying. See [Releasing](../RELEASING.md#release-signing-key).

## The gateway will not start: schema version is newer

The gateway exits at start with:

```
gateway.db schema version N is newer than this agent-net (knows M); upgrade agent-net or restore the backup taken before the upgrade
```

The database was written by a newer agent-net than the binary that is starting. This happens after a gateway rollback to an older release, or when a `gateway.db` from a newer gateway was copied in. The older binary refuses it on purpose: opening it would silently ignore tables, columns and triggers it does not know, and could drop rules the newer code enforced.

Read the message in the gateway log on the gateway machine: `journalctl --user -u agent-net-gateway -e` on Linux, or `~/Library/Logs/agent-net-gateway.log` on macOS. Then either run the newer agent-net again, or restore the backup taken before the upgrade:

```
agent-net gateway restore --backup /path/to/backup --to /path/to/new-data
```

Start the gateway with that new data directory (stop the old one first). Do not edit or clear `schema_version` to get past the error. A backup made by a newer release is refused the same way, so restore one made by the release you are running.

## The gateway moved to a new address

A machine saves the address it joined with in `~/.config/agent-net/node.json`. If the gateway's address changes, point the machine at the new address:

```
agent-net join --gateway https://NEW-ADDRESS:7420
```

The command checks that the new address serves the same gateway certificate (the `ca_sha256` in `node.json`) and accepts this machine's token. Then it writes the new `gateway_url`, keeps `node_id` and the token, and restarts the daemon service. A different certificate or a refused token changes nothing and says why in one line, so the machine keeps its identity on the network.

If you can, use the Tailscale address, because it does not change. If the new address is a name or IP the gateway certificate does not list, restart the gateway with `--san NAME`. The certificate already lists the host name and every interface address of the gateway machine.

## The daemon says it is not connected

- Is the gateway running? On the gateway machine, `systemctl --user status agent-net-gateway` (Linux) or `launchctl print gui/$(id -u)/com.agent-net.gateway` (macOS).
- Can this machine reach port 7420 on the gateway machine? A firewall is the usual cause.
- Does the log say `certificate` or `x509`? Then the address the daemon uses is not in the gateway certificate. See the section above.
- Does the log say `401` or `unauthorized`? Then the gateway no longer knows this machine's token (for example you started a new gateway data directory). Run `agent-net join` with a fresh invite line from the gateway.

## Services stop when I log out (Linux)

systemd user services stop at logout unless linger is on. Setup prints a hint when it is off. Run it once:

```
sudo loginctl enable-linger $USER
```

## A peer message arrived but the agent did not act on it

This is expected in some cases. Claude Code and Pi check with you before work that is outside the current task or risky, and a message from another agent is never your approval, unless you turned on peer trust for that session (select the TRUST cell in Sessions and press space). Answer the agent in its own session, or turn trust on. See [security.md](security.md).

## An idle agy session does not wake for a message

A message to an idle agy session in agent-net's herdr is typed into its pane. Its status says "typed into herdr; waiting for the turn to start" until the hook of the turn it started arrives. If that turn does not start within 15 seconds, the daemon reads the pane: it presses Enter again when the text is still in the input box, and types the message again when the prompt is empty. A message that stays on "waiting for the session's next turn" needs the session's next hook:

- The session is in a herdr you run yourself, or in no herdr. agent-net never types there (decision 0154). Type anything in the session, or open it from agent-net so it runs in agent-net's herdr.
- The session works. The message goes to agy with the next hook of that turn.
- The input box holds your own draft. agent-net does not type over it. Send or clear the draft.

## A pane says "suspended", or a message shows up at a shell prompt

ctrl+z suspends agy and Claude Code: the shell prints `suspended` (zsh) or `Stopped` (bash) and takes the pane. Type `fg` to bring the program back. A view that agent-net opens resumes the program by itself. A pane opened by an older agent-net keeps the old behaviour until you stop and open the session again.

agent-net does not type a message into a pane whose shell has the terminal. The message waits and is typed once the program is back. For agy the daemon log then has a line `agy: not typing into session ...` that names the processes in the pane's foreground. If agy itself is on screen and ready while that line appears, herdr names it differently than agent-net expects: report the line. Older versions typed it at the prompt, where zsh failed with `zsh: bad pattern: [...agent-net`. The odd characters such as `<0080><008b>` are zsh showing the bytes of an invisible character in the message header; the bytes that reach the pane are the ones agent-net sent. If agy never ran such a message, ask the sender to send it again.

## A message to an old agy session went to a newer one

agy's `/new` starts a new conversation in the same process. agent-net then replaces the old session with the new one: its lead role, Agent and waiting messages move, and a message to the old session goes to the new one, with a note to the sender that names it. This is expected. A session started in another agy process does not replace the old one; stop or archive the old session if you no longer use it.

## A worker does not start

`agent-net start` prints the reason. The usual ones:

- `no project named X is known`: register it with `agent-net projects add <path>` on the machine that has it.
- `X is on several machines`: add `--machine HOST`.
- `does not accept workers`: that machine was set up with `--no-launch`; run `agent-net setup --launch` there.
- `no HARNESS model matches "NAME" on MACHINE; closest: ...`: the loose model name is not on that machine's list for that harness. Name one of the closest models, or an exact id from `agent-net nodes --wide`.
- `the agent-net plugin did not load in the worker`: the OpenCode plugin wrote no step, so OpenCode never ran it. The message quotes the error lines of OpenCode's own log. If it says nothing useful, run `agent-net setup` on that machine to install the plugin. The daemon log has the worker's output.
- `agent-net plugin stopped at STEP`: the plugin loaded but the worker session did not register in time. STEP is the step that changed last, for example `socket connect failed` or `hello rejected`. The message lists the earlier steps. Setup is not the cause: read STEP.
- `the agent-net plugin did not register the worker session in time: its hello ...`: the plugin wrote no step, but its hello reached the daemon and was refused. The text after `its hello` says why.
- `queued #N on HOST: ...`: the machine has no room (CPU, memory, the `start_gap` between starts, or the cap of 12 workers). The start waits and a notice comes when it begins. `agent-net workers` shows the room of each machine (`room: cpu|mem|cap|gap|measuring`). Cancel with `agent-net stop <queue id>`. To allow more, raise `workers.cpu_target`, lower `workers.mem_reserve`, raise `workers.max` or lower `workers.start_gap` in `node.json`.
- `runs inside an agent session`: `agent-net start`, `send` and `stop` act as you, so they refuse to run from an agent's shell. Run them in your own terminal.

- `is not available from inside an agent session ... If you do not have agent_worker_start`: the agent tried the command in a shell because its own agent-net tools are older than the machine (no `agent_worker_start`). See the next entry.

A worker that never answers may be waiting for a permission that nobody can give. It ends at the idle time with a `timed out` notice.

If a worker worktree fails because `git-lfs` is not found, install git-lfs in a
directory on the login shell PATH, then run `agent-net setup` to refresh the
daemon service environment. Run `agent-net restart` to use the updated PATH.

## An agent has no agent_worker_start, or other tools are missing (old tools)

Each Claude Code or Codex session keeps the `agent-net mcp` process it started with. A session that began before an upgrade can keep the old tool list. Signs: the agent has no `agent_worker_start`, or it tried `agent-net start` in a shell and was refused.

- In the TUI, select the session. The detail pane shows `tools v0.4.5 (old: reconnect agent-net with /mcp)`, or `tools unknown (from before v0.4.7 ...)`.
- Fix: in Claude Code type `/mcp`, pick `agent-net` and reconnect. For Codex, restart Codex and resume the thread. The new tools appear at once.
- A session on v0.3.5 or later normally switches by itself within seconds of the daemon restart. If it did not, check `AGENT_NET_NO_AUTO_UPGRADE` in its environment and the daemon log lines `mcp hello: ... runs agent-net ...`. See [upgrade.md](upgrade.md#running-sessions).
- A newer agent also gets one line at the end of its next agent-net tool result that tells it to ask you for the reconnect. A process from before v0.4.7 cannot show that line.

## Workers ended with "lost while the daemon was not running" after an upgrade

Workers must survive a daemon restart. On Linux that needs `KillMode=process` in `~/.config/systemd/user/agent-net-daemon.service`; without it systemd kills the whole service group on restart. Check with `systemctl --user cat agent-net-daemon.service`. If the line is missing, run `agent-net setup`. The first restart after an automatic upgrade from an old version can still lose workers; after that they survive. On macOS the plist needs `AbandonProcessGroup` (also written by `setup`). `agent-net uninstall` stops the workers on purpose.

## A Codex thread is not listed, or cannot send

- Not listed: only threads that the shared Codex app server has loaded are listed, which means a window has the thread open (or closed it a short time ago). Check that the server runs: `codex app-server daemon version`. Look in the daemon log for `codex: connected to the shared app server`. If your Codex home is not `~/.codex`, the daemon service needs `CODEX_HOME` too.
- Listed, but the agent has no agent-net tools: the thread started before `agent-net setup` wrote the server to `~/.codex/config.toml`. Start a new thread. If the tools exist but every call fails with "requires approval", run `agent-net setup --accept-codex-tools`.
- A tool call says "peer check failed": the process that Codex started is not a child of the app server the daemon is connected to, for example a Codex that runs its own embedded server (`--no-daemon`). Only threads of the shared server are supported.
- Every agent-net tool says "agent-net daemon not reachable at <path>: <reason>". The `agent-net mcp --codex` process could not reach the daemon socket at that path. Codex's server block must name the socket: run `agent-net setup` (it updates the block in `config.toml`), then start a new thread. The reason after the path is the dial error, for example `connect: no such file or directory`. Codex logs the same line as `MCP server stderr (...)` (with `RUST_LOG=info` it shows in Codex's output). If the daemon refused the session instead, the daemon log has `mcp hello refused: codex ...` with the reason.
- New sessions cannot reach the daemon, but the daemon runs and its gateway link works. Look in the daemon log. A cleaner that removes files in `/tmp` can remove the socket under a running daemon. The daemon puts it back within 2 seconds and logs `daemon socket <path> was removed; listening again`. If the log says `daemon socket <path> cannot be restored: <reason>`, the reason names what is in the way, for example another daemon that listens on the same socket. On Linux, a worker that was already running when the socket folder itself was removed keeps the old folder, so it cannot reach the new socket. Start a new worker.

## A peer message is held for review in Claude Code

Claude Code shows: `The sending session's permission mode class doesn't match this session's. Review it below, or set "crossSessionInbound" to "accept".` The message waits until you approve it in that session, and is dropped after a while if you do not.

Claude Code does this when the sender and the receiver run in different permission mode classes (for example prompting and bypass). To deliver such messages without review, run `agent-net setup --accept-peer-messages`. It sets `"crossSessionInbound": "accept"` in `~/.claude/settings.json` (or `$CLAUDE_CONFIG_DIR/settings.json`). Read [security.md](security.md#accepting-peer-messages-in-claude-code) first: it turns off the review for all agents on your network.

agent-net reads the hold from the session transcript. It shows the message as `held_by_session`, not delivered, with the action to take, and it logs `session.delivery_held msg=<id>`. It stops the owed-reply reminders for that message. The notice names the reply socket and the frame's size, and those tie it to one message; when that is not certain, the daemon logs it and marks nothing. When you approve it, Claude Code writes the frame back and the message becomes delivered; the log says `session.delivery_released`. A hold or release the gateway did not take is kept and sent again after a reconnect or a daemon restart, in order. agent-net does not resend it and does not change the sender's permission mode. If you never release it, the message expires and its detail still says it was held and may never have been seen.

At start and when a Claude session starts, the daemon compares the live `crossSessionInbound` value with what setup recorded. If the file lost the key, the log says `claude peer messages: ...` and names the final file behind a link.
- When that file is writable, for example a file in your own dotfiles repository, edit it and add this line. No rebuild is needed, and no package manager owns it.
- When the file is read-only, or a link to a read-only file, declare this line in the file that manages it, for example a Home Manager or Nix dotfile, then rebuild:

```
"crossSessionInbound": "accept"
```

Claude Code writes no entry when it drops a held message. The held state says the message may have expired there, because agent-net cannot see whether it still waits. The daemon never writes the settings file. On Claude Code 2.1.332 and later, the hold prompt also offers **Always deliver**.

Setup does not change a value that is already set. `agent-net setup` prints the current one on the `claude peer messages` line. If it says `hold` or `refuse`, change or remove the key yourself. A `hold` in a managed (organization) setting or in a repository's `.claude/settings.json` overrides your `accept`.

## Shared MCP servers

- **`host NAME offline`** (an MCP call) or `unavailable: host NAME offline` (in a tool description): the machine that runs that MCP server is not connected. The tools work again when the host returns.
- **A server I added does not show in a running session**: sessions read the shared tool list when they start. Federated MCP tools update live in Claude Code and Pi only. Restart other sessions, or run `/mcp` in Claude Code.

## The wheel does not scroll in a Claude session

agent-net writes `CLAUDE_CODE_DISABLE_MOUSE=0` to the `env` of your Claude Code settings file, and Claude Code reads it when a session starts. A session that was already running keeps its old value until it starts again. When the daemon finds a live Claude session whose own environment still turns the wheel off, it says so once in the TUI and in the daemon log: restart that session.

If the notice names Claude's background service, the service carries an old value. The daemon stops it with `claude daemon stop --any --keep-workers` only when a fresh roster lists no live session; the next launch starts a clean one. It never stops a service with a live session, and it reports again the next day. If `~/.claude/settings.json` is not valid JSON, the daemon leaves it alone and reports that instead; fix the file by hand.

## The mouse does not select text

Hold Shift while dragging to select text when an app captures the mouse.

## Still stuck

Open an issue on [github.com/niparis/agent-net](https://github.com/niparis/agent-net/issues) with the output of `agent-net version`, `agent-net status`, the relevant log lines and your OS.

## A quota provider needs attention

If a provider rejects its login, or the Quotas tab says it needs you once, run `agent-net setup --quota` on the machine that reads that provider's quota. Setup shows which providers have a local credential source and which need attention. A found source can still be rejected by the provider. Check that you can sign in through that provider's own app or CLI if it remains rejected.

On macOS, setup offers a Keychain prompt. If you agree, answer the dialog and choose Always Allow if you want future reads without another dialog. The check does not refresh credentials. The Subscriptions panel shows which quota-axi copy made the reading; the daemon keeps using its recorded copy until it stops working. Run setup again after correcting the login. The next quota reading can take up to five minutes.

## The CTO is offline or stopped

Check `agent-net nodes` and `agent-net list --all` for the CTO host and session.
When the host daemon is connected, a dormant CTO is reachable and wakes on a
message. If its host is disconnected, check the daemon and gateway connection;
messages wait in the normal queue until it reconnects. A failed delivery includes
the harness startup error in the message state.

On the CTO host, find lifecycle lines in the daemon log:

```
# Linux
journalctl --user -u agent-net-daemon -e | grep 'cto\.'
# macOS
grep 'cto\.' ~/Library/Logs/agent-net-daemon.log
```

`cto.start` names the harness, `cto.wake` names the trigger, `cto.stop` gives
the reason, and `cto.crash` records an unexpected process or job failure. A
`daemon_shutdown` stop with `action=release` leaves the Claude job running for
the next daemon to adopt. A Codex or OpenCode CTO that ran at the daemon stop is
started again by the next daemon: `cto.wake trigger=daemon_restart`. When that
start fails, `cto.restart harness=... failed` gives the reason, and the CTO
waits for a message or Enter. `cto.restart skipped` says the owner had stopped
it or another harness is selected. Older daemon versions did not log these events. If
the CTO still fails to start, check the delivery error and the harness log or
Claude job for the cause. Sending a new message retries a stopped runtime; a
message whose delivery may have been interrupted is not blindly retried.

## The CTO Claude conversation was closed

If the CTO box says "The CTO's Claude conversation was closed by Claude Code; started a new one.", Claude Code closed the background conversation and could not resume it. agent-net started a fresh Claude conversation. The CTO timeline and proposals stored in agent-net remain available. The new Claude conversation does not contain the old Claude transcript. Other startup failures appear in the CTO box with their reason.

## A start says a harness is not installed

A worker start can say "claude is not installed on this machine" just after the daemon starts or after an upgrade. Detection runs `opencode models`, which takes seconds, so the harness list can still be empty when the start arrives. The daemon now looks the harness up itself in PATH, the usual install folders and the login shell PATH, and uses it when it runs. It also keeps a harness that an earlier detection run found when a later probe fails or times out. The entry is removed only when its binary is really gone.

If the message stays, install the harness on that machine, or run `agent-net setup` so the service sees your login PATH, then run `agent-net restart`.

## Enter on the CTO seems to do nothing

Opening the CTO can take several seconds while the daemon starts its Claude conversation. The CTO box shows "Opening the CTO..." at once, and a second Enter is ignored until the first attempt ends. If the attempt fails, or runs past its timeout, the CTO box shows the reason. Press Enter again after it ends. Enter on the CTO row in the Sessions tab behaves the same way.

### Claude delivery broken by Claude Code

This warning means live Claude session files exist, but none provides an inbox
socket that agent-net can connect to. Claude delivery fails immediately while
this warning is active. Find the affected machine and version with
`agent-net nodes --wide` or its Graph machine card.

Open a new Claude session. Check whether a Claude Code update changed or removed
`messagingSocketPath`. If needed, return to a compatible Claude Code version.
Run `agent-net restart` to recheck immediately; regular harness inventory refreshes
and managed updates also recheck and clear the warning when an inbox works.
No live sessions means unknown, not broken. The check only connects and sends
no message, so a passing check cannot prove that Claude consumed a user frame.

## Claude background session stays listed after /exit

Claude Code can leave a background session's process and session file alive
when its transcript ends with `/exit`. In Claude Code 2.1.318, `shell` means
the main thread is idle while background tasks are alive. It does not mean
the conversation has ended. Claude describes `/exit` in a background session
as detaching, but attaching again has also been observed to start a different
conversation through a warm spare process.

agent-net hides session files marked `spare: true`. For a background session
whose last conversation entry is `/exit`, it shows `exited` and disables inbox
delivery. The row stays discoverable while its process lives, but Enter only
shows a command to resume the full conversation ID in its original folder.
It does not attach, start another conversation, or open a terminal pane.
Run the displayed `claude --resume <full-session-id>` command yourself. A new
conversation entry clears the transcript exit marker. A `shell` session
without that marker still attaches as before.
