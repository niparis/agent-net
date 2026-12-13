#!/bin/sh
# Shows where a start lands when a project is on two machines. Each step runs in
# a temp setup and prints the answer the caller sees: the machine and its note.
# Wait on the test result, never a pause.
set -eu
export LC_ALL=C LANG=C TZ=UTC
cd "$(dirname "$0")/.."
go_cmd=$(command -v go || printf '%s/.local/go/bin/go' "$HOME")
GOMODCACHE=$($go_cmd env GOMODCACHE)
export GOMODCACHE
tmp=$(mktemp -d "${TMPDIR:-/tmp}/scenario.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp/home"
export AGENT_NET_CONFIG_DIR="$tmp/config" AGENT_NET_STATE_DIR="$tmp/state"
export AGENT_NET_SOCKET="$tmp/daemon.sock" AGENT_NET_GATEWAY_DATA="$tmp/gateway"
export AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude"
mkdir -p "$HOME"
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
printf 'build: %s\n' "$(git rev-parse HEAD)"
run() {
	printf '\nstep: %s\n' "$1"
	"$go_cmd" test "${3:-./internal/gateway}" -run "^$2\$" -count=1 -v
}
run "start for the caller project while h1 is full and h2 has room" TestCallerProjectStartUsesMachineWithRoom
run "start from the caller's own folder on its machine, then on the other machine" TestCallerProjectFolderFollowsTheChosenMachine
run "start while h1 has only a stale load report and h2 has room" TestStartSkipsMachineWithoutAFreshLoadReport
run "start while no machine has a fresh load report, then report room" TestGatewayQueueWaitsForFreshReport
run "start while both machines are full, then h2 frees" TestGatewayQueueUsesFirstMachineToFree
run "continue while its machine is full, then it frees" TestGatewayQueueContinueStaysOnItsMachine
run "stop a gateway queued start" TestGatewayQueueStopRemovesStart
run "worker end wakes a waiting gateway start" TestGatewayQueueWorkerEndWakesQueue
run "admission race preserves queue order" TestGatewayQueueAdmissionRaceKeepsFIFO
run "continue on full h1 leaves h2 available for a new start" TestGatewayQueuePinnedContinueDoesNotBlockFreeMachine
run "drain skips a project pinned to a full machine" TestGatewayQueueDrainSkipsBlockedProject
run "queue timeout uses the project's setting" TestGatewayQueueTimeoutUsesExistingSetting
run "offline owner grace uses the project's setting" TestGatewayQueueOwnerGraceUsesExistingSetting
run "empty usage report does not wake the queue" TestGatewayQueueEmptyReportSkipsWake
printf '\nerrors seen: none\n'
run "read the answer of a start that waits" TestStartCommandQueued ./cmd/agent-net
run "list workers while a start waits" TestWorkersCommandShowsQueuedStarts ./cmd/agent-net
run "open the TUI while a start waits, at 80x24 and 120x34" TestHeaderCountsOnlineBusyAndWorkers ./internal/tui
