# Antigravity (agy)

Antigravity is Google's CLI, called `agy` on the command line. Its integration is described in [decision 0049](decisions/0049-antigravity-harness.md).

## What works so far

- **Detection.** The daemon looks for `agy` with the same search as the other
  harnesses (PATH, the usual install folders, and the login shell PATH). It
  reports one `agy` entry with its path, its version from `agy --version`, and
  its other copies.
- **Models and sign-in.** It runs `agy models` with a 20 second limit. The
  output has a first line `Fetching available models...` and then one
  `<id><TAB><label>` per line. The ids are kept as they are, and the effort
  stays part of the id: `gemini-3.8-flash-low`, `gemini-4-argon-high`,
  `claude-sonnet-5-5-medium`, `gpt-oss-120b-medium`.
  The list only arrives when the machine is signed in, so it is also the
  sign-in check. A list means `signed in`, a message such as `not logged in`
  means `not signed in`, and a failure or timeout leaves the state unknown.
  Account details are never kept.
- **Worker profiles.** A profile may name `agy` and an agy model. It is
  accepted, stored and listed, and can start workers.
- **Plugin.** Setup and each daemon start install the agent-net plugin under `~/.gemini/config/plugins/agent-net/` when `~/.gemini` exists. Its rules supply guidance, its MCP server supplies tools, and its hooks report session starts and turns to the local daemon. Disable it with `agy plugin disable agent-net`. Uninstall removes its files.
- **Updates.** The daily harness update runs `agy update` like the other
  harnesses.
- **Display.** `agent-net nodes --wide` shows the agy row with its version, its
  models and its sign-in state.

## The workers skill

The plugin ships a skill named `workers` in `skills/workers/SKILL.md`. agy
loads plugin skills from that folder. In a session, `/workers` or a request
such as "show my workers" makes the model call `agent_workers_find` for the
workers that session started, running and ended. It prints one compact table
with name, state, model, run time, cost when the result has it, and title,
with running workers first. With no workers it prints one line. `agy plugin
validate <dir>` lists the skill as one component.

## Main sessions

An interactive `agy` started by the owner appears in Sessions and Graph after
its SessionStart hook reports its conversation. The daemon checks the hook's
process ancestry and working folder, and removes the session when that process
ends. It reads the local conversation summaries database for a title and to
exclude conversations with a parent. Worker conversations are not main
sessions. agy sends SessionStart only on the first prompt of a process, so a
session that began before the plugin was enabled is discovered at its next
turn: its PreInvocation or Stop hook goes through the same process and folder
checks. The daemon saves each discovered session in its state database. After
a daemon restart or upgrade it brings the session back while the same agy
process still runs, with the same session ID, and its MCP tools bind again.
It also keeps the session's last hook, so a session that was idle stays idle
and a session in a turn stays busy.
The saved session is dropped when that process ends. If the summaries database
or its parent column is unavailable, agy does not provide enough information to
identify sub-conversations from it.

The agent-net MCP tools bind a conversation only when its ID is discovered and
the MCP process descends from the matching agy process. The session can then
send messages as itself. If the check does not match, the connection remains
unbound and cannot send as a session.

Messages to a busy session wait for its next Stop hook, which returns the
message to agy as a continuation. A PreInvocation hook can also inject a
waiting message as a user message. A hook gives agy a message only while agy
runs a hook, so a message is never marked delivered while the session sits
idle. When idle in a pane of agent-net's own
herdr, agent-net sends the framed message as text to that pane and presses
Enter. Typing starts a turn, so a second message waits for that turn's hook.
Typing is not the delivery. The message shows "typed into herdr; waiting for
the turn to start" and the gateway keeps it until the PreInvocation hook of
that turn arrives; then it is delivered, and that hook does not give it to agy
a second time. If no hook comes within 15 seconds, the daemon reads the pane.
When the typed text still sits in the input box, only the Enter was lost, and
the daemon presses Enter again. When the prompt is empty and idle, the text
was lost: the session is idle again and the message is typed again. A running
turn or the owner's draft makes it wait for the next pass. The daemon state
database keeps the typed messages, so a message the gateway sends again after
a daemon restart is not typed twice.

