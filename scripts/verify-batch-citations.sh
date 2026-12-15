#!/bin/sh
# Replay worker notices through temporary gateway fixtures and the TUI renderer.
set -eu
cd "$(dirname "$0")/.."
compact_only=false
if [ "${1:-}" = "--compact" ]; then
	compact_only=true
	shift
fi
dispatch_only=false
if [ "${1:-}" = "--dispatch" ]; then
	dispatch_only=true
	shift
fi
export LC_ALL=C TZ=UTC
work="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-notices.XXXXXX")"
proof_tmp=""
cleanup() {
	rm -rf "$work"
	if [ -n "$proof_tmp" ]; then
		rm -rf "$proof_tmp"
	fi
}
trap cleanup EXIT HUP INT TERM
export GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)"
module_cache="$(go env GOMODCACHE)"
export HOME="$work/home" GOMODCACHE="$module_cache"
mkdir -p "$HOME"
export AGENT_NET_CONFIG_DIR="$work/config" AGENT_NET_STATE_DIR="$work/state" AGENT_NET_SOCKET="$work/socket" AGENT_NET_GATEWAY_DATA="$work/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$work/sessions"
if [ "$#" -gt 0 ]; then
	AGENT_NET_PROOF_DIR="$1"
else
	proof_tmp="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-notice-frames.XXXXXX")"
	AGENT_NET_PROOF_DIR="$proof_tmp"
fi
export AGENT_NET_PROOF_DIR
mkdir -p "$AGENT_NET_PROOF_DIR"
AGENT_NET_PROOF_DIR="$(cd "$AGENT_NET_PROOF_DIR" && pwd)"
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
printf 'Build: %s\n' "$AGENT_NET_PROOF_BUILD"
if "$compact_only"; then
	printf 'Step: receive a worker hand-back and its accept task\n'
	go test ./internal/gateway -count=1 -run '^TestWorkerHandbackCombinesCallerStepTask$' -v
	printf 'Step: receive an accept and review hand-back with five outcomes and fourteen rules\n'
	go test ./internal/gateway -count=1 -run '^TestMessageSizeScenario$' -v
	printf 'Step: open and scroll the hand-back at 80x24 and 120x34\n'
	AGENT_NET_PROOF_MESSAGE=worker-handback go test ./internal/tui -count=1 -run '^TestWorkerNoticesProofScenario$' -v
	printf 'Frames: %s\nErrors: none\n' "$AGENT_NET_PROOF_DIR"
	exit
fi
if "$dispatch_only"; then
	printf 'Step: submit a burst and wait for its last task\n'
	printf 'Step: submit a change while another dispatch is blocked, then receive its hand-back\n'
	go test ./internal/gateway -count=1 -run '^(TestDispatchCoalescesSustainedWritesAndDeliversLastTask|TestHandbackNoticeBeforeDispatchKeepsItsStep)$' -v
	printf 'Step: open and scroll the hand-back at 80x24 and 120x34\n'
	AGENT_NET_PROOF_MESSAGE=worker-handback go test ./internal/tui -count=1 -run '^TestWorkerNoticesProofScenario$' -v
	printf 'Frames: %s\nErrors: none\n' "$AGENT_NET_PROOF_DIR"
	exit
fi
printf 'Step: start a worker and read its single final notice\n'
go test ./internal/daemon -count=1 -run '^(TestAcceptedStartNoticeIsNotRefused|TestFastStartingNoticeReferenceResolvesToWorker|TestAcceptedStartNoticeKeepsBriefFlagsWithoutPickerMatrix|TestWorkerContinueAcceptedWhileTheGatewayIsSlow|TestQueuedStartKeepsPickerNote)$' -v
printf 'Step: receive a hand-back and open a held batch\n'
go test ./internal/gateway -count=1 -run '^(TestWorkerHandbackCombinesCallerStepTask|TestCitedNotesSkipMessagesAlreadyInBatch)$' -v
printf 'Step: request the full picker detail\n'
go test ./internal/mcpserver -count=1 -run '^TestWorkersFindDetailFullReturnsPickerNote$' -v
printf 'Step: open and scroll the messages at 80x24 and 120x34\n'
go test ./internal/tui -count=1 -run '^TestWorkerNoticesProofScenario$' -v
printf 'Frames: %s\nErrors: none\n' "$AGENT_NET_PROOF_DIR"
