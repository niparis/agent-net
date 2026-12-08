#!/bin/sh
# scripts/herdr-suspend-proof.sh: text frames for ctrl+z and typing in a herdr
# pane. A real herdr runs in a temporary config folder of its own, never the
# owner's servers, with a stand-in program that handles ctrl+z as agy does.
# When agy is installed it is started too, not signed in, in a temporary home.
# Usage: scripts/herdr-suspend-proof.sh [output folder]
# Without a folder the frames go to a new temporary folder. Needs herdr and bash.
set -eu
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
export GOTMPDIR="${GOTMPDIR:-/tmp/agent-net-gotmp}"
mkdir -p "$GOTMPDIR"
export AGENT_NET_PROOF_BUILD
AGENT_NET_PROOF_BUILD="$(git rev-parse HEAD)"
out="${1:-$(mktemp -d "${TMPDIR:-/tmp}/agent-net-suspend-proof.XXXXXX")}"  # result, kept
mkdir -p "$out"
# go test runs inside the package folder, so the test gets an absolute path.
export AGENT_NET_PROOF_DIR
AGENT_NET_PROOF_DIR="$(cd "$out" && pwd)"
herdr="$(command -v herdr)" || { echo "herdr-suspend-proof: herdr is not installed" >&2; exit 1; }
AGENT_NET_HERDR_BIN="$herdr" AGENT_NET_AGY_BIN="$(command -v agy || true)" go test ./internal/daemon -run '^TestHerdrSuspendRealPane$' -count=1 -v
ls "$AGENT_NET_PROOF_DIR"/herdr-suspend-*.txt
