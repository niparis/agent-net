#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
printf 'Build: %s\n' "$(git rev-parse HEAD)"
printf 'Action: reload with four simulated bootstrap failures, then recover.\n'
printf 'Action: reload with persistent bootstrap failures.\n'
LC_ALL=C go test ./internal/setup -run 'TestReloadRetriesAfterEIO|TestReloadLogsPermanentFailure' -v
printf 'Action: restart an unloaded daemon service.\n'
LC_ALL=C go test ./internal/setup -run '^TestRestartServiceBootstrapsUnloadedLaunchAgent$' -v
