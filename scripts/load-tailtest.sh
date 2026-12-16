#!/bin/sh
# load-tailtest repeats the daemon test named by $TEST while busy processes
# load the CPU, to catch waits that follow the wall clock instead of the code
# under test. Run it through the machine's slot:
#
#   agent-net test-run -- sh scripts/load-tailtest.sh
#
# BUSY sets how many busy processes load the machine (default 16, the test
# host has 8 cores). They start only after the slot is granted, and every one
# is killed by its captured pid, never by name.
set -u
: "${TEST:=TestWorkerRecordKeepsTheFullFirstTask}"
: "${BUSY:=16}"
: "${COUNT:=50}"

pids=""
out=$(mktemp "${TMPDIR:-/tmp}/load-tailtest.XXXXXX")
trap 'for p in $pids; do kill "$p" 2>/dev/null; done; rm -f "$out"' EXIT INT TERM
i=0
while [ "$i" -lt "$BUSY" ]; do
	yes >/dev/null &
	pids="$pids $!"
	i=$((i + 1))
done

go test ./internal/daemon -run "^${TEST}\$" -count="$COUNT" -v >"$out" 2>&1
rc=$?
awk '/^(--- |ok |FAIL|PASS)/ || /DATA RACE|panic:|timed out/' "$out"
exit $rc
