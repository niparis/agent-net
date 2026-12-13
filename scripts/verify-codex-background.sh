#!/bin/sh
# The release owner also follows docs/codex-background-verify.md on the Mac.
set -eu
cd "$(dirname "$0")/.."
printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'scenario: idle subscription, owner stop, worker isolation, shutdown\n'
go test ./internal/daemon -run '^(TestCodexBackgroundResumeReachableAfterTurn|TestCodexBackgroundOwnerStopDoesNotResume|TestCodexRetentionLeavesWorkersAlone|TestCodexRetentionShutdown)$'
printf 'errors: none\n'
