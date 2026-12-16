#!/usr/bin/env bash
# Which context of a Claude Code session gets a peer message that arrives while
# a subagent runs? It uses the real Claude Code, a real gateway and daemon in
# temp dirs, and a scripted model API on localhost. It touches no real setup and
# makes no paid call.
#
#   scripts/claude-subagent-delivery-proof.sh <scenario> [agent-net binary]
#
# Scenarios, each on its own throwaway setup:
#   urgent-background  an urgent message while a background subagent runs
#   urgent-foreground  an urgent message while the turn waits for a subagent
#   normal-background  a message that is not urgent, background subagent
#   inbox-foreground   a frame written straight to Claude Code's inbox socket
#                      while a subagent runs, to see what Claude Code does itself
#
# It fails when the subagent gets the message, when the main context does not,
# or when an idle main context gets it only after its background subagent ends.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
claude=$(command -v claude)
urgent=1 background=1
case ${1:-} in
urgent-background) ;;
urgent-foreground) background=0 ;;
normal-background) urgent=0 ;;
inbox-foreground) background=0 ;;
*) sed -n '2,/^set /p' "$0" >&2; exit 2 ;;
esac
scenario=$1
tmp=$(mktemp -d "${TMPDIR:-/tmp}/an-sub.XXXXXX")
pids=()
cleanup() { kill "${pids[@]}" 2>/dev/null || true; wait 2>/dev/null || true; [ -n "${KEEP:-}" ] || rm -rf "$tmp"; }
trap cleanup EXIT
mkdir -p "$tmp"/{cfg,state,claude,home,gw,api,work,cc}
bin=${2:-}
if [ -z "$bin" ]; then
  bin=$tmp/agent-net
  (cd "$here/.." && go build -o "$bin" ./cmd/agent-net)
fi

# env -i: nothing of a Claude Code or agent-net session around this script may
# reach the programs under test.
clean=(env -i HOME="$tmp/home" PATH="$(dirname "$claude"):/usr/bin:/bin" LANG=C TERM=dumb
  AGENT_NET_CONFIG_DIR="$tmp/cfg" AGENT_NET_STATE_DIR="$tmp/state" AGENT_NET_SOCKET="$tmp/d.sock"
  AGENT_NET_CLAUDE_SESSIONS_DIR="$tmp/claude/sessions" AGENT_NET_GATEWAY_DATA="$tmp/gw" AGENT_NET_NO_AUTO_UPGRADE=1
  CLAUDE_CONFIG_DIR="$tmp/claude" CLAUDE_CODE_TMPDIR="$tmp/cc" TMPDIR="$tmp/cc")

