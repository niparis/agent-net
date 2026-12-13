#!/bin/sh
# The hand-back protocol has no screen; verbose test output is its scenario evidence.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
go test -count=1 ./internal/daemon -run '^TestContinuedHandback' -v
