#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
printf 'build: %s\n' "$(git rev-parse HEAD)"
LC_ALL=C TZ=UTC go test -count=1 ./internal/daemon -run '^TestLeadCharter(SetDirectReport|RefusesNonLead|RefusesOtherLevels)$' -v
