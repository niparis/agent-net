#!/usr/bin/env python3
"""Times a gateway call while a CPU- and disk-heavy child runs next to the gateway.

Three states, taken in turns so that other load on the machine falls on all of
them: no child, a child at nice 5 (how workers ran before decision 0208), and
the same child under `agent-net test-run` (lowest priority).

Everything is throwaway: a build, a gateway and one daemon in a temp folder.
The real agent-net is not touched. A gateway here is not a service, so the
settings of the service files are not measured. The user's systemd is hidden
from the rig, so on Linux the slice is not measured either: nice and the I/O
class are.

    scripts/priority-latency.py [--rounds 3] [--calls 30] [--procs CORES]
"""
import argparse, json, os, shutil, signal, socket, statistics, subprocess, sys, tempfile, time

p = argparse.ArgumentParser()
p.add_argument("--rounds", type=int, default=3)
p.add_argument("--calls", type=int, default=30)
p.add_argument("--procs", type=int, default=os.cpu_count())
a = p.parse_args()

repo = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
tmp = tempfile.mkdtemp(prefix="anp.")
binary = os.path.join(tmp, "agent-net")
env = dict(os.environ, HOME=tmp, AGENT_NET_NO_SERVICE="1",
           AGENT_NET_CONFIG_DIR=f"{tmp}/cfg", AGENT_NET_STATE_DIR=f"{tmp}/state",
           AGENT_NET_SOCKET=f"{tmp}/d.sock", AGENT_NET_GATEWAY_DATA=f"{tmp}/gw",
           AGENT_NET_CLAUDE_SESSIONS_DIR=f"{tmp}/empty")
env.pop("DBUS_SESSION_BUS_ADDRESS", None)
env["XDG_RUNTIME_DIR"] = tmp
services = []
failed = keep = False


def wait_for(what, ok, limit=60):
    deadline = time.monotonic() + limit
    while not ok():
        if time.monotonic() > deadline:
            global keep
            keep = True
            said = open(f"{tmp}/test-run.log").read()[-500:] if os.path.exists(f"{tmp}/test-run.log") else ""
            raise SystemExit(f"timed out waiting for {what}; logs are in {tmp}\n{said}")
        time.sleep(0.1)


def agent_net(*args, **kw):
    return subprocess.run([binary, *args], env=env, capture_output=True, text=True, check=True, **kw).stdout


def serve(name, *args):
    log = open(f"{tmp}/{name}.log", "w")
    services.append(subprocess.Popen([binary, *args], env=env, stdout=log, stderr=log))


def call_ms():
    start = time.monotonic()
    agent_net("nodes", timeout=120)
    return (time.monotonic() - start) * 1000


# The child: CPU spinners and one disk writer. After a second, when test-run
# has lowered it, it reports its own priority.
child_script = (
    f"cd {tmp}; i=0; while [ $i -lt {a.procs} ]; do yes >/dev/null & i=$((i+1)); done; "
    "while :; do dd if=/dev/zero of=disk bs=1048576 count=256 2>/dev/null; sync; done & "
    "sleep 1; python3 -c 'import os;print(os.getpriority(os.PRIO_PROCESS,0))' > nice.tmp; mv nice.tmp ready; wait")


def measure(state):
    ready = f"{tmp}/ready"
    child = None
    if os.path.exists(ready):
        os.remove(ready)
    if state == "nice 5 child":
        child = subprocess.Popen(["nice", "-n", "5", "sh", "-c", child_script], env=env, start_new_session=True)
    elif state == "test-run child":
        child = subprocess.Popen([binary, "test-run", "--timeout", "10m", "--", "sh", "-c", child_script],
                                 env=env, stdout=subprocess.DEVNULL, stderr=open(f"{tmp}/test-run.log", "a"))
    nice = "-"
    try:
        if child:
            wait_for(f"the {state}", lambda: os.path.exists(ready), 120)
            nice = open(ready).read().strip()
        return nice, [call_ms() for _ in range(a.calls)]
    finally:
        if child:
            if state == "nice 5 child":
                os.killpg(child.pid, signal.SIGKILL)
            else:
                child.send_signal(signal.SIGTERM)  # test-run kills its group
            child.wait(timeout=60)


try:
    print("build:", subprocess.check_output(["git", "-C", repo, "log", "-1", "--format=%h %s"], text=True).strip())
    subprocess.run(["go", "build", "-o", binary, "./cmd/agent-net"], cwd=repo, check=True)
    os.makedirs(f"{tmp}/empty")
    os.makedirs(f"{tmp}/cfg")
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    serve("gateway", "gateway", "--listen", f"127.0.0.1:{port}", "--data", f"{tmp}/gw")
    wait_for("the gateway", lambda: "listening" in open(f"{tmp}/gateway.log").read())
    join = agent_net("enroll", "--data", f"{tmp}/gw", "--host", "127.0.0.1", "--port", str(port)).strip()
    agent_net("join", join)
    # The suite must be admitted whatever else the machine is doing.
    node = f"{tmp}/cfg/node.json"
    cfg = json.load(open(node)) if os.path.exists(node) else {}
    cfg["workers"] = {"cpu_target": 100, "cpu_hot": 100, "mem_reserve": "1MB"}
    json.dump(cfg, open(node, "w"))
    serve("daemon", "daemon")
    wait_for("the daemon", lambda: subprocess.run([binary, "nodes"], env=env, capture_output=True).returncode == 0)

    states = ["no child", "nice 5 child", "test-run child"]
    samples, nices = {s: [] for s in states}, {}
    print(f"cores={os.cpu_count()} child_spinners={a.procs} calls={a.calls} rounds={a.rounds}")
    for r in range(a.rounds):
        for state in states:
            nices[state], got = measure(state)
            samples[state] += got
        print(f"round {r + 1}: load {os.getloadavg()[0]:.0f}  " +
              "  ".join(f"{s}: median {statistics.median(samples[s][-a.calls:]):.0f} ms" for s in states))
    if nices["test-run child"] != "19":
        print("WARNING: this shell may not change a priority (a sandbox?), so the child was not lowered")
        failed = True
    print(f"\n{'state':16} {'nice':>4} {'median':>8} {'p90':>8} {'max':>8}   (ms, `agent-net nodes`)")
    for s in states:
        got = sorted(samples[s])
        print(f"{s:16} {nices[s]:>4} {statistics.median(got):8.0f} {got[int(len(got) * 0.9)]:8.0f} {got[-1]:8.0f}")
finally:
    for proc in services:
        proc.terminate()
    for proc in services:
        proc.wait(timeout=30)
    if not keep:
        shutil.rmtree(tmp, ignore_errors=True)
sys.exit(1 if failed else 0)
