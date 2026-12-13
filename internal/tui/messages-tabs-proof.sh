#!/usr/bin/env bash
# Text frames for the Messages subtabs at 80x24 and 120x34.
# Usage: internal/tui/messages-tabs-proof.sh [output folder]
# Without a folder, frames are kept in a new temporary directory.
set -euo pipefail
cd "$(dirname "$0")/../.."
export LC_ALL=C TZ=UTC
# shellcheck source=scripts/gotmpdir.sh
. scripts/gotmpdir.sh
gotmp_export
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-messages-tabs-proof.XXXXXX")}"  # result, kept
mkdir -p "$out"
out="$(cd "$out" && pwd)"
repo="$(pwd)"
case "$out/" in
"$repo/"*)
	if ! git check-ignore -q --no-index "${out#"$repo/"}/messages-tabs-open-agents-120x34.txt"; then
		echo "messages-tabs-proof: $out is tracked by git; use a temporary folder or one git ignores, such as tmp/" >&2
		exit 1
	fi
	;;
esac
export AGENT_NET_PROOF_DIR="$out"
go test ./internal/tui -run '^TestMessagesTabsProofScenario$' -count=1
ls "$AGENT_NET_PROOF_DIR"/messages-tabs-*.txt
