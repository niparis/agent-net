#!/usr/bin/env bash
# Text frames for Enter on another machine when herdr there cannot host the
# session, from the TUI test renderer at 80x24 and 120x34. No herdr is started.
# Usage: scripts/enter-herdr-failure-proof.sh [output folder]
# Without a folder the frames go to a new temporary folder. A folder inside the
# repository must be one git ignores, so frames are never committed.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
# shellcheck source=scripts/gotmpdir.sh
. scripts/gotmpdir.sh
gotmp_export
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-enter-herdr-proof.XXXXXX")}"  # result, kept
mkdir -p "$out"
# go test runs inside the package folder, so the test gets an absolute path.
out="$(cd "$out" && pwd)"
repo="$(pwd)"
case "$out/" in
"$repo/"*)
	if ! git check-ignore -q --no-index "${out#"$repo/"}/enter-frame.txt"; then
		echo "enter-herdr-failure-proof: $out is tracked by git; use a temporary folder or one git ignores, such as tmp/" >&2
		exit 1
	fi
	;;
esac
export AGENT_NET_PROOF_DIR="$out"
go test ./internal/tui -run '^TestEnterHerdrFailureProofScenario$' -count=1
ls "$AGENT_NET_PROOF_DIR"/enter-*.txt
