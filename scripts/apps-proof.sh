#!/bin/sh
# Show the Connected apps and Settings screens at 80x24 and 120x34 after the
# phone console removal. The tests compare the frames; this prints them.
set -eu
cd "$(dirname "$0")/.."
go test ./internal/tui -run '^(TestAppsPublicAndBotsScreens|TestSettingsGoldens)$' -count=1
for name in connected_apps_public_on_80 connected_apps_public_on_120 settings_80x24 settings_120x34; do
	printf '\n=== %s ===\n' "$name"
	cat "internal/tui/testdata/$name.golden"
done