wait_for() { # wait_for <seconds> <what> <command...>
  local n=$(($1 * 10)) what=$2
  shift 2
  for _ in $(seq "$n"); do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; done
  echo "timed out: $what" >&2
  tail -n 20 "$tmp"/*.log "$tmp"/*.err >&2 || true
  return 1
}

"${clean[@]}" python3 -I "$here/claude-subagent-delivery-api.py" "$tmp/api" 2>"$tmp/api.log" &
pids+=($!)
wait_for 10 "model API" test -s "$tmp/api/port"
echo "$background" >"$tmp/api/background"
echo "$urgent" >"$tmp/api/urgent"
freeport() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }
port=$(freeport)
aport=$(freeport)
"${clean[@]}" "$bin" gateway --listen "127.0.0.1:$port" --apps-listen "127.0.0.1:$aport" --data "$tmp/gw" --san 127.0.0.1 >"$tmp/gateway.log" 2>&1 &
pids+=($!)
wait_for 10 "gateway" test -s "$tmp/gw/ca.pem"
line=$("${clean[@]}" "$bin" enroll --data "$tmp/gw" --host 127.0.0.1 --port "$port" 2>/dev/null)
"${clean[@]}" "$bin" join --config-dir "$tmp/cfg" "$line" >"$tmp/join.log" 2>&1
"${clean[@]}" "$bin" daemon >"$tmp/daemon.log" 2>&1 &
pids+=($!)
wait_for 10 "daemon" test -S "$tmp/d.sock"

# The hook setup writes (internal/setup/urgenthook.go), and the MCP server the
# peer session sends with.
python3 - "$tmp" "$bin" <<'EOF'
import json, sys
tmp, bin = sys.argv[1:3]
command = 'set -- "${AGENT_NET_STATE_DIR}"/urgent/*; [ -e "$1" ] || exit 0; exec ' + bin + " urgent-hook"
hooks = [{"hooks": [{"type": "command", "command": command, "timeout": 3}]},
         # Keeps each hook input, to show what Claude Code passes to a hook.
         {"hooks": [{"type": "command", "command": "{ cat; echo; } >>" + tmp + "/hooks.jsonl"}]}]
json.dump({"hooks": {"PostToolUse": hooks, "PostToolUseFailure": hooks}}, open(tmp + "/claude/settings.json", "w"))
env = {k: tmp + v for k, v in (("AGENT_NET_SOCKET", "/d.sock"), ("AGENT_NET_STATE_DIR", "/state"), ("AGENT_NET_CONFIG_DIR", "/cfg"))}
env["AGENT_NET_NO_AUTO_UPGRADE"] = "1"
json.dump({"mcpServers": {"agent-net": {"command": bin, "args": ["mcp"], "env": env}}}, open(tmp + "/mcp.json", "w"))
EOF
claude_cmd=("${clean[@]}" ANTHROPIC_BASE_URL="http://127.0.0.1:$(cat "$tmp/api/port")" ANTHROPIC_API_KEY=local-fake
  CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1
  "$claude" -p --input-format stream-json --output-format stream-json --verbose)
say() { printf '{"type":"user","message":{"role":"user","content":"%s"}}\n' "$1"; }

cd "$tmp/work"
printf 'scenario: %s\n' "$scenario"
printf 'build: %s\n' "$(git -C "$here" rev-parse --short HEAD)"
printf 'claude: %s\n' "$("${clean[@]}" "$claude" --version)"

# The target's input stays open, so it lives on after its turn like a session
# at a terminal.
mkfifo "$tmp/in"
"${claude_cmd[@]}" --allowedTools "Bash Agent Task" <"$tmp/in" >"$tmp/target.out" 2>"$tmp/target.err" &
target_pid=$!
pids+=("$target_pid")
exec 7>"$tmp/in"
say "MAIN-TASK start the playtest" >&7
# Functions, so the file names are matched at each try and not once.
sub_started() { ls "$tmp"/api/*-sub.json; }
sub_done() { grep -q '"SUB-DONE"' "$tmp"/api/*-sub.json; }
main_got_it() { grep -l PEER-MARKER "$tmp"/api/*-main.json; }
wait_for 30 "the subagent to start" sub_started

# What Claude Code says about the session, as agent-net reads it.
sleep 1.5
status=$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1])).get("status"))' "$tmp/claude/sessions/$target_pid.json" 2>/dev/null || echo "no session file")
printf 'status while the subagent runs: %s\n' "$status"

if [ "$scenario" = inbox-foreground ]; then
  python3 - "$tmp/claude/sessions/$target_pid.json" <<'EOF'
import json, socket, sys
path = json.load(open(sys.argv[1]))["messagingSocketPath"]
content = '<cross-session-message from-name="peer" from-mode="prompting">\nPEER-MARKER stop and report\n</cross-session-message>'
frame = {"type": "user", "msgV": 1, "msg_id": "m_proof", "priority": "next", "message": {"role": "user", "content": content}}
s = socket.socket(socket.AF_UNIX)
s.connect(path)
s.sendall((json.dumps(frame) + "\n").encode())
s.close()
EOF
else
  target_id() {
    "${clean[@]}" "$bin" list -json 2>/dev/null | python3 -c '
import json, sys
def walk(v):
    if isinstance(v, dict):
        if str(v.get("session_id", "")).startswith("s_"):
            print(v["session_id"])
        for x in v.values():
            walk(x)
    elif isinstance(v, list):
        for x in v:
            walk(x)
walk(json.load(sys.stdin))' | head -n 1 | grep . >"$tmp/api/target"
  }
  wait_for 10 "the target in the directory" target_id
  say "SEND-TASK tell the other session" | "${claude_cmd[@]}" --strict-mcp-config --mcp-config "$tmp/mcp.json" \
    --allowedTools "mcp__agent-net__agent_message_send" >"$tmp/send.out" 2>"$tmp/send.err"
fi
touch "$tmp/api/sent"

# Let the subagent finish and the main session take its turn after it, then give
# a message held for the busy session time to arrive.
wait_for 60 "the subagent to finish" sub_done
wait_for 20 "the message in the main context" main_got_it >/dev/null 2>&1 || true

if [ "$scenario" != inbox-foreground ]; then
  echo "message state:"
  "${clean[@]}" "$bin" messages 2>/dev/null | grep PEER-MARKER | head -n 3 || true
  python3 - "$tmp/hooks.jsonl" <<'EOF'
import json, sys
seen = {}
for line in open(sys.argv[1]):
    if line.strip():
        h = json.loads(line)
        if h["tool_name"].startswith("mcp__agent-net__"):  # the sending session
            continue
        inside = "inside the subagent" if h.get("agent_id") else "main conversation"
        seen.setdefault((inside, h["tool_name"], "agent_id" in h, h.get("agent_type")), 0)
for inside, tool, has_id, kind in seen:
    print("hook input, %s after %s: agent_id %s, agent_type %s" % (inside, tool, "set" if has_id else "absent", kind or "absent"))
EOF
fi

python3 - "$tmp/api" "$scenario" <<'EOF'
import glob, json, sys
api, scenario = sys.argv[1:3]
first, done, start = {}, None, None
for path in sorted(glob.glob(api + "/*-*.json")):
    role = path.rsplit("-", 1)[1][:-5]
    record = json.load(open(path))
    start = start or record["t"]
    if role == "sub" and "SUB-DONE" in record["answer"]:
        done = record["t"]
    if role in ("main", "sub") and "PEER-MARKER" in json.dumps(record["req"]["messages"]):
        first.setdefault(role, record["t"])
if done:
    print("subagent finished at %.1fs" % (done - start))
for role, name in (("sub", "subagent"), ("main", "main")):
    print("%s context: %s" % (name, "got the message at %.1fs" % (first[role] - start) if role in first else "did not get it"))
failed = []
if "sub" in first:
    failed.append("the subagent got the message")
if "main" not in first:
    failed.append("the main context never got it")
elif scenario.endswith("background") and scenario.startswith("urgent") and done and first["main"] >= done:
    failed.append("the idle main context waited for its background subagent to end")
print("result: " + ("FAIL: " + "; ".join(failed) if failed else "PASS"))
sys.exit(1 if failed else 0)
EOF
