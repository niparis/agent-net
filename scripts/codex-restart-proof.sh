#!/usr/bin/env bash
# Reproduce shared-thread restart and resume, then render independent Sessions
# snapshots at both supported sizes. All servers and model calls are fake.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
. scripts/gotmpdir.sh
gotmp_export
work="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-codex-restart.XXXXXX")"
trap 'rm -rf "$work"' EXIT HUP INT TERM
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}" GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
export HOME="$work/home" CODEX_HOME="$work/codex" AGENT_NET_CONFIG_DIR="$work/config" AGENT_NET_STATE_DIR="$work/state" AGENT_NET_SOCKET="$work/socket" AGENT_NET_GATEWAY_DATA="$work/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$work/sessions"
mkdir -p "$HOME" "$CODEX_HOME"
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-codex-restart-proof.XXXXXX")}" # result, kept
mkdir -p "$out"
out="$(cd "$out" && pwd)"
case "$out/" in
"$(pwd)/"*)
 if ! git check-ignore -q --no-index "${out#"$(pwd)"/}/codex-restart-offline-80x24.txt"; then
  echo 'Use a temporary or ignored output folder.' >&2
  exit 1
 fi
 ;;
esac
printf 'Build: %s\nStep 1: restart and resume on the fake shared app server.\n' "$AGENT_NET_PROOF_BUILD"
go test ./internal/daemon -count=1 -run '^(TestCodexSharedRestartKeepsThreadOnline|TestCodexSharedResumeOfflineLoadedThread|TestCodexSharedRestartRelayed|TestCodexSharedRestartOfflineLoadedThread|TestCodexSharedResumeAfterStop|TestCodexSharedRelayedResumeAfterRecordComesOnline)$'
printf 'Step 2: open independent Sessions snapshots at each size.\n'
export AGENT_NET_PROOF_DIR="$out"
go test ./internal/tui -count=1 -run '^TestCodexRestartProofScenario$'
for size in 80x24 120x34; do
 for step in offline resumed restarted; do cat "$out/codex-restart-$step-$size.txt"; done
done
printf '\nErrors: none\n'
