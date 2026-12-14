#!/bin/sh
# Reproduce the gateway actions using the existing isolated store harness.
set -eu
export LC_ALL=C TZ=UTC
printf 'Build: %s\n' "$(git rev-parse HEAD)"
printf 'Open: a temporary gateway store with two enrolled test sessions.\n'
printf 'Send: deliver a request while its recipient waits for its user.\n'
printf 'Announce: store a blocked task under a repo lead.\n'
printf 'Inspect: the retired prompt stamp columns are absent.\n'
go test -v ./internal/gateway -run '^(TestDeliveredRequestKeepsWaitWithoutNotice|TestBlockedAnnounceStoresTaskWithoutNotice|TestRequestPromptStampColumnsRemoved)$'
