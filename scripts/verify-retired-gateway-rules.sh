#!/bin/sh
# Reproduce the gateway actions using the existing isolated store harness.
set -eu
export LC_ALL=C TZ=UTC
printf 'Build: %s\n' "$(git rev-parse HEAD)"
printf 'Open: a temporary gateway store with two enrolled test sessions.\n'
printf 'Send: deliver a request while its recipient waits for its user.\n'
printf 'Announce: store a blocked task under a repo lead.\n'
printf 'Read: session tasks stay as announced after a worker ends.\n'
printf 'Inspect: the retired prompt stamp columns are absent.\n'
go test -v ./internal/gateway -run '^(TestDeliveredRequestKeepsWaitWithoutNotice|TestBlockedAnnounceStoresTaskWithoutNotice|TestRequestPromptStampColumnsRemoved|TestLeadTickHasOnlyItsOwnChanges|TestEndedWorkerTaskStaysAsAnnounced)$'

go test ./internal/protocol -run '^TestRetiredPromptStampIgnored$'
frames=$(mktemp -d)
trap 'rm -rf "$frames"' EXIT HUP INT TERM
printf 'Frames: fixed UTC fixtures, dark theme, terminal cells at 80x24 and 120x34.\n'
AGENT_NET_SCREEN_CHILD=1 go test ./internal/tui -run '^(TestRetiredPromptScenes|TestRetiredWorkerNoteScenes)$' -screens "$frames"
for frame in "$frames"/*.ansi; do
    printf '\nFrame: %s\n' "$(basename "$frame")"
    cat "$frame"
done
