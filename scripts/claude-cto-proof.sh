#!/usr/bin/env bash
# Scenario on the real Claude Code: the CTO as an ordinary background session
# (decision 0227). It starts, its cto-mcp channel passes the peer check, an
# owner message shows in its timeline, a daemon restart adopts it, and a stop
# ends it.
#
#   scripts/claude-cto-proof.sh
#
# Everything is throwaway: its own gateway, daemon, HOME, Claude config folder
# and a fake model API on localhost, so no model is paid for and no real session
# is touched. It cannot run inside a sandbox that blocks /tmp/cc-daemon-<uid>,
# where Claude Code keeps the socket of its background service. Run it from a
# plain shell: the daemon refuses an owner call from under a Codex or OpenCode
# server.
set -euo pipefail

here=$(cd "$(dirname "$0")/.." && pwd)
real=$(command -v claude)
python=$(command -v python3)
T=$(cd "$(mktemp -d /tmp/anet-cto.XXXXXX)" && pwd -P)
pids=()
daemon_pid=
cleanup() {
  # A failed run may leave the CTO's job. Claude's on-demand service exits by
  # itself once no job is left.
  local left
  left=$(field jobId 2>/dev/null) && "$T/bin/claude" stop "$left" >/dev/null 2>&1 || true
  [ -x "$T/bin/claude" ] && "$T/bin/claude" daemon stop >/dev/null 2>&1 || true
  for p in "${pids[@]:-}" "$daemon_pid"; do [ -n "$p" ] && kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$T"
}
trap cleanup EXIT
mkdir -p "$T/bin" "$T/home/.claude" "$T/tmp"
: >"$T/tools.log"
: >"$T/daemon.log"
: >"$T/gateway.log"

step="setup"
# fail WHY: name the step that failed, show the logs and stop.
fail() {
  echo "FAIL  $step: $1"
  echo "--- daemon log"; tail -40 "$T/daemon.log"
  echo "--- gateway log"; tail -20 "$T/gateway.log"
  echo "--- tool calls seen by the fake model"; cat "$T/tools.log"
  exit 1
}
pass() { echo "PASS  $step${1:+: $1}"; }
# waitfor WHAT COMMAND...: run the command until it succeeds.
waitfor() {
  local what=$1
  shift
  for _ in $(seq 600); do "$@" >/dev/null 2>&1 && return 0; sleep 0.2; done
  fail "timed out waiting for $what"
}

# The fake model says "ready". A message that holds PROOF-TOOL-<n> makes it call
# one read tool of the CTO's MCP server, so the call goes through cto-mcp and the
# daemon's peer check. It writes each tool result to tools.log and then says
# "proof answer <n>".
cat >"$T/api.py" <<'EOF'
import itertools, json, http.server, re, socketserver, sys
LOG = sys.argv[1]
TOOL = "mcp__agent-net-cto__agent_sessions_find"
calls = itertools.count()

def note(line):
    with open(LOG, "a") as f:
        f.write(line + "\n")

def blocks(content):
    return [{"type": "text", "text": content}] if isinstance(content, str) else (content or [])

def answer(req):
    users = [m for m in req.get("messages", []) if m.get("role") == "user"]
    last = blocks(users[-1].get("content")) if users else []
    for b in last:
        use = b.get("tool_use_id", "")
        if b.get("type") == "tool_result" and use.startswith("toolu_proof_"):
            n = use.split("_")[2]
            out = " ".join(x.get("text", "") for x in blocks(b.get("content"))).replace("\n", " ")
            note("%s %s %s" % (n, "error" if b.get("is_error") else "ok", out[:300]))
            return {"type": "text", "text": "proof answer " + n}
    marks = re.findall(r"PROOF-TOOL-(\d+)", " ".join(b.get("text", "") for b in last))
    names = [t.get("name", "") for t in req.get("tools", [])]
    if marks and names:
        if TOOL in names:
            return {"type": "tool_use", "id": "toolu_proof_%s_%d" % (marks[-1], next(calls)), "name": TOOL, "input": {}}
        note("%s notool %s" % (marks[-1], " ".join(n for n in names if n.startswith("mcp__")) or "(no MCP tool)"))
    return {"type": "text", "text": "ready"}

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
        msg = {"id": "msg_%d" % next(calls), "type": "message", "role": "assistant", "model": req.get("model", "x"),
               "content": [], "stop_reason": None, "stop_sequence": None, "usage": usage}
        block = answer(req)
        stop = "tool_use" if block["type"] == "tool_use" else "end_turn"
        if not req.get("stream"):
            msg.update(content=[block], stop_reason=stop)
            return self.send("application/json", json.dumps(msg).encode())
        if stop == "tool_use":
            start, delta = dict(block, input={}), {"type": "input_json_delta", "partial_json": "{}"}
        else:
            start, delta = {"type": "text", "text": ""}, {"type": "text_delta", "text": block["text"]}
        events = [("message_start", {"message": msg}),
                  ("content_block_start", {"index": 0, "content_block": start}),
                  ("content_block_delta", {"index": 0, "delta": delta}),
                  ("content_block_stop", {"index": 0}),
                  ("message_delta", {"delta": {"stop_reason": stop, "stop_sequence": None}, "usage": usage}),
                  ("message_stop", {})]
        self.send("text/event-stream", "".join(
            "event: %s\ndata: %s\n\n" % (name, json.dumps(dict(data, type=name))) for name, data in events).encode())

