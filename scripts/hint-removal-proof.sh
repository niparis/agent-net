#!/usr/bin/env bash
# Show what an upgrade does to the hooks of the removed `agent-net hint`, with a
# real binary, gateway and daemon under a temporary HOME. Prints the steps.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
# shellcheck source=scripts/gotmpdir.sh
. scripts/gotmpdir.sh
gotmp_export
# Short, so the daemon socket path stays under the macOS limit.
state="$(mktemp -d "${TMPDIR:-/tmp}/hp.XXXXXX")"
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; rm -rf "$state"' EXIT
go build -o "$state/agent-net" ./cmd/agent-net

# A clean environment. A stand-in claude comes first on PATH, so the real one
# never runs.
mkdir -p "$state/bin"
printf '#!/bin/sh\nexit 0\n' >"$state/bin/claude"
chmod +x "$state/bin/claude"
run() {
  env -i HOME="$state/home" PATH="$state/bin:/usr/bin:/bin" AGENT_NET_NO_SERVICE=1 AGENT_NET_NO_AUTO_UPGRADE=1 \
    AGENT_NET_CONFIG_DIR="$state/config" AGENT_NET_STATE_DIR="$state/state" AGENT_NET_SOCKET="$state/s" \
    AGENT_NET_GATEWAY_DATA="$state/gateway" AGENT_NET_CLAUDE_SESSIONS_DIR="$state/sessions" \
    "$state/agent-net" "$@"
}
wait_for() {
  for _ in $(seq 100); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 0.2
  done
  echo "timed out: $*" >&2
  return 1
}
settings="$state/home/.claude/settings.json"
old_hooks() {
  mkdir -p "$state/home/.claude"
  cat >"$settings" <<JSON
{"model": "opus", "hooks": {
  "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "$state/agent-net hint", "timeout": 2, "if": "Bash(gh pr merge*)"}]}],
  "PostToolUseFailure": [{"hooks": [{"type": "command", "command": "$state/agent-net hint", "timeout": 2}]}],
  "Stop": [{"hooks": [{"type": "command", "command": "notify-done"}]}]
}}
JSON
}
step() { printf '\n== %s\n' "$*"; }

echo "build: $(git rev-parse HEAD)"
port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
env -i HOME="$state/home" AGENT_NET_GATEWAY_DATA="$state/gateway" "$state/agent-net" gateway --listen "127.0.0.1:$port" >"$state/gateway.log" 2>&1 &
pids+=($!)
wait_for run enroll --host 127.0.0.1 --port "$port"
join="$(run enroll --host 127.0.0.1 --port "$port" 2>/dev/null)"

step "settings.json before"
old_hooks
cat "$settings"

step "agent-net setup"
run setup --join "$join" --no-service --none --no-herdr 2>&1 | grep -i 'hint\|integrations'
step "settings.json after setup"
cat "$settings"

step "agent-net daemon, on a machine that still has the hooks"
old_hooks
run daemon >"$state/daemon.log" 2>&1 &
pids+=($!)
wait_for grep -q 'running, socket' "$state/daemon.log"
grep 'hint' "$state/daemon.log"
step "settings.json after the daemon start"
cat "$settings"

step "agent-net setup --claude-hint-hook"
run setup --claude-hint-hook 2>&1 | head -1 || true
step "agent-net hint"
run hint 2>&1 | head -1 || true