agent-net does not type while something else has the pane's terminal: herdr
lists the pane's foreground processes and agy is not one of them. When agy is
suspended, its shell has the pane and would run the text as commands. The
message then waits, is not counted delivered, and is typed within about five
seconds of agy coming back. A message typed just before agy stopped is typed
again the same way. The daemon log says once for each such wait which processes
have the pane. If herdr cannot answer, or lists no foreground processes,
agent-net types.

agy treats ctrl+z as "suspend": it stops its own process group. In a view that
agent-net opens, the pane's shell resumes the program at once, so ctrl+z only
redraws the screen. This holds for every program agent-net runs in its herdr.
An agy you start by hand in a shell can still be suspended; type `fg` there.

A Stop with `fullyIdle` false still means the main prompt is idle: the main
loop finished while background work such as subagents runs. agent-net types a
waiting message then only if the pane's screen shows an empty input box and no
working sign. The box is the lowest pair of rules whose first row starts with
`>`, so a subagent panel below it does not count as a draft. A working hint in
the footer, a spinner row above the box, a draft or an unreadable screen keeps
the message queued, and the next discovery pass tries again. A message that waits while the idle session sends no hook is typed at
the next discovery pass, within about five seconds. A session in a herdr you run
yourself is never typed into (decision 0154). Messages with terminal control
characters also wait for a hook. Otherwise the message waits for the next hook. Its status says "waiting for the session's
next turn" until delivery. Waiting messages remain at the gateway while the
daemon reconnects; messages expire under the normal message expiry rules.
What the owner types in a main session counts as his words, as in Claude Code.
Every agy hook carries `lastUserInput`, the conversation's last user turn. The
daemon keeps a new input of a discovered main session as the owner's words for
that session and sends it to the gateway, so `agent_worker_start_override` from
the session accepts a quote of it. The same input on every hook of a turn counts
once, and typing ends the session's wait. Text agent-net put into the session
never counts: a message typed into the pane, a PreInvocation injection and a
Stop continuation are recorded when sent and refused when they come back as
input, and an input with the `[agent-net]` marker is refused. Worker
conversations record no owner words. See [Security](security.md#antigravity-main-session-delivery).
The hook path depends on agy running the installed plugin, and an idle session
outside agent-net's herdr must have another turn before it receives a waiting
message.

agy's `/new`, and a switch of project, start a new conversation in the same
agy process and pane. The pane then shows only the new conversation. For each
agy process, agent-net keeps open only the conversation with the latest hook.
An older conversation of that process whose prompt was idle closes: nothing is
typed into the pane for it and its tools no longer bind. An older one that
never reported the end of its turn, as after an interrupted turn, closes once
the newer one has been idle for one minute. A subagent that reports from the
same process does not close a working conversation while the subagent works,
or when it ends and the conversation reports again within that minute.

The daemon asks the gateway to replace the closed conversation's session with
the new conversation's session, as for a resumed conversation. This also works
after a daemon restart or upgrade. The lead role, the Agent, the workers and
the waiting messages move to the new session. A later message to the old
session goes to the new one, and the sender is told it was replaced and by
which session. A session that was replaced never takes the work back.

Enter on a running agy opens the herdr pane that holds it. It attaches to that
pane and starts no agy, so the conversation never has two processes. ctrl+]
ends only the view; the running agy keeps running. For a remote session a
local herdr client opens the remote herdr when available. When the running
agy is in no herdr pane agent-net can reach, Enter starts nothing. The note
names the machine, the folder and the process ID, and says where to open it.
Only an agy that is not running gets `agy --conversation <id>` in the session
folder, in the TUI's terminal or herdr pane.

agent-net can also start and resume an agy session, from the TUI's
new-session form (`n`) or from the CTO with `session_change`. A start opens
`agy` in the project folder in a pane of agent-net's own herdr. agy creates the
conversation ID itself, and the SessionStart hook of that pane names it. The
session is then discovered like any other, and an Agent or lead role asked for
in the start is bound to that conversation.

