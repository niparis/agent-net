#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
export AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
export AGENT_NET_PROOF_DIR="${1:?Pass an output directory}"
mkdir -p "$AGENT_NET_PROOF_DIR"
go test ./internal/tui -run '^TestCharterCardProofScenario$' -count=1
printf 'frames: %s\n' "$AGENT_NET_PROOF_DIR"
