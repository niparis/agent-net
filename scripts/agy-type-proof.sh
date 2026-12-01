#!/bin/sh
# scripts/agy-type-proof.sh: text frames and timings for the agy typing path.
#
# The test runs the real agy in a herdr server it starts in a temporary config
# folder of its own, never the owner's, and creates only conversations in
# temporary folders. It measures the old send-text path and the new paste path
# over the same 2000 character message, and shows that a half-typed owner draft
# stops agent-net from typing.
#
# Usage: scripts/agy-type-proof.sh [output folder]
# Without a folder the frames go to a new temporary folder. Needs herdr and agy.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
export GOTMPDIR="${GOTMPDIR:-/tmp/agent-net-gotmp}"
mkdir -p "$GOTMPDIR"
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
# herdr keeps a socket under the config folder, and socket paths must stay
# short, so the test root goes on a short tmpfs when one is writable.
root="$(mktemp -d /dev/shm/agent-net-agy-type.XXXXXX 2>/dev/null || mktemp -d "${TMPDIR:-/tmp}/agent-net-agy-type.XXXXXX")"
trap 'rm -rf "$root"' EXIT
export AGENT_NET_PROOF_ROOT="$root"
out="${1:-$root/frames}"
mkdir -p "$out"
# go test runs inside the package folder, so the test gets an absolute path.
export AGENT_NET_PROOF_DIR
AGENT_NET_PROOF_DIR="$(cd "$out" && pwd)"
herdr="$(command -v herdr)" || { echo "agy-type-proof: herdr is not installed" >&2; exit 1; }
agy="$(command -v agy)" || { echo "agy-type-proof: agy is not installed" >&2; exit 1; }
AGENT_NET_HERDR_BIN="$herdr" AGENT_NET_AGY_BIN="$agy" AGENT_NET_PROOF_HOME="$HOME" go test ./internal/daemon -run '^TestAgyTypeRealPane$' -count=1 -v
ls "$AGENT_NET_PROOF_DIR"/agy-type-*.txt
