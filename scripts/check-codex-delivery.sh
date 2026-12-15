#!/bin/sh
# Check the accepted-queue regression and show the real Codex terminal frames.
# Both tests use temporary homes and a local fake model.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
AGENT_NET_REAL_CODEX_BIN=${CODEX_BIN:-$(command -v codex || true)}
AGENT_NET_TMUX_BIN=${TMUX_BIN:-$(command -v tmux || true)}
if [ ! -x "$AGENT_NET_REAL_CODEX_BIN" ] || [ ! -x "$AGENT_NET_TMUX_BIN" ]; then
  echo 'Set CODEX_BIN and TMUX_BIN to executable paths.' >&2
  exit 1
fi
AGENT_NET_PROOF_BUILD=$(git rev-parse HEAD)
export AGENT_NET_REAL_CODEX_BIN AGENT_NET_TMUX_BIN AGENT_NET_PROOF_BUILD
printf 'build: %s\n' "$AGENT_NET_PROOF_BUILD"
printf 'scenario: queue once while busy, refresh, then open the real Codex thread\n'
go test ./internal/daemon -run '^TestCodexRecovery(FindsTakenItem|StartsQueuedMessageWhenIdle|ResendsMissingMessage)$' -count=1 -v
go test ./internal/daemon -run '^TestCodexDeliveryScreenProof$' -count=1 -v
printf 'errors: none\n'
