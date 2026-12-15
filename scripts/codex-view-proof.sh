#!/usr/bin/env bash
# Capture a shared Codex viewer before and after another thread starts.
# The Codex server, model, herdr server and tmux server use temporary homes.
# Usage: scripts/codex-view-proof.sh OUTPUT_FOLDER
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
. scripts/gotmpdir.sh
gotmp_export
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
out="${1:?provide an output folder}"
mkdir -p "$out"
export AGENT_NET_PROOF_DIR
AGENT_NET_PROOF_DIR="$(cd "$out" && pwd)"
export AGENT_NET_REAL_CODEX_BIN AGENT_NET_HERDR_BIN AGENT_NET_TMUX_BIN
AGENT_NET_REAL_CODEX_BIN="$(command -v codex)"
bin_dir="$(mktemp -d "${TMPDIR:-/tmp}/codex-view-bin.XXXXXX")"
trap 'rm -rf "$bin_dir"' EXIT
cp "$(command -v herdr)" "$bin_dir/herdr"
AGENT_NET_HERDR_BIN="$bin_dir/herdr"
AGENT_NET_TMUX_BIN="$(command -v tmux)"
GOFLAGS="${GOFLAGS:--buildvcs=false}" go test ./internal/daemon -run '^TestCodexViewThreadCreationProof$' -count=1 -timeout=5m -v
ls "$AGENT_NET_PROOF_DIR"/herdr-takeover-codex-*.txt
