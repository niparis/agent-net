#!/bin/sh
# Type-check agent-net.ts against the globally installed Pi types.
# Node's types come from a pinned @types/node in a temporary directory, not from
# Pi's node_modules: a Pi install can have an empty @types/node folder, and then
# tsc fails with TS2688.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
pi="$(npm root -g)/@earendil-works/pi-coding-agent"
# Exit code 3 tells scripts/test-changed.sh that a prerequisite is missing, so it skips this check.
[ -d "$pi" ] || { echo "Pi not found at $pi (install it globally first)" >&2; exit 3; }
for f in "$pi/dist/index.d.ts" "$pi/node_modules/typebox/build/index.d.mts"; do
  [ -f "$f" ] || { echo "Pi type file missing: $f (reinstall Pi globally first)" >&2; exit 3; }
done
# macOS mktemp -d without a template ignores TMPDIR, and a sandbox may block
# the system temp folder.
tmp=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-plugin.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
# A sandbox can make ~/.npm read-only. Keep the npm cache in the temporary folder
# unless the caller set one.
export npm_config_cache="${npm_config_cache:-$tmp/npm-cache}"
cd "$tmp"
npm init -y >/dev/null
npm install --loglevel error typescript@7.1.2 @types/node@22.20.8
cat > "$tmp/tsconfig.json" <<EOF
{
  "extends": "$here/tsconfig.json",
  "compilerOptions": {
    "typeRoots": ["$tmp/node_modules/@types"],
    "paths": {
      "@earendil-works/pi-coding-agent": ["$pi/dist/index.d.ts"],
      "typebox": ["$pi/node_modules/typebox/build/index.d.mts"]
    }
  },
  "include": ["$here/agent-net.ts"]
}
EOF
"$tmp/node_modules/.bin/tsc" --noEmit -p "$tmp/tsconfig.json"
echo "typecheck ok"
