#!/bin/sh
# Capture the agent-facing charter at the hook boundary with isolated fixtures.
set -eu
cd "$(dirname "$0")/.."
printf 'build: %s\n' "$(git rev-parse HEAD)"
LC_ALL=C TZ=UTC go test ./internal/daemon -run '^(TestMergerBriefRestoredAfterCompaction|TestExternallyStartedMergerGetsBriefAfterDaemonRestart|TestCodexChangedCharterDeliveredOnce|TestCodexNewMergerGetsBrief|TestCodexUnchangedCharterAddsNothing|TestCodexCompactionNoticeRestoresCharter)$' -v

if [ -n "${CODEX_BIN:-}" ]; then
  AGENT_NET_REAL_CODEX_BIN=$CODEX_BIN LC_ALL=C TZ=UTC go test ./internal/daemon -run '^TestRealCodexMergerCharterDelivery$' -count=1 -v
fi
