#!/bin/sh
# scripts/cto-ops-pruned-proof.sh: the CTO op tier after Wave 5C-1, as text
# frames the CTO gets from cto_ops_list and cto_op. Rerun it with no setup.
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
proof_root=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-cto-ops-proof.XXXXXX")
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
AGENT_NET_PROOF_DIR="$proof_root/frames" AGENT_NET_PROOF_BUILD="$commit" LC_ALL=C \
go test -count=1 -v -run '^TestCTOOpsPrunedProofScenario$' ./internal/daemon
cat "$proof_root"/frames/*.txt
printf 'errors seen: none\n'
