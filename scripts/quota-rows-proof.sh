#!/usr/bin/env bash
# Compare the existing Quotas screen frames with a fresh render after row-builder consolidation.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
# shellcheck source=scripts/gotmpdir.sh
. scripts/gotmpdir.sh
gotmp_export
export GOMODCACHE="${GOMODCACHE:-$(go env GOMODCACHE)}"
work="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-quota-rows.XXXXXX")"
trap 'rm -rf "$work"' EXIT HUP INT TERM
export HOME="$work/home" AGENT_NET_CONFIG_DIR="$work/config" AGENT_NET_STATE_DIR="$work/state"
export AGENT_NET_SOCKET="$work/socket" AGENT_NET_GATEWAY_DATA="$work/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$work/sessions"
mkdir -p "$HOME" "$AGENT_NET_CONFIG_DIR" "$AGENT_NET_STATE_DIR" "$AGENT_NET_GATEWAY_DATA" "$AGENT_NET_CLAUDE_SESSIONS_DIR"
out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-quota-rows-proof.XXXXXX")}" # result, kept
mkdir -p "$out"
out="$(cd "$out" && pwd)"
export AGENT_NET_PROOF_DIR="$out/after" AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
mkdir -p "$AGENT_NET_PROOF_DIR" "$out/before"
printf 'Build: %s\n' "$AGENT_NET_PROOF_BUILD"
for size in 80x24 120x34; do
  golden="internal/tui/testdata/quotas_$size.golden"
  printf 'build: %s\nsize: %s\nstep: before-open\naction: open the baseline Quotas fixture at this terminal size\nexpected: existing provider figures and machine notes\nerrors: none\n\n' "$AGENT_NET_PROOF_BUILD" "$size" > "$out/before/quota-rows-before-open-$size.txt"
  cat "$golden" >> "$out/before/quota-rows-before-open-$size.txt"
done
go test ./internal/tui -run '^TestQuotaViewGoldens$' -count=1
for size in 80x24 120x34; do
  printf '\n'
  cat "$out/before/quota-rows-before-open-$size.txt"
  printf '\n'
  cat "$AGENT_NET_PROOF_DIR/quota-rows-after-open-$size.txt"
done
printf '\nErrors: none\nFrames: %s\n' "$out"
