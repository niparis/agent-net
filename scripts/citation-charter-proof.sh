#!/bin/sh
# Exercise gateway delivery and charter recovery with isolated test fixtures.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
export GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}"
proof_tmp=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-citation-proof.XXXXXX")
trap 'rm -rf "$proof_tmp"' EXIT HUP INT TERM
export HOME="$proof_tmp/home" AGENT_NET_CONFIG_DIR="$proof_tmp/config" AGENT_NET_STATE_DIR="$proof_tmp/state" AGENT_NET_SOCKET="$proof_tmp/socket" AGENT_NET_GATEWAY_DATA="$proof_tmp/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_tmp/claude"
mkdir -p "$HOME"
printf 'build: %s (working tree changes if any)\n' "$(git rev-parse HEAD)"
printf '%s\n' 'scenario: gateway message delivery and session charter, locale C, UTC'
go test ./internal/gateway -run '^TestDeliveryCitationToParticipantUsesHeader$' -v
go test ./internal/daemon -run '^(TestPolicyContextFailureDoesNotSendPartialCharter|TestCharterSendIgnoresOnlyNeighbourChanges)$' -v
printf '%s\n' 'errors: none'
