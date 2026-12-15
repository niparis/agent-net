#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC COLUMNS=120 LINES=34
. scripts/gotmpdir.sh
gotmp_export
proof_tmp=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-peer-trust-proof.XXXXXX")
trap 'rm -rf "$proof_tmp"' EXIT HUP INT TERM
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}" GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
export HOME="$proof_tmp/home" AGENT_NET_CONFIG_DIR="$proof_tmp/config" AGENT_NET_STATE_DIR="$proof_tmp/state" AGENT_NET_SOCKET="$proof_tmp/socket" AGENT_NET_GATEWAY_DATA="$proof_tmp/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_tmp/claude"
export AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)" AGENT_NET_PROOF_DIR="$proof_tmp/frames"
export AGENT_NET_DIRECT_PROOF_MESSAGE="$proof_tmp/delivery.json"
mkdir -p "$HOME" "$AGENT_NET_PROOF_DIR"
go test ./internal/gateway -run '^TestDirectPeerProof$' -v
go test ./internal/tui -run '^TestDirectPeerScreenProof$'
go test ./internal/tui -run '^(TestPeerTrustProofScenario|TestGraphPeerRulesProofScenario)$'
for frame in "$AGENT_NET_PROOF_DIR"/*.txt; do cat "$frame"; done
