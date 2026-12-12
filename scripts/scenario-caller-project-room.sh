#!/bin/sh
# Shows where a start lands when a project is on two machines. Each step runs in
# a temp setup and prints the answer the caller sees: the machine and its note.
# Wait on the test result, never a pause.
set -eu
cd "$(dirname "$0")/.."
go_cmd=$(command -v go || printf '%s/.local/go/bin/go' "$HOME")
GOMODCACHE=$($go_cmd env GOMODCACHE)
export GOMODCACHE
tmp=$(mktemp -d)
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
	shift
	"$go_cmd" test ./internal/gateway -run "^$1\$" -count=1 -v
}
run "start for the caller project while h1 is full and h2 has room" TestCallerProjectStartUsesMachineWithRoom
run "start from the caller's own folder on its machine, then on the other machine" TestCallerProjectFolderFollowsTheChosenMachine
run "start while h1 has only a stale load report and h2 has room" TestStartSkipsMachineWithoutAFreshLoadReport
run "start while no machine has a fresh load report" TestMachineChoiceNoteNamesMissingReportsOnly
printf '\nerrors seen: none\n'
