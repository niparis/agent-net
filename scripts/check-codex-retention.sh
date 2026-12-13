#!/bin/sh
# Real Codex restart and idle scenario with a local fake model, followed by
# fixed-data TUI frames at 80x24 and 120x34. No paid model is called.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
AGENT_NET_REAL_CODEX_BIN=${CODEX_BIN:-$(command -v codex)}
AGENT_NET_PROOF_BUILD=$(git rev-parse HEAD)
AGENT_NET_PROOF_DIR=${1:-$(mktemp -d /tmp/agent-net-codex-retention-proof.XXXXXX)} # result, kept
mkdir -p "$AGENT_NET_PROOF_DIR"
AGENT_NET_PROOF_DIR=$(cd "$AGENT_NET_PROOF_DIR" && pwd)
export AGENT_NET_REAL_CODEX_BIN AGENT_NET_PROOF_BUILD AGENT_NET_PROOF_DIR
go test ./internal/daemon -run '^TestRealCodexRetentionAfterRestart$' -count=1 -v
go test ./internal/tui -run '^TestCodexRetentionProofScenario$' -count=1
printf 'Text frames: %s\n' "$AGENT_NET_PROOF_DIR"
