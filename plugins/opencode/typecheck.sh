#!/bin/sh
# Type-check agent-net.ts against the published @opencode/plugin types.
# OpenCode bundles these types in its binary, so they are installed into a
# temporary directory (needs network the first time). The files are laid out as
# setup writes them: the plugin in plugins/, the catalog in agent-net/ beside it.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
# macOS mktemp -d without a template ignores TMPDIR, and a sandbox may block
# the system temp folder.
tmp=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-plugin.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
# A sandbox can make ~/.npm read-only. Keep the npm cache in the temporary folder
# unless the caller set one.
export npm_config_cache="${npm_config_cache:-$tmp/npm-cache}"
mkdir -p "$tmp/opencode/plugins" "$tmp/opencode/agent-net"
cp "$here/agent-net.ts" "$tmp/opencode/plugins/"
cp "$here/tools.gen.ts" "$tmp/opencode/agent-net/"
cp "$here/tsconfig.json" "$tmp/opencode/plugins/"
cd "$tmp"
npm init -y >/dev/null
npm install --loglevel error @opencode/plugin@2.2.0 effect@4.0.1 @types/node@26.6.12 typescript@7.1.2
npx tsc --noEmit -p opencode/plugins/tsconfig.json
echo "typecheck ok"
