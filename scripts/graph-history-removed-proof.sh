#!/bin/sh
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
proof_root=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-tui-proof.XXXXXX")
trap 'rm -rf "$proof_root"' EXIT HUP INT TERM
mkdir -p "$proof_root/home" "$proof_root/config" "$proof_root/state" "$proof_root/gateway" "$proof_root/claude-sessions" "$proof_root/frames"
go_path=$(go env GOPATH)
module_cache=$(go env GOMODCACHE)
build_cache=$(go env GOCACHE)
cd "$root"
commit=$(git rev-parse --short HEAD)
printf 'build: commit %s\n' "$commit"
HOME="$proof_root/home" GOPATH="$go_path" GOMODCACHE="$module_cache" GOCACHE="$build_cache" \
AGENT_NET_CONFIG_DIR="$proof_root/config" AGENT_NET_STATE_DIR="$proof_root/state" \
AGENT_NET_SOCKET="$proof_root/agent-net.sock" AGENT_NET_GATEWAY_DATA="$proof_root/gateway" \
AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_root/claude-sessions" \
AGENT_NET_PROOF_DIR="$proof_root/frames" AGENT_NET_PROOF_BUILD="$commit" LC_ALL=C TZ=UTC \
go test -count=1 -v -run '^TestGraphHistoryRemovedProofScenario$' ./internal/tui
cat "$proof_root"/frames/*.txt
printf 'errors seen: none\n'
HOME="$proof_root/home" GOPATH="$go_path" GOMODCACHE="$module_cache" GOCACHE="$build_cache" \
AGENT_NET_CONFIG_DIR="$proof_root/config" AGENT_NET_STATE_DIR="$proof_root/state" \
AGENT_NET_SOCKET="$proof_root/agent-net.sock" AGENT_NET_GATEWAY_DATA="$proof_root/gateway" \
AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_root/claude-sessions" LC_ALL=C TZ=UTC \
go build -o "$proof_root/agent-net" ./cmd/agent-net
for step in graph-undo charter-history; do
  if [ "$step" = graph-undo ]; then set -- graph undo; else set -- charter history example; fi
  if result=$(HOME="$proof_root/home" AGENT_NET_CONFIG_DIR="$proof_root/config" \
    AGENT_NET_STATE_DIR="$proof_root/state" AGENT_NET_SOCKET="$proof_root/agent-net.sock" \
    AGENT_NET_GATEWAY_DATA="$proof_root/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$proof_root/claude-sessions" \
    LC_ALL=C TZ=UTC COLUMNS=80 LINES=24 "$proof_root/agent-net" "$@" 2>&1); then
    echo "$step unexpectedly succeeded" >&2
    exit 1
  fi
  case "$result" in *history*|*undo*) echo "$step usage still advertises a retired command" >&2; exit 1;; esac
  printf 'build: %s\nsize: 80x24\nstep: %s\naction: agent-net %s\nerrors: usage error (expected)\n\n' "$commit" "$step" "$*"
  printf '%s\n' "$result" | fold -s -w 80
done
