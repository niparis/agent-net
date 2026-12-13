#!/bin/sh
# Run the gateway approval scenario without connecting to a real daemon.
set -eu
cd "$(dirname "$0")/.."
printf 'build: %s (plus working tree changes, if any)\n' "$(git rev-parse HEAD)"
export LC_ALL=C TZ=UTC
# The delivery rig supplies its own temporary store and fixed sample change.
go test ./internal/gateway -run '^TestStepReportShortOwnerApproval$' -v
