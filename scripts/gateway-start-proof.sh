#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
printf 'Build: %s\n' "$(git rev-parse HEAD)"
printf 'Scenario: start a gateway with a temporary store and capture its startup log\n'
printf 'Errors: reported by the test below\n'
go test ./cmd/agent-net -run '^TestGatewayStartedLog$' -count=1 -v
