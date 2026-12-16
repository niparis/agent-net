#!/usr/bin/env bash
# Shows `agent-net prices` against a real gateway and daemon in throwaway
# folders. Before machines_find was allowed for cli clients the command failed
# with: method "machines_find" is not available to cli clients.
#
# Every step waits on state: the gateway listening line, then a status answer
# from the daemon, then the command's own exit code.
set -euo pipefail
export LC_ALL=C LANG=C TZ=UTC
cd "$(dirname "$0")/.."
go_cmd=$(command -v go || printf '%s/.local/go/bin/go' "$HOME")
export GOCACHE="${GOCACHE:-/tmp/agent-net-gocache}"
# A unix socket path is limited to about 104 bytes, so keep the run folder short.
T=
for base in /tmp "${XDG_CACHE_HOME:-$HOME/.cache}" "$HOME/Library/Caches"; do
	[ ${#base} -le 60 ] || continue
	mkdir -p "$base" 2>/dev/null || continue
	T=$(mktemp -d "$base/verify-prices.XXXXXX" 2>/dev/null) || T=
	[ -n "$T" ] && break
done
[ -n "$T" ] || { echo "no short writable folder for the daemon socket" >&2; exit 2; }
BIN=$T/bin
mkdir -p "$BIN" "$T/empty" "$T/home" "$T/gw"
pids=()
cleanup() {
	for p in "${pids[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null || true; done
	# The daemon starts helpers in this run folder, so stop by binary path too.
	for p in $(pgrep -f "^$BIN/" || true); do kill "$p" 2>/dev/null || true; done
	wait 2>/dev/null || true
	rm -rf "$T"
}
trap cleanup EXIT

printf 'build: %s\n' "$(git rev-parse HEAD)"
printf 'scenario: agent-net prices reads the prices view as a cli client\n'

# A sandbox can refuse writes to the module cache, and a build that resolves the
# main module version wants one. The check does not need the VCS stamp.
"$go_cmd" build -buildvcs=false -o "$BIN/agent-net" ./cmd/agent-net

port=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
"$BIN/agent-net" gateway --listen "127.0.0.1:$port" --data "$T/gw" >"$T/gateway.log" 2>&1 &
pids+=($!)
for _ in $(seq 100); do grep -q "listening" "$T/gateway.log" && break; sleep 0.1; done

an() {
	HOME="$T/home" AGENT_NET_CONFIG_DIR="$T/cfg" AGENT_NET_STATE_DIR="$T/state" \
		AGENT_NET_SOCKET="$T/daemon.sock" AGENT_NET_GATEWAY_DATA="$T/gw" \
		AGENT_NET_CLAUDE_SESSIONS_DIR="$T/empty" "$BIN/agent-net" "$@"
}
join=$(an enroll --data "$T/gw" --host 127.0.0.1 --port "$port" 2>/dev/null)
an join "$join" >/dev/null
an daemon >"$T/daemon.log" 2>&1 &
pids+=($!)
for _ in $(seq 100); do
	out=$(an status --json 2>/dev/null) && grep -q '"connected": *true' <<<"$out" && break
	sleep 0.1
done
an status --json | grep -q '"connected": *true' || { printf 'errors seen: the daemon did not connect\n' >&2; exit 1; }

printf '\nstep: agent-net prices --json\n'
json=$(an prices --json)
printf 'exit: 0\nframe:\n%s\n' "$json"
grep -q '"machines"' <<<"$json" || { printf 'errors seen: the JSON has no machines\n' >&2; exit 1; }
grep -q '"providers"' <<<"$json" || { printf 'errors seen: the JSON has no providers\n' >&2; exit 1; }
grep -q '"merge_queue"' <<<"$json" || { printf 'errors seen: the JSON has no merge queue\n' >&2; exit 1; }

printf '\nstep: agent-net prices\n'
text=$(an prices)
printf 'exit: 0\nframe:\n%s\n' "$text"
for want in MACHINES PROVIDERS "MERGE QUEUE" "ACTIVE FILES"; do
	grep -q "$want" <<<"$text" || { printf 'errors seen: the table has no %s\n' "$want" >&2; exit 1; }
done

printf '\nerrors seen: none\n'
