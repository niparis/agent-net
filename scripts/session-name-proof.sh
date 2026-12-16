#!/bin/sh
# Proof for session names in outputs: a session the owner renamed is named by
# its agent-net name, not by the harness title the local daemon still
# remembers (decision 0024).
#
# Step 1: agent_worker_start before the gateway lists the new worker, so the
#         caller comes from the calling session (worker.caller).
# Step 2: the workers panel of a Claude session whose owner row the gateway
#         left out (worker.owner_name).
# Step 3: the test slot fact of a delivery change (held by <name>).
# Step 4: the test slot usage of this machine, at admission and when a run's
#         session registered late.
# Step 5: a process row of agent_machines_find (the owner of a session).
# Step 6: the first message an agy worker gets from another agent.
# Step 7: the enter-failure log line.
# Step 8: entering the session from another machine, where the plan names it.
#
# Each step runs one named test against an in-memory or temporary fake daemon,
# with fixed home, temporary folders and locale. It never touches the real
# setup.
set -eu
export LC_ALL=C LANG=C TZ=UTC
a=$(dirname "$0")
cd "$a/.."
go_cmd=$(command -v go)
export GOMODCACHE=$("$go_cmd" env GOMODCACHE)
export GOCACHE=$("$go_cmd" env GOCACHE)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/session-name-proof.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/home"
export AGENT_NET_CONFIG_DIR="$tmp/config" AGENT_NET_STATE_DIR="$tmp/state"
export AGENT_NET_SOCKET="$tmp/daemon.sock" AGENT_NET_GATEWAY_DATA="$tmp/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude"
mkdir -p "$HOME"
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'step: start a worker before the gateway lists it, after the caller was renamed\n'
"$go_cmd" test ./internal/mcpserver -run '^TestAgentWorkerStartNamesTheCallerByItsCurrentName$' -count=1 -v
printf 'step: list the workers panel of a renamed caller whose owner row the gateway left out\n'
"$go_cmd" test ./internal/daemon -run '^TestWorkersPanelNamesTheOwnerByItsCurrentName$' -count=1 -v
printf 'step: show a delivery change whose test slot is held by a renamed session\n'
"$go_cmd" test ./internal/gateway -run '^TestTestSlotFactNamesTheSessionByItsCurrentName$' -count=1 -v
printf 'step: ask for the test slot as a renamed session\n'
"$go_cmd" test ./internal/daemon -run '^TestTestSlotNamesTheHolderByItsCurrentName$' -count=1 -v
printf 'step: name a test run whose session registered after it asked\n'
"$go_cmd" test ./internal/daemon -run '^TestTestSlotUsageNamesLateRunsByTheirCurrentName$' -count=1 -v
printf 'step: show a process row that belongs to a renamed session\n'
"$go_cmd" test ./internal/gateway -run '^TestMachineProcessRowsNameASessionByItsCurrentName$' -count=1 -v
printf 'step: open an agy worker with a first message from a renamed session\n'
"$go_cmd" test ./internal/daemon -run '^TestAgyFirstMessageUsesTheWriterCurrentName$' -count=1 -v
printf 'step: log a refused enter as a renamed session\n'
"$go_cmd" test ./internal/daemon -run '^TestRefusedEnterLogsTheCurrentName$' -count=1 -v
printf 'step: enter a session from another machine, after it was renamed\n'
"$go_cmd" test ./internal/daemon -run '^TestEnterFromAnotherMachineUsesTheCurrentName$' -count=1 -v
printf 'errors seen: none\n'