socketserver.ThreadingTCPServer.daemon_threads = True
s = socketserver.ThreadingTCPServer(("127.0.0.1", 0), H)
print(s.server_address[1], flush=True)
s.serve_forever()
EOF
"$python" -I "$T/api.py" "$T/tools.log" >"$T/api.port" &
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
printf '{"hasCompletedOnboarding":true,"customApiKeyResponses":{"approved":["sk-ant-fake-000","ant-fake-000"]}}' \
  >"$T/home/.claude/.claude.json"
# The throwaway user's own settings: the proof's tool needs no permission
# question, and every MCP tool is in the model request from the start.
printf '{"permissions":{"allow":["mcp__agent-net-cto__agent_sessions_find"]},"env":{"ENABLE_TOOL_SEARCH":"false"}}' \
  >"$T/home/.claude/settings.json"

echo "== build"
(cd "$here" && go build -o "$T/bin/agent-net" ./cmd/agent-net)
echo "commit $(git -C "$here" rev-parse --short HEAD), $("$T/bin/claude" --version)"

# Nothing of the real setup is in the environment. A background job starts from
# the array and not from a function, so that $! is agent-net itself and the
# cleanup stops it.
clean=(env -i HOME="$T/home" PATH="$T/bin:/usr/bin:/bin" TMPDIR="$T/tmp" CLAUDE_CONFIG_DIR="$T/home/.claude"
  AGENT_NET_CONFIG_DIR="$T/cfg" AGENT_NET_STATE_DIR="$T/state" AGENT_NET_SOCKET="$T/d.sock"
  AGENT_NET_GATEWAY_DATA="$T/gw" AGENT_NET_CLAUDE_SESSIONS_DIR="$T/home/.claude/sessions"
  "$T/bin/agent-net")
an() { "${clean[@]}" "$@"; }
port=$("$python" -I -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
"${clean[@]}" gateway --listen "127.0.0.1:$port" --apps-listen 127.0.0.1:0 --data "$T/gw" >"$T/gateway.log" 2>&1 &
pids+=($!)
waitfor "the gateway" grep -q listening "$T/gateway.log"
an join "$(an enroll --data "$T/gw" --host 127.0.0.1 --port "$port" 2>/dev/null)" >/dev/null

connected() { an status | grep -q '(connected)'; }
start_daemon() {
  "${clean[@]}" daemon --no-auto-upgrade >>"$T/daemon.log" 2>&1 &
  daemon_pid=$!
  waitfor "the daemon" connected
}
start_daemon

# call METHOD JSON: one owner request on the daemon's local socket, as the
# owner's own command line makes it.
cat >"$T/call.py" <<'EOF'
import json, socket, sys
s = socket.socket(socket.AF_UNIX)
s.settimeout(150)
s.connect(sys.argv[1])
f = s.makefile("rwb")

def call(i, method, params):
    f.write((json.dumps({"id": i, "method": method, "params": params}) + "\n").encode())
    f.flush()
    for line in f:
        m = json.loads(line)
        if m.get("id") == i:
            if m.get("error"):
                sys.exit("%s: %s" % (method, m["error"]))
            return m.get("result")
    sys.exit("%s: the daemon closed the connection" % method)

call("1", "hello", {"client": "cli", "protocol": 1})
print(json.dumps(call("2", sys.argv[2], json.loads(sys.argv[3]))))
EOF
call() { "$python" -I "$T/call.py" "$T/d.sock" "$1" "$2"; }

# field KEY: a value from the Claude session file of the CTO's job.
field() {
  "$python" -I -c '
import glob, json, sys
for path in glob.glob(sys.argv[1] + "/*.json"):
    s = json.load(open(path))
    if s.get("name") == "agent-net-cto": print(s[sys.argv[2]]); sys.exit(0)
sys.exit(1)' "$T/home/.claude/sessions" "$1"
}

# tool_call N: send the owner message that makes the CTO call its tool, and
# succeed when the call did. The MCP server may still be connecting, so a turn
# without the tool is sent again.
tool_call() {
  local n=$1 result
  for _ in 1 2 3; do
    call cto_send "{\"text\":\"PROOF-TOOL-$n: list the sessions\"}" >/dev/null || fail "the message was not delivered"
    waitfor "the CTO to answer message $n" grep -q "^$n " "$T/tools.log"
    result=$(grep "^$n " "$T/tools.log" | tail -1)
    case "$result" in
      "$n ok "*) return 0 ;;
      "$n error "*) fail "the CTO tool was refused: $result" ;;
    esac
    : >"$T/tools.log"
    sleep 2
  done
  fail "the CTO never had its tool: $result"
}

