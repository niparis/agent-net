#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$root"

go test ./internal/tui -run '^TestSessionsMarkOnlyLoopTarget$|^TestSessionsMarkOnlyTheAgentLoopTarget$' -count=1 -v
