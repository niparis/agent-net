#!/bin/sh
# Run the plugin against a fake OpenCode context and a fake daemon socket.
# Needs network the first time (installs typescript into a temporary directory).
set -eu
# Behave the same everywhere, also inside an agent-net worker: the plugin must
# not see the worker or socket variables of the session that runs this test.
for v in $(env | sed -n 's/^\(AGENT_NET_[A-Za-z0-9_]*\)=.*/\1/p'); do unset "$v"; done
here=$(cd "$(dirname "$0")" && pwd)
# macOS mktemp -d without a template ignores TMPDIR, and a sandbox may block
# the system temp folder.
tmp=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-plugin.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
# A sandbox can make ~/.npm read-only. Keep the npm cache in the temporary folder
# unless the caller set one.
export npm_config_cache="${npm_config_cache:-$tmp/npm-cache}"
cd "$tmp"
npm init -y >/dev/null
npm install --loglevel error typescript@5
node "$here/test/plugin.test.mjs" "$here/agent-net.ts" "$tmp"
