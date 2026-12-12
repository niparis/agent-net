#!/usr/bin/env bash
# Proof that a message an idle agy session does not take says why, and that it
# is typed once the prompt is idle. Step 1 runs the daemon tests against a fake
# agy and a fake herdr. Step 2 renders the TUI message body at 80x24 and 120x34.
# No real setup is read and no real agy or herdr is used.
# Usage: scripts/agy-held-proof.sh [output folder]
# Without a folder the frames go to a new temporary folder.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
export GOTMPDIR="${GOTMPDIR:-/tmp/agent-net-gotmp}"
mkdir -p "$GOTMPDIR"
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-agy-held-proof.XXXXXX")}"  # result, kept
mkdir -p "$out"
# go test runs inside the package folder, so the test gets an absolute path.
out="$(cd "$out" && pwd)"
printf 'Build: %s\n' "$AGENT_NET_PROOF_BUILD"
printf '\nStep 1: deliver to an idle fake agy session that cannot be typed into.\n'
go test ./internal/daemon -count=1 -v -run '^(TestAgyHeldDeliverySaysWhy|TestAgyHeldReasonReachesTheSenderAndTheLogOncePerChange|TestAgyTypesWhenTheTranscriptNamesAWorkingHint|TestAgyHeldMessageDoesNotStartAnotherPass|TestAgyUntypeableMessageDoesNotBlockTheQueue)$' |
	grep -E '^( *--- |ok|FAIL)'
printf '\nStep 2: open such a message in the TUI.\n'
export AGENT_NET_PROOF_DIR="$out"
go test ./internal/tui -run '^TestAgyHeldProofScenario$' -count=1 >/dev/null
for frame in "$out"/agy-held-*.txt; do
	printf '\n'
	cat "$frame"
done
printf '\nErrors: none\n'
