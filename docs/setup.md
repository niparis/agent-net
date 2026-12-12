# Setup

An agent is a chartered identity; a session is its running process. The CTO is the advisor for the whole network. See [decision 0036](decisions/0036-primitives.md) for the terms used here.

One machine runs the gateway. Every machine, including that one, runs one daemon. You add a machine by pasting one line. For a shorter version, see the [README](../README.md#quickstart). For files, variables and flags, see [reference.md](reference.md).

## 1. The first machine (the gateway), once

```
curl -fsSL https://niparis.github.io/agent-net/install | sh
```

The script downloads `checksums.txt` and its SSHSIG from the latest GitHub release, verifies the signature with `ssh-keygen -Y verify`, then downloads `agent-net-<os>-<arch>` and checks its SHA-256 against the signed file. The script needs OpenSSH 8.1 or newer, including `ssh-keygen`; if verification is unavailable or fails, it stops. It installs the binary to `~/.local/bin/agent-net` (through a temp file and a rename). Then it picks a mode from what it finds on the machine and prints it. If gateway data exists (`~/.local/state/agent-net/gateway/ca.pem`), it updates the gateway. Else, if the machine already joined (`~/.config/agent-net/node.json`), it updates the binary and runs `agent-net setup`, which skips the join and refreshes the daemon service and the integrations. Else it is a fresh machine and becomes the gateway. In gateway mode the script also downloads the binaries for Linux and macOS (amd64 and arm64) into `~/.local/share/agent-net/dist`, which the gateway serves, and then runs `agent-net setup --gateway`. Other machines do not use this line. Open `agent-net` and ask the CTO to add one; it prints a line to paste there. Make sure `~/.local/bin` is on your `PATH`. The script prints the line to add if it is not, and `agent-net setup` prints the same line for your shell when it runs in a terminal: `~/.zshrc` for zsh, `~/.bashrc` (or `~/.bash_profile` on macOS) for bash, `~/.profile` for other shells. Setup never edits those files itself.

Overrides: `--gateway` forces gateway mode. `--client` installs the binary and runs `agent-net setup` (no join, no gateway). `--binary-only` only installs the binary and prints the next steps. `--version vX.Y.Z` installs that release instead of the latest. To pass an option through the pipe, use `sh -s -- --client`. `AGENT_NET_BASE_URL` replaces the download URL (for tests). `AGENT_NET_NO_SERVICE=1` is passed on to setup.

From source, run `scripts/dist.sh` instead of the install line. It builds the four binaries into the same dist dir, copies the right one to `~/.local/bin/agent-net`, and sets the version from `git describe`. Then run `agent-net setup --gateway` yourself.

`setup --gateway` installs and starts the gateway (on `0.0.0.0:7420`) and the daemon as services, and joins the gateway host to its own network. The server key is kept in `server-key.pem` in the gateway data dir, so the pin in invite lines stays the same across restarts.

On Linux, if setup prints a hint about `loginctl enable-linger`, run that command. It keeps the services running when you are logged out.

## 2. Add a machine

Open `agent-net` on any machine of the network and ask the CTO to add a machine. It prints one line:

```
curl -fsSL -k --pinnedpubkey 'sha256//...' 'https://192.168.1.10:7420/install/ABCD2345' | sh
```

If the gateway has a Tailscale address, it prints a second, labelled line for it. Paste the line in a shell on the Mac or Linux machine. That is all.

The line works for 10 minutes and for one machine. `-k` is safe here: `--pinnedpubkey` checks the gateway's key, and the install script then checks the gateway CA by its SHA-256.

The script downloads the binary to `~/.local/bin/agent-net` and runs `agent-net setup`. Setup prints one line per step:

```
join                  ok (node n_...)
daemon service        ok (restarted)
integrations:         7 of 7 on (your network settings)
claude code           ok
claude peer messages  accept (set by agent-net)
claude workers mod    on (plugin agent-net-workers in the Claude skills folder)
herdr                 ok (found /home/you/.local/bin/herdr)
pi extension          ok
claude guidance       updated
agent guidance        ok
daemon status         connected to https://192.168.1.10:7420 as node n_...
```

Steps that do not apply say `skipped (reason)`. Setup:

- joins the gateway (skipped if this machine already joined the same gateway),
- writes and starts the daemon service (systemd user unit on Linux, launchd agent on macOS),
- registers the MCP server with Claude Code (`claude mcp add -s user agent-net`) if `claude` is found,
- asks one question for the seven integrations, or applies the answers your network already has (see [Integrations](#integrations)),
- checks for herdr and installs it with its official installer when it is missing, unless `--no-herdr` is given (see [Herdr](#herdr)),
- asks for the CTO title on the first machine only (see [CTO title](#cto-title)),
- registers the MCP server `agent-net` (`agent-net mcp --codex`) in `~/.codex/config.toml` if Codex is found (see [codex.md](codex.md)),
- writes the Pi extension to `~/.pi/agent/extensions/agent-net/index.ts` if `~/.pi` exists (a symlink to an older agent-net copy is replaced; any other symlink is left alone),
- writes the OpenCode plugin to `~/.config/opencode/plugins/agent-net.ts` and its generated catalog to `~/.config/opencode/agent-net/tools.gen.ts` if `~/.config/opencode` exists (a symlink to an older agent-net copy is replaced; any other symlink is left alone; the old `plugins/tools.gen.ts` is removed when agent-net wrote it; see [opencode.md](opencode.md)),
- adds the guidance text between `<!-- agent-net:begin -->` and `<!-- agent-net:end -->` in `~/.claude/CLAUDE.md`, `~/.pi/agent/AGENTS.md`, `~/.config/opencode/AGENTS.md` and `~/.codex/AGENTS.md`. Other content is never touched. An older unmarked `## agent-net: working with other agents` section is replaced by the marked block.

When setup finds no harness on this machine, it says to install one and sign in.

After the daemon connects, an interactive setup on a new network sets the model lists of the CTO, the chief of staff and the merger when they are not set. A network is new while it has no CTO, no chief and no merger. On a network that already has one, setup changes no list and starts nothing: it prints what each unset role uses. An upgrade and a setup with no terminal skip this step. It tries Codex, OpenCode and Claude Code in that order with one short hello each, and keeps the ones that answer. It never changes a list you already set. Setup prints one line per role, and a line with the reason when a harness did not answer. On the first machine it then starts the CTO and the chief on the first harness that answered. Setup needs no Claude Code for this. See decision 0171.

### CTO title

On the first machine only, setup asks what the CTO should be called:

```
What should your CTO be called? [CTO]
```

Enter keeps `CTO`. The title is 1 to 24 printable characters, with spaces at the ends removed. It cannot contain `[agent-net` or `<cross-session`, so it cannot look like a note that agent-net writes. The gateway stores it as the network setting `owner.cto_title`, so every machine shows the same name. Setup does not ask on a joining machine, a rerun, an upgrade, or a run without a terminal. Change it later in the CTO box with `m`, or ask the CTO. The title is for the owner's screens only: agent-net's notes and guidance always say `CTO`, so every agent sees the same fixed words.

### Herdr

[Herdr](https://herdr.dev/tui/docs/install/) is how you open and work in agent sessions, and Pi sessions need it. You do not install it by hand on a new machine. Setup uses the same lookup as the daemon: the path in `node.json` `harness_paths.herdr`, `PATH`, `~/.local/bin` and the login shell's `PATH`. If it finds herdr, it prints `herdr ok (found <path>)`.

If herdr is missing, setup runs herdr's official installer, `curl -fsSL https://herdr.dev/install.sh | sh`. That installs a user-level binary in `~/.local/bin` on Linux and macOS, for amd64 and arm64, and needs no sudo. Setup then prints `herdr installed (<version>, <path>)`. If the download or the installer fails, setup prints `herdr failed (<reason>; install it from https://herdr.dev/tui/docs/install/)` and goes on with the other steps. Install herdr yourself and run setup again.

`--no-herdr` skips the check and the install on a machine where you do not want herdr. `agent-net uninstall` keeps herdr: it is your tool, not agent-net's.

### Integrations

Setup asks one short question for the seven integrations:

```
Connect your agents fully? Recommended:
  - Claude: accept messages from your other agents
  - Codex: call agent-net tools without asking
  - Claude: hint which session to ask after an error
  - Claude: add your node's charter to each prompt
  - Claude: show "Needs you" in the TUI
  - Claude: show your workers above the prompt
  - Quota: read your subscription quotas with quota-axi
Details: docs/setup.md#integrations
Turn all on? [Y/n/c]
```

Enter or `y` turns all seven on. `n` turns all seven off. `c` asks one line per item, `<item>? [Y/n]`. `--all` and `--none` answer without a question. The per-item flags below override one item and are a local answer for this machine.

The first machine that answers stores the answers on the gateway as your network settings. Setup on any other machine applies them without asking and prints `integrations: 7 of 7 on (your network settings)`. A new or upgraded machine gets them with no step: its daemon applies them at start. A change made in the TUI reaches every machine at its next daemon start, or within a minute. In Settings (tab 5), Enter on the integrations row opens "Integrations (all machines)": space toggles an item, Enter saves for every machine, Esc cancels.

Each item, what it changes, and how to turn it off:

**Claude: accept messages from your other agents.** Claude Code holds a message from another session for review when the sender's permission mode differs from yours. Accepting delivers messages from any agent on your network without review, even from a session in a looser mode. A peer message still never counts as your approval. It sets `"crossSessionInbound": "accept"` in `~/.claude/settings.json` (or `$CLAUDE_CONFIG_DIR/settings.json`) and changes no other key. An existing value is never changed. The daemon checks the live value at start and when a Claude session starts; a managed file that lost the key is reported, and the daemon writes nothing. `--accept-peer-messages` and `--no-accept-peer-messages` are the per-item flags. Uninstall removes the key only if agent-net set it and it is still `"accept"`.

**Codex: call agent-net tools without asking.** Codex asks before it calls an MCP tool, and refuses the call when its approval policy is "never". agent-net writes `default_tools_approval_mode = "approve"` for its own server only, in the marked block in `~/.codex/config.toml`, so Codex calls the agent-net tools (list, send, reply, start workers) without asking. Messages from other agents still never count as your approval. `--accept-codex-tools` and `--no-accept-codex-tools` are the per-item flags. Turning it off removes only the approval line and keeps the server. Uninstall removes the block.

**Claude: hint which session to ask after an error.** Setup adds a Claude Code hook, `agent-net hint`, to `~/.claude/settings.json`. After a failed tool call it checks the error text on this machine against your other online sessions (project, repository, folder, host). If one of them may own the failing service, Claude gets one line telling it to ask that session. Words that are only shared in general, such as "worktree" or "model", never name a session. No model is called. It adds `PostToolUseFailure` and `PostToolUse` with matcher `Bash`, each with a 2 second timeout, keeps every other hook, and keeps exactly one copy of each of its hooks when setup runs again. `--claude-hint-hook` and `--no-claude-hint-hook` are the per-item flags. Uninstall removes only our entries.

**Claude: add your node's charter to each prompt.** A second hook, `agent-net policy-hook`, runs on each prompt. It asks agent-net for the charter of the session's node and adds it as context. No model is called. It adds one `UserPromptSubmit` entry with a 3 second timeout and keeps every other hook. `--claude-policy-hook` and `--no-claude-policy-hook` are the per-item flags. Uninstall removes the hook, and the marked subagent files that older versions wrote.

**Claude: show "Needs you" in the TUI.** Hooks tell the local daemon when a Claude Code session waits for your permission or input, so the Sessions screen shows it as needing you, with what it asks, including the question of an `AskUserQuestion` dialog. A prompt or the answer to the dialog clears that. They add `PermissionRequest`, `Notification` (agent needs input and elicitation waits), `PreToolUse`, `UserPromptSubmit`, and `PostToolUse` and `PostToolUseFailure` for `AskUserQuestion` and `ExitPlanMode`, each with a 2 second timeout, and keep every other hook. The daemon brings them up to date at start after an upgrade. Only the local daemon is called. No model is called. Without the hooks the Sessions screen still shows a waiting Claude Code session, because Claude Code writes that state into its session file. `--claude-needs-hook` and `--no-claude-needs-hook` are the per-item flags. Uninstall removes only our entries.

**Claude: show your workers above the prompt.** Setup installs the `agent-net-workers` Claude Code plugin in `~/.local/share/agent-net/claude-plugins/` and puts one link, `agent-net-workers`, in the skills folder of Claude Code's config directory (`$CLAUDE_CONFIG_DIR/skills`, else `~/.claude/skills`). Claude Code loads a plugin there with no marketplace and no settings entry, so the window does not depend on your settings file ([decision 0187](decisions/0187-claude-workers-plugin-from-the-skills-folder.md)). If that folder is in a git work tree, setup also adds the line `/agent-net-workers` to that repository's `info/exclude`, once, so the link is never committed; it never writes `.gitignore`. In every Claude Code session on this machine it shows the workers that session started in a band above the prompt and on the status line, and a line when a worker ends. Each worker takes one row: a state symbol (`●` running, `✓` done, `✗` failed, stopped or timed out, `◌` queued), the worker's title, the harness and full model name, the run time, and the context percent while it runs or the end state once it has ended. Columns align across the visible workers. The title uses the remaining width and ends with an ellipsis when cut; a narrow pane drops the context column before the run time, and the model is never shortened. The row omits session IDs and token counts. A later setup run, the daemon at start, and an upgrade rewrite the folder when the files differ from the binary, and put a missing link back. After an upgrade, sessions that were already open need `/reload-plugins`. `--claude-workers-mod` and `--no-claude-workers-mod` are the per-item flags. A `--no` removes agent-net's link and leaves a disable you chose in Claude Code alone. A foreign entry with the link's name is never replaced. If an older agent-net registered the plugin from a local marketplace, setup removes that entry when your settings file is a regular file it may write; a settings file that is a link is never written, so the old copy stays until the entry is gone; while it runs, the daemon refreshes it, and when its enabled entry alone is lost, `agent-net setup --claude-workers-mod` removes the installed old copy so the skills copy can load. Both commands write Claude Code's plugin state, not your settings file. If the `claude` command is missing or fails, the step says so and setup continues. Uninstall removes the link, the folder and, when it may write the settings file, the old marketplace entry.

**Quota: read your subscription quotas with quota-axi.** agent-net reads your provider quotas with [quota-axi](https://github.com/kunchenguid/quota-axi). You do not install it by hand.

1. Setup looks for quota-axi in this order: the path in `node.json` `quota_axi`, `PATH`, `~/.local/bin`, and on macOS the nvm folders, `/opt/homebrew/bin`, `/usr/local/bin` and the global npm prefix.
2. If you have none, setup installs the pinned version with npm in `~/.local/share/agent-net/quota-axi`. It needs Node 22.19 or newer. agent-net never installs Node. Without it, setup prints: `quota-axi needs Node 22.19 or newer; install Node and agent-net installs quota-axi for you.` If npm cannot download it (a corporate registry or proxy can refuse it), setup prints a `quota-axi warning:` line with npm's reason, and the other steps still run. Fix the npm settings and run setup again, or run `agent-net setup --no-quota-axi`.
3. The daemon runs that copy at start and every 5 minutes. It calls `quota-axi --json --max-age 5m --no-credential-refresh`, so quota-axi never refreshes a login, and it never uses `--full`, so no account identity is read.
4. A copy you installed yourself always wins over the private one. The same install runs when the daemon applies a changed network answer.
5. The reading chooses the model for a loose name and refuses a start whose provider is exhausted.
6. `--quota-axi` and `--no-quota-axi` are the per-item flags. Turning the item off, and `agent-net uninstall`, remove the private copy. Without an answer it is on when quota-axi is installed or can be installed.

See [reference.md](reference.md#subscription-quotas) and [security.md](security.md#subscription-quotas).

A per-item flag is remembered in `~/.config/agent-net/integrations-local.json` and wins over the network answer on this machine. `agent-net uninstall` still removes what this machine installed, whether the answer came from the network or from a local flag. An answer cannot turn off a value the owner set by hand: setup reports it and leaves it alone.

## 3. Update a machine

On the gateway host, run:

```
agent-net upgrade
```

It downloads and verifies the latest release, replaces the binary (the old one stays as `agent-net.prev`), restarts the gateway and daemon services, and tells every connected machine to upgrade itself. It prints one line per machine. A machine that is offline is listed as such: run `agent-net upgrade` there when it is back. `agent-net upgrade --check` shows the versions and changes nothing, `agent-net upgrade --rollback` goes back to the previous binary on this machine. See [upgrade.md](upgrade.md).

From source: `scripts/dist.sh`, then `agent-net setup --gateway`. The install line from step 1 also still works to update a machine.

## 4. Check it

Start a Pi session on one machine and a Claude Code session on another. Ask one to use `agent_sessions_find`, then message the other. On either machine, `agent-net messages` should show the request as `replied` and the answer as `delivered`.

In the TUI, press `2` for Graph. Find an agent with `/`, then
press Enter for its charter card. Esc returns to the Graph with the same node
selected. The tabs are 1 Sessions, 2 Graph, 3 Quotas, 4 Messages and 5 Settings.

## Phone app

Run the gateway and its joined daemon under the same user on the gateway host.
Expose the connected apps listener over HTTPS and set its public URL. Open that
URL on the phone, then enter its code under Settings (tab 5) > Connected apps > a
in the TUI. Approve the owner app and its name. In Safari, use Share, then Add to
Home Screen. The page is the web console: Sessions, Graph, Changes and Messages, with the keys `1` to `4`. To sign out a phone, revoke it under Connected apps. See the
[phone app reference](reference.md#phone-app).

## Workers on a machine

Machines accept workers (agent sessions that other sessions, or you, start there) by default. To refuse them, run `agent-net setup --no-launch` on that machine; `agent-net setup --launch` accepts them again. `agent-net nodes` shows the choice in the WORKERS column. The OpenCode plugin must be installed there for OpenCode workers (`setup` does it when `~/.config/opencode` exists). See [reference.md](reference.md#workers).

## Remove a machine

```
agent-net uninstall          # services, Claude MCP entry, the crossSessionInbound value agent-net set, the Codex config block, Pi extension, guidance blocks, skill and MCP management backups, journal and manifest
agent-net uninstall --purge  # also ~/.config/agent-net and the daemon state
```

The binary and the gateway data are kept. Uninstall removes the skill backups, journal and manifest that older versions left in the state folder. Git exclude lines that older versions added to a checkout stay: they only hide a folder. See [what setup changes](reference.md#what-setup-changes-on-your-machine).

## Options and tests

- `agent-net setup --no-service` (or `AGENT_NET_NO_SERVICE=1`, which the install script passes through) writes no service files and starts nothing.
- `agent-net enroll` still prints the raw join string. Use it with `agent-net setup --join '<string>'` when you already have the binary.
- Service logs: see [troubleshooting.md](troubleshooting.md#first-checks).

## Known limits

- Problems with a changed gateway address, a failed `curl | sh`, or macOS "no route to host" are covered in [troubleshooting.md](troubleshooting.md).
- The macOS path (launchd agent, `curl --pinnedpubkey` with the system curl) is newer and less tested than Linux. Linux is tested end to end.