# timeline N: the CTO timeline shows the owner message N and the answer to it.
timeline() {
  call session_text '{"session_id":"CTO","limit":200}' >"$T/page.json" || return 1
  "$python" -I -c '
import json, sys
page, n = json.load(open(sys.argv[1])), sys.argv[2]
asked = any(e["role"] == "user" and "PROOF-TOOL-" + n in e["text"] for e in page["entries"] or [])
answered = any(e["role"] == "assistant" and "proof answer " + n in e["text"] for e in page["entries"] or [])
sys.exit(0 if asked and answered else 1)' "$T/page.json" "$1"
}

step="1. start the Claude CTO"
an cto harness claude >/dev/null
started=
for _ in 1 2 3 4 5; do
  if call cto_enter null >/dev/null 2>"$T/enter.err"; then started=yes; break; fi
  sleep 2
done
[ -n "$started" ] || fail "$(cat "$T/enter.err")"
waitfor "the CTO session file" field sessionId
[ "$(field kind)" = bg ] || fail "the CTO is not a background session: $(field kind)"
grep -q "cto.start harness=claude mode=started" "$T/daemon.log" || fail "no cto.start mode=started in the daemon log"
job=$(field jobId)
pid=$(field pid)
pass "job $job, pid $pid, procStart '$(field procStart 2>/dev/null || echo none)'"

step="2. cto-mcp passes the peer check"
tool_call 1
pass "a CTO tool call succeeded"

step="3. the owner message is in the CTO timeline"
waitfor "message 1 and its answer in the timeline" timeline 1
pass

step="4. a daemon restart adopts the CTO"
adoptions() { grep -c "cto.start harness=claude mode=adopted" "$T/daemon.log" || true; }
before=$(adoptions)
adopted() { [ "$(adoptions)" -gt "$before" ]; }
kill "$daemon_pid"
wait "$daemon_pid" 2>/dev/null || true
kill -0 "$pid" 2>/dev/null || fail "the daemon stop ended the CTO job"
start_daemon
waitfor "cto.start harness=claude mode=adopted" adopted
[ "$(field pid)" = "$pid" ] || fail "another process: pid $pid -> $(field pid)"
tool_call 2
waitfor "message 2 and its answer in the timeline" timeline 2
pass "same job, and its tool and timeline work"

step="5. stop the CTO"
id=$("$python" -I -c 'import json,sys; print(json.load(open(sys.argv[1]))["session_id"])' "$T/page.json")
call session_stop "{\"session_id\":\"$id\"}" >/dev/null || fail "session_stop was refused"
gone() { ! kill -0 "$pid" 2>/dev/null; }
waitfor "process $pid to end" gone
grep -q "cto.stop harness=claude reason=owner_stop" "$T/daemon.log" || fail "no cto.stop reason=owner_stop in the daemon log"
pass "process $pid is gone"

echo
grep -E "cto\.(start|stop|crash|wake)" "$T/daemon.log"
