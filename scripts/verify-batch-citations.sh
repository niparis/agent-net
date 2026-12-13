#!/bin/sh
# Replay the held-message scenario using the gateway's temporary store fixture.
set -eu
printf 'Build: %s\n' "$(git rev-parse HEAD)"
printf 'Scenario: open a held batch, then read an external citation\n'
go test ./internal/gateway -run '^TestCitedNotesSkipMessagesAlreadyInBatch$' -v
