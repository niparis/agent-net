#!/usr/bin/env bash
# Show local and remote hand-back notices with isolated test stores.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
. scripts/gotmpdir.sh
gotmp_export
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}" GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
proof_tmp="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-handback-proof.XXXXXX")"
trap 'rm -rf "$proof_tmp"' EXIT
export HOME="$proof_tmp/home" AGENT_NET_CONFIG_DIR="$proof_tmp/config" AGENT_NET_STATE_DIR="$proof_tmp/state" AGENT_NET_SOCKET="$proof_tmp/socket" AGENT_NET_GATEWAY_DATA="$proof_tmp/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_tmp/claude"
mkdir -p "$HOME"
printf 'build: %s\n' "$(git rev-parse HEAD)"
export AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)" AGENT_NET_PROOF_DIR="$proof_tmp/frames"
printf '%s\n' 'steps: receive remote and local hand-backs; receive fallback and no-worktree notices; open and scroll each notice' 'errors: see test output'
go test ./internal/daemon -v -run '^(TestRemoteHandbackDiffArrives|TestLocalHandbackKeepsWorktreeDiff|TestRemoteHandbackDiffFallbackDelivery|TestRemoteHandbackWithoutWorktree|TestRemoteHandbackFallbackWithoutBranch|TestRemoteHandbackFallbackUsesDeliveredBranch)$'
go test ./internal/tui -v -run '^TestWorkerDiffProofScenario$'
for frame in "$AGENT_NET_PROOF_DIR"/*.txt; do cat "$frame"; done
printf '%s\n' 'errors seen: none'
