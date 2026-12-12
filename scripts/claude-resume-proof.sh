#!/usr/bin/env bash
# Scenario on the real Claude Code: a background session whose process is killed
# while its lead is online comes back on the same conversation.
#
#   scripts/claude-resume-proof.sh
#
# Everything is throwaway: its own gateway, daemon, HOME, Claude config folder
# and a fake model API on localhost, so no model is paid for and no real session
# is touched. It cannot run inside a sandbox that blocks /tmp/cc-daemon-<uid>,
# where Claude Code keeps the socket of its background service.
set -euo pipefail

here=$(cd "$(dirname "$0")/.." && pwd)
real=$(command -v claude)
python=$(command -v python3)
T=$(cd "$(mktemp -d /tmp/anet-resume.XXXXXX)" && pwd -P)
# agent-net gives a session in a temp folder no project, so it would have no
# lead. A folder inside this checkout belongs to this repository.
proj=$here/.claude-resume-proof
pids=()
cleanup() {
  [ -x "$T/bin/claude" ] && "$T/bin/claude" daemon stop --any >/dev/null 2>&1 || true
  for p in "${pids[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$T" "$proj"
}
trap cleanup EXIT
mkdir -p "$T/bin" "$T/home/.claude" "$T/tmp" "$proj"

# waitfor WHAT COMMAND...: run the command until it succeeds.
waitfor() {
  local what=$1
  shift
  for _ in $(seq 600); do "$@" >/dev/null 2>&1 && return 0; sleep 0.2; done
  echo "FAIL  timed out waiting for $what"
  echo "--- daemon log"; tail -40 "$T/daemon.log"
  echo "--- gateway log"; tail -20 "$T/gateway.log"
  exit 1
}

cat >"$T/api.py" <<'EOF'
import json, http.server, socketserver
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def send(self, kind, body):
        self.send_response(200); self.send_header("content-type", kind); self.end_headers(); self.wfile.write(body)
    def do_GET(self): self.send("application/json", b"{}")
    do_HEAD = do_GET
    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers.get("content-length", 0))) or b"{}")
        if "count_tokens" in self.path: return self.send("application/json", b'{"input_tokens":10}')
        usage = {"input_tokens": 1, "output_tokens": 1}
        msg = {"id": "msg_1", "type": "message", "role": "assistant", "model": req.get("model", "x"),
               "content": [], "stop_reason": None, "stop_sequence": None, "usage": usage}
        text = {"type": "text", "text": "ready"}
        if not req.get("stream"):
            msg.update(content=[text], stop_reason="end_turn")
            return self.send("application/json", json.dumps(msg).encode())
        events = [("message_start", {"message": msg}),
                  ("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}}),
                  ("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": "ready"}}),
                  ("content_block_stop", {"index": 0}),
                  ("message_delta", {"delta": {"stop_reason": "end_turn", "stop_sequence": None}, "usage": usage}),
                  ("message_stop", {})]
        self.send("text/event-stream", "".join(
            "event: %s\ndata: %s\n\n" % (name, json.dumps(dict(data, type=name))) for name, data in events).encode())
socketserver.ThreadingTCPServer.daemon_threads = True
s = socketserver.ThreadingTCPServer(("127.0.0.1", 0), H)
print(s.server_address[1], flush=True)
s.serve_forever()
EOF
"$python" -I "$T/api.py" >"$T/api.port" &
pids+=($!)
waitfor "the fake model API" test -s "$T/api.port"
api=$(cat "$T/api.port")

# The daemon finds this as `claude`; it never updates the real install.
cat >"$T/bin/claude" <<EOF
#!/bin/sh
case "\$1" in update|upgrade|install) exit 0 ;; esac
exec env HOME="$T/home" CLAUDE_CONFIG_DIR="$T/home/.claude" ANTHROPIC_BASE_URL=http://127.0.0.1:$api \\
  ANTHROPIC_API_KEY=sk-ant-fake-000 DISABLE_AUTOUPDATER=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 "$real" "\$@"
EOF
chmod +x "$T/bin/claude"
printf '{"hasCompletedOnboarding":true,"projects":{"%s":{"hasTrustDialogAccepted":true}},"customApiKeyResponses":{"approved":["sk-ant-fake-000","ant-fake-000"]}}' \
  "$(cd "$proj" && pwd -P)" >"$T/home/.claude/.claude.json"

echo "== build"
(cd "$here" && go build -o "$T/bin/agent-net" ./cmd/agent-net)
echo "commit $(git -C "$here" rev-parse --short HEAD), $("$T/bin/claude" --version)"

# Nothing of the real setup is in the environment. A background job starts from
# the array and not from a function, so that $! is agent-net itself and the
# cleanup stops it.
clean=(env -i HOME="$T/home" PATH="$T/bin:/usr/bin:/bin" TMPDIR="$T/tmp"
  AGENT_NET_CONFIG_DIR="$T/cfg" AGENT_NET_STATE_DIR="$T/state" AGENT_NET_SOCKET="$T/d.sock"
  AGENT_NET_GATEWAY_DATA="$T/gw" AGENT_NET_CLAUDE_SESSIONS_DIR="$T/home/.claude/sessions"
  "$T/bin/agent-net")
an() { "${clean[@]}" "$@"; }
port=$("$python" -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
"${clean[@]}" gateway --listen "127.0.0.1:$port" --apps-listen 127.0.0.1:0 --data "$T/gw" >"$T/gateway.log" 2>&1 &
pids+=($!)
waitfor "the gateway" grep -q listening "$T/gateway.log"
an join "$(an enroll --data "$T/gw" --host 127.0.0.1 --port "$port" 2>/dev/null)" >/dev/null
"${clean[@]}" daemon --no-auto-upgrade >"$T/daemon.log" 2>&1 &
pids+=($!)
waitfor "the daemon" an status

# field NAME KEY: a value from the Claude session file of the job NAME.
field() {
  "$python" -I -c '
import glob, json, sys
for path in glob.glob(sys.argv[1] + "/*.json"):
    s = json.load(open(path))
    if s.get("name") == sys.argv[2]: print(s[sys.argv[3]]); sys.exit(0)
sys.exit(1)' "$T/home/.claude/sessions" "$1" "$2"
}
# online NATIVE: agent-net lists the conversation as online.
online() {
  an list --json | "$python" -I -c '
import json, sys
sys.exit(0 if any(a.get("native_id") == sys.argv[1] for a in json.load(sys.stdin)["agents"]) else 1)' "$1"
}

start() { (cd "$proj" && "$T/bin/claude" --bg --name "$1" -- "say ready"); }

echo "== start a lead and a member"
start lead
waitfor "the lead session file" field lead sessionId
waitfor "the lead online" online "$(field lead sessionId)"
start member
waitfor "the member session file" field member sessionId
native=$(field member sessionId)
pid=$(field member pid)
waitfor "the member online" online "$native"
an list --wide

echo "== kill the member's process $pid (conversation $native)"
kill "$pid"
waitfor "agent-net to see the loss" grep -q "claude.session.gone.*$native" "$T/daemon.log"
# A new process: either agent-net resumed it, or Claude restarted it itself.
back() { online "$native" && [ "$(field member pid)" != "$pid" ]; }
waitfor "the member to come back" back
echo "PASS  conversation $native is online again, pid $pid -> $(field member pid)"
an list --wide
grep -E "claude.session.gone|session wake" "$T/daemon.log"
