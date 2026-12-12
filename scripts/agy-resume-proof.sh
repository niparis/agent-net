#!/usr/bin/env bash
# Proof that agent-net never makes an agy subagent a session of its own and
# never starts a second agy on a conversation that runs. Step 1 runs the daemon
# and gateway tests against a fake agy, a fake herdr and a test gateway. Step 2
# renders the TUI at 80x24 and 120x34 for a resume of a running lead and of a
# subagent. No real setup is read and no real agy or herdr is used.
# Usage: scripts/agy-resume-proof.sh [output folder]
# Without a folder the frames go to a new temporary folder.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
export GOTMPDIR="${GOTMPDIR:-/tmp/agent-net-gotmp}"
mkdir -p "$GOTMPDIR"
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-agy-resume-proof.XXXXXX")}"  # result, kept
mkdir -p "$out"
# go test runs inside the package folder, so the test gets an absolute path.
out="$(cd "$out" && pwd)"
printf 'Build: %s\n' "$AGENT_NET_PROOF_BUILD"
printf '\nStep 1: a subagent never replaces its parent; resume starts no second agy; a replace back restores the lead.\n'
go test ./internal/daemon -count=1 -v -run '^(TestAgyFailedSummaryReadKeepsAKnownSubagentAway|TestAgyQueuedTakeOverByASubagentNeverRuns|TestSessionResumeAgyRefusesASubagentConversation|TestSessionResumeAgyOpensTheRunningProcess)$' |
	grep -E '^( *--- |ok|FAIL)'
go test ./internal/gateway -count=1 -v -run '^TestReplaceBackRestoresTheFirstSession$' |
	grep -E '^( *--- |ok|FAIL)'
printf '\nStep 2: resume the running lead, then a subagent, in the TUI.\n'
export AGENT_NET_PROOF_DIR="$out"
go test ./internal/tui -run '^TestVisualProofResumeRunningAgyLead$' -count=1 >/dev/null
for frame in "$out"/agy-resume-*.txt; do
	printf '\n'
	cat "$frame"
done
printf '\nErrors: none\n'
