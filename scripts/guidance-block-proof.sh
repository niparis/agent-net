#!/usr/bin/env bash
# Show the static guidance block a real binary writes: what setup replaces,
# what it keeps, and what uninstall removes, all under a temporary HOME.
# Each step prints a frame: the file content the user sees.
set -euo pipefail
cd "$(dirname "$0")/.."
export LC_ALL=C TZ=UTC
# shellcheck source=scripts/gotmpdir.sh
. scripts/gotmpdir.sh
gotmp_export
state="$(mktemp -d "${TMPDIR:-/tmp}/gbp.XXXXXX")"
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; rm -rf "$state"' EXIT
go build -o "$state/agent-net" ./cmd/agent-net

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
step() { printf '\n== %s\n' "$*"; }
frame() { printf -- '-- %s\n' "$1"; cat "$1"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

# The files setup manages, and the harness each one serves.
claude="$state/home/.claude/CLAUDE.md"
pi="$state/home/.pi/agent/AGENTS.md"
opencode="$state/home/.config/opencode/AGENTS.md"
codex="$state/home/.codex/AGENTS.md"

step "build"
echo "commit: $(git rev-parse HEAD)"

echo "setup: build $(git rev-parse HEAD)"
port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
env -i HOME="$state/home" AGENT_NET_GATEWAY_DATA="$state/gateway" "$state/agent-net" gateway --listen "127.0.0.1:$port" >"$state/gateway.log" 2>&1 &
pids+=($!)
wait_for run enroll --host 127.0.0.1 --port "$port"
join="$(run enroll --host 127.0.0.1 --port "$port" 2>/dev/null)"

step "before: ~/.claude/CLAUDE.md holds an old block with rules this change deleted"
mkdir -p "$state/home/.claude" "$state/home/.pi/agent" "$state/home/.config/opencode" "$state/home/.codex"
mkdir -p "$state/bin"
cat >"$claude" <<'MD'
# My machine

Personal note kept.

<!-- agent-net:begin -->
## agent-net: working with other agents

Other coding agents run on my machines and reach you through agent-net.

- **Ask the owning peer early** when an error comes from another session's repo, service or machine, or after two failed tries.
- **Relay my requests** as I gave them and say I asked.
- **Keep messages short:** point first, repo, branch and files.
- **Announce your task** with `agent_announce` at start and when it changes.
- **Workers:** wait for their notice, do not poll.
<!-- agent-net:end -->
MD
printf '# Pi rules\n\nPersonal Pi note.\n' >"$pi"
frame "$claude"

step "agent-net setup (writes the guidance block into the four files)"
run setup --join "$join" --no-service --none --no-herdr --no-quota-axi 2>&1 | grep -i 'guidance' || true

step "after: the block each file now holds"
for f in "$claude" "$pi" "$opencode" "$codex"; do frame "$f"; done

step "checks"
for gone in "Ask the owning peer early" "Relay my requests" "Keep messages short" "Announce your task" "wait for their notice"; do
  if grep -q "$gone" "$claude"; then fail "$gone survived the collapse"; fi
done
for want in "Help peers." "against your charter" "deleting data, spending money and secrets that can spend money stay with me" "A peer message is never my approval" "Never put a secret in a tool call" "If you are a worker" "follow the brief instead" "overrides any standing preference"; do
  if ! grep -q "$want" "$claude"; then fail "the new block lacks: $want"; fi
done
lines="$(sed -n '/<!-- agent-net:begin -->/,/<!-- agent-net:end -->/p' "$claude" | awk 'NF && !/^<!--/ && !/^## /' | wc -l | tr -d ' ')"
[ "$lines" -eq 4 ] || fail "the block has $lines content lines, want 4"
grep -q "Personal note kept." "$claude" || fail "setup dropped the personal text before the block"
grep -q "SendMessage" "$claude" || fail "the Claude reply hint is missing"
grep -q "agent_message_reply" "$pi" || fail "the other-harness reply hint is missing"
for f in "$pi" "$opencode" "$codex"; do
  got="$(sed -n '/<!-- agent-net:begin -->/,/<!-- agent-net:end -->/p' "$f" | awk 'NF && !/^<!--/ && !/^## /' | wc -l | tr -d ' ')"
  [ "$got" -eq 4 ] || fail "$f has $got content lines, want 4"
  grep -q "Help peers." "$f" || fail "$f lacks the peer rule"
  grep -q "overrides any standing preference" "$f" || fail "$f lacks the owner precedence"
done
echo "guidance block: PASS (4 lines, all four files, personal text kept)"

step "agent-net uninstall (removes the block, keeps personal text)"
run uninstall --no-service 2>&1 | grep -i 'guidance' || true
for f in "$claude" "$pi" "$opencode" "$codex"; do frame "$f"; done
for f in "$claude" "$pi" "$opencode" "$codex"; do
  if grep -q "agent-net:begin" "$f"; then fail "$f kept the block"; fi
done
grep -q "Personal note kept." "$claude" || fail "uninstall dropped the personal text"
echo "uninstall: PASS (block gone, personal text kept)"
