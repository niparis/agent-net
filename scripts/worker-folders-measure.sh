#!/bin/sh
# scripts/worker-folders-measure.sh: what a worker's folders cost in build time,
# before and after decision 0211. It times `go build ./... && go vet ./...` on
# this repository and `uv sync` in a small Python project, cold and then warm.
#
# "before" is the environment of a worker of 0.5.x: its own GOCACHE, GOTMPDIR and
# uv cache. "after" is XDG_CACHE_HOME and TMPDIR. On macOS Go ignores
# XDG_CACHE_HOME, so "after" runs with a temporary HOME, whose Library/Caches
# stands in for the user cache folder a worker may write.
#
# Usage: scripts/worker-folders-measure.sh [go|uv]   (default: both)
#
# Everything is made under a temporary folder and removed at the end. uv needs
# the network (PyPI).
set -eu
part=${1:-all}
case $part in all | go | uv) ;; *) echo "usage: $0 [go|uv]" >&2; exit 2 ;; esac

cd "$(dirname "$0")/.."
repo=$PWD
work=$(mktemp -d "${TMPDIR:-/tmp}/agent-net-measure.XXXXXX")
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT

# Found with the caller's HOME, so a temporary HOME neither downloads the modules
# again nor looks for another Python.
GOMODCACHE=$(go env GOMODCACHE)
export GOMODCACHE
python=$(command -v python3)
os=$(uname -s)
# /usr/bin/clang on macOS is a shim whose cache depends on HOME, so a temporary
# HOME would make it write where a worker may not. Name the real compiler.
if [ "$os" = Darwin ]; then
	CC=$(xcrun -f clang)
	CXX=$(xcrun -f clang++)
	SDKROOT=$(xcrun --show-sdk-path)
	export CC CXX SDKROOT
fi

now() { perl -MTime::HiRes=time -e 'printf "%.2f", time'; }
timed() { # label command...
	label=$1
	shift
	start=$(now)
	"$@" >"$work/last.log" 2>&1 || { cat "$work/last.log" >&2; exit 1; }
	# The load average says how far to trust the time.
	load=$(uptime | sed 's/.*load average[s]*: *//')
	perl -e 'printf "%-40s %6.1f s  (load %s)\n", $ARGV[0], $ARGV[2] - $ARGV[1], $ARGV[3]' "$label" "$start" "$(now)" "$load"
}

mkdir -p "$work/py" "$work/before/gotmp" "$work/before/gocache" "$work/before/uv" \
	"$work/after/cache" "$work/after/tmp" "$work/after/home"
cat >"$work/py/pyproject.toml" <<'EOF'
[project]
name = "measure"
version = "0.0.0"
requires-python = ">=3.9"
dependencies = ["requests==2.32.3", "rich==13.9.4", "pydantic==2.12.5"]
EOF

build() { (cd "$repo" && go build ./... && go vet ./...); }
sync_py() { rm -rf "$work/py/.venv" && (cd "$work/py" && uv sync --python "$python"); }

before() {
	GOCACHE="$work/before/gocache" GOTMPDIR="$work/before/gotmp" UV_CACHE_DIR="$work/before/uv" "$@"
}

after() {
	(
		unset GOCACHE GOTMPDIR UV_CACHE_DIR
		export XDG_CACHE_HOME="$work/after/cache" TMPDIR="$work/after/tmp"
		[ "$os" != Darwin ] || export HOME="$work/after/home"
		"$@"
	)
}

echo "$os $(uname -m), $(go version | cut -d' ' -f3), $(uv --version), commit $(git rev-parse --short HEAD)"
if [ "$part" != uv ]; then
	timed "before: go build + vet, cold" before build
	timed "before: go build + vet, warm" before build
	timed "after:  go build + vet, cold" after build
	timed "after:  go build + vet, warm" after build
fi
if [ "$part" != go ]; then
	timed "before: uv sync, cold" before sync_py
	timed "before: uv sync, same worker again" before sync_py
	# A new worker had an empty uv cache of its own.
	rm -rf "$work/before/uv"
	timed "before: uv sync, next worker" before sync_py
	timed "after:  uv sync, cold" after sync_py
	timed "after:  uv sync, same or next worker" after sync_py
fi
