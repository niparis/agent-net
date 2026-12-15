#!/bin/sh
# Show the receiver frames from the existing adapter test harnesses.
set -eu
root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
GOCACHE=$(go env GOCACHE)
GOMODCACHE=$(go env GOMODCACHE)
export GOCACHE GOMODCACHE
export HOME="$tmp/home" NPM_CONFIG_CACHE="$tmp/npm" LC_ALL=C COLUMNS=120 LINES=34 OWNER_WORDS_PROOF=1
mkdir -p "$HOME"
cd "$root"
printf 'Build: %s\n' "$(git rev-parse HEAD)"
printf 'Step: deliver a peer message with a verified owner note. Frame: Claude.\n'
go test ./internal/daemon/claude -run '^TestBuildFrameShowsOwnerWords$' -count=1 -v
printf 'Step: deliver the same note. Frame: Codex.\n'
go test ./internal/daemon -run '^TestCodexMessageShowsOwnerWords$' -count=1 -v
printf 'Step: deliver the same note. Frame: Pi.\n'
plugins/pi/test.sh
printf 'Step: deliver the same note. Frame: OpenCode.\n'
plugins/opencode/test.sh
printf 'Step: deliver a bot-headed batch and an in-person message. Frames: gateway.\n'
go test ./internal/gateway -run '^(TestBotBatchDeliveryKeepsOwnerWords|TestMessageOwnerWordsInPersonShowsEarlierSegment)$' -count=1 -v
printf 'Step: restart the gateway and deliver a queued message. Frame: receiver.\n'
go test ./internal/daemon -run '^TestMessageOwnerWordsQueuedAcrossGatewayRestart$' -count=1 -v
printf 'Errors: none if this script reached the end.\n'