agy creates its conversation only with a first prompt, so every start passes
one as the `-i` prompt, and agy runs it at once. This prompt is not an
agent-net message, so it is not in the message history. A start with a first
message passes that text. When the owner did not write the text, it begins with
a line that names the writer and says it is not from the owner (for the CTO,
the label of a message from the CTO). The owner's own words go through
unchanged. A writer agent-net does not know is refused. A start with no first
message passes a short prompt that agent-net writes and marks as its own: it
says agent-net started the session and that agy should wait for a message. So a
start comes online with nobody typing in the pane. If the SessionStart hook does
not name the conversation within the start timeout, or the pane closes first,
the start fails and its Agent choice is released. A start that another machine
runs passes its first message the same way, and the relay carries the writer so
that machine can label it.

The prompt is not typed in the pane. The pane gets its command as one typed
line, and a terminal cuts typed text at about 1 KB (macOS), which would leave
the shell in an open quote and agy never started. So the daemon writes agy's
whole argument list, the prompt included, into the pane's one-use environment
file (a temporary file, mode 0600, which the pane's shell reads and then
removes) as the shell's positional parameters. The typed line only runs `"$@"`.
The line stays the same length for any message, and agy gets the exact text,
with its quotes, `$`, backticks and line breaks.

agy runs each shell command in its own sandbox on macOS, and that sandbox cannot
exec a program in the Nix store. A pane that agent-net opens therefore gets two
variables of its own: a PATH whose Nix folders sit last, and a SHELL outside the
store. A folder that resolves into the store moves to the end of PATH and no
folder is dropped, so a program folder of your own or of Homebrew keeps its
place. A SHELL that resolves into the store becomes the OS's shell of the same
name from `/etc/shells`, then `/bin/zsh`, `/bin/bash` or `/bin/sh`. On a machine
with nix-darwin and Home Manager this is what lets `zsh`, `git` and `python3`
run in an agy session at all. agy workers get the same two variables. A machine
without Nix gets its PATH and SHELL unchanged, and a resume gets the same as the
start it continues.

