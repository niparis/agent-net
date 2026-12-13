#!/bin/sh
# Replay worker notices through temporary gateway fixtures and the TUI renderer.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
work="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-notices.XXXXXX")"
trap 'rm -rf "$work"' EXIT HUP INT TERM
export GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)"
export HOME="$work/home"
mkdir -p "$HOME"
export AGENT_NET_CONFIG_DIR="$work/config" AGENT_NET_STATE_DIR="$work/state" AGENT_NET_SOCKET="$work/socket" AGENT_NET_GATEWAY_DATA="$work/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$work/sessions"
export AGENT_NET_PROOF_DIR="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-notice-frames.XXXXXX")}"
mkdir -p "$AGENT_NET_PROOF_DIR"
AGENT_NET_PROOF_DIR="$(cd "$AGENT_NET_PROOF_DIR" && pwd)"
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
printf 'Build: %s\n' "$AGENT_NET_PROOF_BUILD"
printf 'Step: start a worker and read its single final notice\n'
go test ./internal/daemon -count=1 -run '^(TestAcceptedStartNoticeIsNotRefused|TestFastStartingNoticeReferenceResolvesToWorker|TestAcceptedStartNoticeKeepsBriefFlagsWithoutPickerMatrix|TestWorkerContinueAcceptedWhileTheGatewayIsSlow|TestQueuedStartKeepsPickerNote)$' -v
printf 'Step: receive a hand-back and open a held batch\n'
go test ./internal/gateway -count=1 -run '^(TestWorkerHandbackCombinesCallerStepTask|TestCitedNotesSkipMessagesAlreadyInBatch)$' -v
printf 'Step: request the full picker detail\n'
go test ./internal/mcpserver -count=1 -run '^TestWorkersFindDetailFullReturnsPickerNote$' -v
printf 'Step: open and scroll the messages at 80x24 and 120x34\n'
go test ./internal/tui -count=1 -run '^TestWorkerNoticesProofScenario$' -v
printf 'Frames: %s\nErrors: none\n' "$AGENT_NET_PROOF_DIR"
