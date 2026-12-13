#!/usr/bin/env python3
"""Time a gateway restart with a real gateway and two real daemons.

Usage: scripts/restart-timing.py AGENT_NET_BINARY

Everything runs on localhost in a temp folder, with a temp HOME. It prints:
  - how long the gateway takes to stop, with both daemons awake and with one
    frozen (a sleeping machine);
  - how long after the gateway listens again each daemon is back, for a gateway
    that was down for DOWN seconds;
  - how long a daemon takes from its start to answering `agent-net status`.

Run it with the binary of two commits to compare them.
"""

import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time

DOWN = 9  # seconds; the stop and start of the release that was measured
ROUNDS = 3


class Proc:
    """A process whose output lines are kept with the time they came in."""

    def __init__(self, args, env):
        self.lines = []
        self.p = subprocess.Popen(args, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        threading.Thread(target=self._read, daemon=True).start()

    def _read(self):
        for line in self.p.stdout:
            self.lines.append((time.monotonic(), line))

    def wait_for(self, text, count=1, timeout=60):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            found = [(t, line) for t, line in list(self.lines) if text in line]
            if len(found) >= count:
                return found
            time.sleep(0.01)
        sys.exit("timed out waiting for %r\n%s" % (text, "".join(line for _, line in self.lines[-20:])))

    def stop(self):
        start = time.monotonic()
        self.p.send_signal(signal.SIGTERM)
        self.p.wait(timeout=60)
        return time.monotonic() - start


def wait_port(port):
    end = time.monotonic() + 60
    while time.monotonic() < end:
        try:
            socket.create_connection(("127.0.0.1", port), 0.1).close()
            return time.monotonic()
        except OSError:
            time.sleep(0.005)
    sys.exit("the gateway did not listen")


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    binary = os.path.abspath(sys.argv[1])
    # A short path: a unix socket path has a length limit.
    root = tempfile.mkdtemp(prefix="an-rt.", dir="/tmp" if os.access("/tmp", os.W_OK) else None)
    procs = []
    try:
        run(binary, root, procs)
    finally:
        for p in procs:
            if p.p.poll() is None:
                p.p.send_signal(signal.SIGCONT)
                p.p.kill()
                p.p.wait()
        shutil.rmtree(root, ignore_errors=True)


def run(binary, root, procs):
    def env(name):
        base = os.path.join(root, name)
        os.makedirs(os.path.join(base, "home"), exist_ok=True)
        return {
            "PATH": "/usr/bin:/bin",
            "HOME": base + "/home",
            "TMPDIR": root,
            "AGENT_NET_NO_SERVICE": "1",
            "AGENT_NET_NO_AUTO_UPGRADE": "1",
            "AGENT_NET_CONFIG_DIR": base + "/config",
            "AGENT_NET_STATE_DIR": base + "/state",
            "AGENT_NET_SOCKET": base + "/d.sock",
            "AGENT_NET_GATEWAY_DATA": root + "/gateway",
            "AGENT_NET_CLAUDE_SESSIONS_DIR": base + "/sessions",
        }

    def start(args, environment):
        p = Proc([binary] + args, environment)
        procs.append(p)
        return p

    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()

    def gateway():
        g = start(["gateway", "--listen", "127.0.0.1:%d" % port, "--apps-listen", "127.0.0.1:0"], env("gw"))
        return g, wait_port(port)

    gw, _ = gateway()
    daemons = {}
    for name in ("a", "b"):
        join = subprocess.run([binary, "enroll", "--host", "127.0.0.1", "--port", str(port)],
                              env=env("gw"), capture_output=True, text=True, check=True).stdout.strip()
        subprocess.run([binary, "join", join], env=env(name), capture_output=True, text=True, check=True)
        daemons[name] = start(["daemon"], env(name))
    gw.wait_for("event=node.connected", 2)

    for round_ in range(1, ROUNDS + 1):
        print("round %d: gateway stop, both awake: %.3f s" % (round_, gw.stop()))
        time.sleep(DOWN)
        gw, listening = gateway()
        for t, line in gw.wait_for("event=node.connected", 2):
            node = line.split("node=")[1].split()[0]
            print("round %d: %s back %.3f s after the gateway listened" % (round_, node, t - listening))

    daemons["b"].p.send_signal(signal.SIGSTOP)
    print("gateway stop, one machine asleep: %.3f s" % gw.stop())
    daemons["b"].p.send_signal(signal.SIGCONT)

    gw, _ = gateway()
    daemons["a"].stop()
    begin = time.monotonic()
    daemons["a"] = start(["daemon"], env("a"))
    while subprocess.run([binary, "status"], env=env("a"), capture_output=True).returncode != 0:
        if time.monotonic() - begin > 60:
            sys.exit("the daemon did not answer")
        time.sleep(0.005)
    print("daemon start to `status` answering, no workers: %.3f s" % (time.monotonic() - begin))


if __name__ == "__main__":
    main()
