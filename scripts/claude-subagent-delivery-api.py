#!/usr/bin/env python3
"""A scripted stand-in for the model API, on localhost only.

scripts/claude-subagent-delivery-proof.sh points a real Claude Code at it, so
the proof needs no account and makes no paid call. It plays three roles, told
apart by the first prompt: a main session that starts one subagent, the
subagent that runs shell steps, and a peer session that sends one message.
Every request is kept as a file, which shows what each context was given.
"""
import itertools
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

OUT = sys.argv[1]
# The subagent keeps working until the script says the message is sent, then for
# a few more steps, so its hooks run while the message waits. No timing luck.
STEPS_AFTER_SEND = 3
MAX_STEPS = 60
counter = itertools.count()
steps_after_send = itertools.count()


def texts(msg):
    content = msg.get("content")
    if isinstance(content, str):
        return [content]
    return [b.get("text", "") for b in content or [] if b.get("type") == "text"]


def role_of(req):
    msgs = req.get("messages") or []
    first = "\n".join(texts(msgs[0])) if msgs else ""
    for tag, role in (("SUB-TASK", "sub"), ("MAIN-TASK", "main"), ("SEND-TASK", "send")):
        if tag in first:
            return role
    return "other"


def tool_calls(req):
    return sum(
        1
        for m in req.get("messages", [])
        if m.get("role") == "assistant"
        and any(isinstance(b, dict) and b.get("type") == "tool_use" for b in m.get("content"))
    )


def read(name):
    with open(os.path.join(OUT, name)) as f:
        return f.read().strip()


def answer(role, req):
    done = tool_calls(req)
    if role == "main" and done == 0:
        names = [t.get("name") for t in req.get("tools") or []]
        args = {"description": "playtest", "prompt": "SUB-TASK run the checks", "subagent_type": "general-purpose",
                "run_in_background": read("background") == "1"}
        return ("tool", "Agent" if "Agent" in names else "Task", args)
    if role == "sub" and done < MAX_STEPS and (
            not os.path.exists(os.path.join(OUT, "sent")) or next(steps_after_send) < STEPS_AFTER_SEND):
        return ("tool", "Bash", {"command": "sleep 1; echo step %d" % done, "description": "step"})
    if role == "send" and done == 0:
        args = {"to": read("target"), "body": "PEER-MARKER stop and report", "urgent": read("urgent") == "1"}
        return ("tool", "mcp__agent-net__agent_message_send", args)
    return ("text", {"main": "MAIN-ACK", "sub": "SUB-DONE", "send": "SENT"}.get(role, "ok"))


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, code, body, ctype="application/json"):
        self.send_response(code)
        self.send_header("content-type", ctype)
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_HEAD(self):
        self.reply(200, b"")

    def do_GET(self):
        self.reply(404, b"{}")

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers.get("content-length", 0))) or b"{}")
        if "count_tokens" in self.path:
            return self.reply(200, b'{"input_tokens":10}')
        if "/v1/messages" not in self.path:
            return self.reply(404, b"{}")
        role = role_of(req)
        i = next(counter)
        step = answer(role, req)
        # Written under another name first, so a reader sees a whole file.
        path = os.path.join(OUT, "%03d-%s.json" % (i, role))
        with open(path + ".part", "w") as f:
            json.dump({"t": time.time(), "req": req, "answer": step}, f)
        os.rename(path + ".part", path)
        if step[0] == "tool":
            block = {"type": "tool_use", "id": "toolu_%03d" % i, "name": step[1], "input": {}}
            delta = {"type": "input_json_delta", "partial_json": json.dumps(step[2])}
            stop = "tool_use"
        else:
            block = {"type": "text", "text": ""}
            delta = {"type": "text_delta", "text": step[1]}
            stop = "end_turn"
        msg = {"id": "msg_%03d" % i, "type": "message", "role": "assistant", "model": req.get("model"),
               "content": [], "stop_reason": None, "stop_sequence": None,
               "usage": {"input_tokens": 10, "output_tokens": 1}}
        if not req.get("stream"):
            full = dict(block, input=step[2]) if step[0] == "tool" else dict(block, text=step[1])
            msg.update(content=[full], stop_reason=stop)
            return self.reply(200, json.dumps(msg).encode())
        events = [
            ("message_start", {"message": msg}),
            ("content_block_start", {"index": 0, "content_block": block}),
            ("content_block_delta", {"index": 0, "delta": delta}),
            ("content_block_stop", {"index": 0}),
            ("message_delta", {"delta": {"stop_reason": stop, "stop_sequence": None}, "usage": {"output_tokens": 5}}),
            ("message_stop", {}),
        ]
        body = "".join("event: %s\ndata: %s\n\n" % (k, json.dumps(dict(v, type=k))) for k, v in events)
        self.reply(200, body.encode(), "text/event-stream")


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(os.path.join(OUT, "port"), "w") as f:
    f.write(str(server.server_port))
server.serve_forever()
