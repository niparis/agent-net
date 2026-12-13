#!/bin/sh
# The release owner also follows docs/codex-background-verify.md on the Mac.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
AGENT_NET_PROOF_BUILD=$(git rev-parse HEAD)
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_DIR=${AGENT_NET_PROOF_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-codex-quit-proof.XXXXXX")} # result, kept
mkdir -p "$AGENT_NET_PROOF_DIR"
AGENT_NET_PROOF_DIR=$(cd "$AGENT_NET_PROOF_DIR" && pwd)
export AGENT_NET_PROOF_DIR
printf 'build: %s\n' "$AGENT_NET_PROOF_BUILD"
printf 'scenario: idle subscription, owner stop, worker isolation, shutdown, approval silence\n'
go test ./internal/daemon -run '^(TestCodexBackgroundResumeReachableAfterTurn|TestCodexBackgroundOwnerStopDoesNotResume|TestCodexRetentionLeavesWorkersAlone|TestCodexRetentionShutdown|TestCodexRetainedSubscriptionDoesNotAnswerApproval|TestCodexShutdownThreadGoesOffline|TestCodexDoesNotReviveShutdownThread|TestCodexSharedThreadStop|TestCodexSharedThreadStopFailureKeepsSession|TestCodexStoppedConversationResumes)$' -count=1
go test ./internal/tui -run '^TestCodex(Quit|Stop)ProofScenario$' -count=1
printf 'Text frames: %s\n' "$AGENT_NET_PROOF_DIR"
printf 'errors: none\n'
