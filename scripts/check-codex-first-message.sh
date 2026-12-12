#!/bin/sh
# check-codex-first-message.sh: run a session start with a first message
# through the real Codex app server, with a local fake model.
#
# The start names the machine by the name the gateway shows, which is the path
# that once relayed a same-machine start to itself: the Codex thread got no
# turn, so it wrote no rollout and could not be resumed. This check proves a
# rollout exists, the first turn answered, and a second message answered too.
#
# The app server is real; the model is the existing local fake model, so no
# model is paid and the owner's Codex is never opened.
#
# Usage: scripts/check-codex-first-message.sh
#   CODEX_BIN=/path/to/codex   the Codex CLI to use (default: codex on PATH)
#   AGENT_NET_CHECK_DIR=DIR    base for the temporary files
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
codex_bin=${CODEX_BIN:-$(command -v codex || true)}
if [ -z "$codex_bin" ]; then
  echo "check-codex-first-message: codex is not on PATH; set CODEX_BIN" >&2
  exit 2
fi

# The Unix sockets in this check need short paths (macOS limits one to 104
# bytes). The base is removed again.
base=${AGENT_NET_CHECK_DIR:-"$HOME/Library/Caches/anc"}
rm -rf "$base"
mkdir -p "$base/tmp"

cleanup() {
  rm -rf "$base"
}
trap cleanup EXIT INT TERM

echo "codex: $codex_bin"
cd "$root"
TMPDIR=$base/tmp \
AGENT_NET_REAL_CODEX_BIN=$codex_bin \
go test ./internal/daemon -run '^TestRealCodexFirstMessageAndSecondTurn$' -count=1 -v