The first time agy runs in a new folder, it asks whether to trust the project.
A start with `trust: true` from the CTO (or on the owner's verified words), and
a folder or worktree that agent-net creates, add `trustedWorkspaces` for that
folder to agy's one-run setting, so agy does not ask. The setting lives only on
that command line: agent-net writes nothing to agy's configuration, so there is
nothing to undo. A start without that yes leaves the question to agy, and the
owner answers it in the pane.

Every owner agy start and resume also passes agy a one-run settings file, so the
owner does not approve each agent-net MCP tool in the pane. The file holds the
owner's own allow list, in its order, plus agent-net's rule
`mcp(agent-net_agent-net/*)`. It adds no other server and no shell command
unless the owner's settings already allow it. The launch passes agy the file's
path with `--settings`, not the JSON itself: the pane types the launch command
as one line, and a long allow list would cut the line short. The file is
`agy-settings/<start ID or conversation ID>.json` in the daemon state directory,
mode 0600, and each launch with the same name rewrites it. The daemon cannot see
when agy has opened the file, so it does not remove it when the start or resume
ends. Each new write removes the files older than 24 hours, and a launch that
never reached agy removes its own file at once. agy applies the keys it names to
that run only, and nothing is written to agy's own settings. A rule the owner
already approved still applies for that run, and deny rules still apply. A
resume of a trusted conversation adds the same `trustedWorkspaces` key again;
the MCP allow is on every start and resume.

A resume runs `agy --conversation <id>` in the project folder the same way. A
start that trusted its folder leaves an empty marker file,
`agy-trust/<conversation id>` in the daemon state directory, so the resume
passes the same trusted folder after a daemon or machine restart. A resume of a
start without that yes trusts no folder, and agy asks as before. A CTO `resume`
or `restart` of an agy session takes the same yes, `trust: true` (or the owner's
verified words): that run trusts the folder, and the resume writes the marker
too, so the resumes after it keep the trust. Other harnesses ignore it.
agy sends no hook on a resume until its first prompt, so agent-net looks for
that agy process in the pane it opened and registers the session as idle. The
session then shows up at once and receives messages without a first prompt.
Both need herdr, as Pi does, because an interactive agy session has no attach
client and needs a terminal.

The vendor in an agy model id is used for display: `gemini` to Google,
`claude` to Anthropic and `gpt` to OpenAI. A Claude model through agy draws on
the Antigravity plan, not on your Anthropic subscription, so the
protected-provider rule does not apply to it.

## Workers

An agy worker runs in its worktree with this command (`-p=` is empty and last):

```sh
agy --input-format stream-json --output-format stream-json --model <id> --mode accept-edits --settings '{"enableTerminalSandbox":false,"toolPermission":"request-review","permissions":{"allow":["command(*)","read_file(*)","mcp(agent-net_agent-net/*)"]}}' -p=
```

The daemon runs this command inside agent-net's OS wrapper, as for Pi and
OpenCode workers: bubblewrap on Linux, `sandbox-exec` on macOS. The wrapper is
the write fence of [decision 0197](decisions/0197-worker-write-fence.md). agy
runs without its own `--sandbox` there, because agy's terminal sandbox cannot
run a command on the owner's machines: on Linux the exec of the shell fails
(`fork/exec /usr/bin/bash: no such file or directory`), and on macOS a shell
from a Nix profile is not permitted. The model then reran each command with
`BypassSandbox`, and nothing held the fence. `command(*)` lets shell commands
run without a prompt; the wrapper decides where they can write. `read_file(*)`
lets agy read any file your user can read, including private files (matching
Codex, OpenCode and Pi), without widening write access.

`--settings` replaces only the keys it names, so the first two keys turn agy's
terminal sandbox off even when your own `settings.json` turns it on
(`"enableTerminalSandbox": true`, Sandbox Mode in `/config`, or
`"toolPermission": "proceed-in-sandbox"`). Without them agy kept its sandbox
inside the wrapper, and on a Mac with a Nix shell every command failed with
`sandbox-exec: execvp() of '/etc/profiles/per-user/<user>/bin/zsh' failed:
Operation not permitted`. Both values are agy's defaults.

agy writes its own folders as it runs, so they are writable in the wrapper:
`~/.gemini/antigravity-cli` (conversations, the summaries database, logs,
helper binaries, its settings, where it adds each workspace it trusts, and the
login token) and the login folder `antigravity` in the user config folder
(`~/.config/antigravity` on Linux). agy has no option to move them, so these
are your own folders, not copies.

A project with the wrapper turned off (`"workers": {"os_sandbox_off": [...]}`
in `node.json`) runs the command with agy's own `--sandbox` after
`--mode accept-edits`, and without the first two keys of `--settings`. The model can run a command outside that sandbox, so the
worker's permissions line says the fence is not enforced.

The agent-net agy plugin must be installed for `agent_handback`. Its MCP server
is exposed as `agent-net_agent-net`. The daemon checks the worker's process
group and the root conversation ID passed by agy on each MCP tool call.

The brief is the first stdin line. Follow-ups and automatic continues are later
lines in the same process. If the process has ended, the daemon adds
`--conversation <id>` before `-p=`. A handback waits for the result event so its
notice includes input, output, thinking and cache-read tokens. A turn without a
handback uses the normal idle notice and automatic continue limits. A failed
result, an early finish reason, denied tools or an error exit marks the worker
failed. Stop closes stdin, waits briefly, then stops the whole process group.

A worker also receives `--add-dir` for its worktree's private git
folder and the main repository git folder's `objects`, `refs` and `logs`. This
is the same narrow set a Codex worker gets. In a linked worktree the `.git`
file points at the main git folder that the sandbox otherwise hides, so without
these folders git cannot find the repository. With them `git status` and
`git diff` work, and a commit can write objects and move the branch. The main
`config` and `hooks` folders stay hidden.

Permission probes on agy 1.4.12 confirmed workspace edits and shell commands
with the normal worker flags. The sandbox made home read-only while allowing
writes in the working folder and `/tmp`. Auto mode was unavailable for that
account, and a write-file allow rule alone did not allow edits. Settings are
only for this invocation; the worker never uses a skip-permissions flag. These
are agy's restrictions, not an isolation boundary against arbitrary code running
as your operating-system user. See [security](security.md).
