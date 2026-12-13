#!/usr/bin/env python3
"""Exercise SIGTERM with an isolated gateway and a live stdio MCP server."""
import os
import pathlib
import signal
import socket
import subprocess
import tempfile
import time

root = pathlib.Path(__file__).resolve().parent.parent

def port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]

def wait_for(predicate, description):
    deadline = time.monotonic() + 30
    while not predicate():
        if time.monotonic() >= deadline:
            raise RuntimeError("timed out waiting for " + description)
        time.sleep(0.05)

with tempfile.TemporaryDirectory(prefix="anet-stop-", dir="/tmp") as tmp:
    path = pathlib.Path(tmp)
    binary, mcp = path / "agent-net", path / "mcp"
    subprocess.run(["go", "build", "-o", str(binary), "./cmd/agent-net"], cwd=root, check=True)
    subprocess.run(["go", "build", "-o", str(mcp), "./internal/testmcp/stdio"], cwd=root, check=True)
    env = os.environ.copy()
    env.update({"HOME": tmp, "PATH": "/usr/bin:/bin", "LC_ALL": "C", "AGENT_NET_NO_SERVICE": "1", "CLAUDE_CONFIG_DIR": tmp + "/claude-config", "PI_CODING_AGENT_DIR": tmp + "/pi", "XDG_CONFIG_HOME": tmp + "/xdg-config", "XDG_STATE_HOME": tmp + "/xdg-state", "XDG_DATA_HOME": tmp + "/xdg-data", "CODEX_HOME": tmp + "/codex", "AGENT_NET_CONFIG_DIR": tmp + "/config", "AGENT_NET_STATE_DIR": tmp + "/state", "AGENT_NET_SOCKET": tmp + "/daemon.sock", "AGENT_NET_GATEWAY_DATA": tmp + "/gateway", "AGENT_NET_CLAUDE_SESSIONS_DIR": tmp + "/claude", "AGENT_NET_NO_AUTO_UPGRADE": "1"})
    gateway_port = port()
    processes = []
    def run(*args):
        result = subprocess.run([str(binary), *args], env=env, text=True, capture_output=True)
        if result.returncode:
            raise RuntimeError(f"{args[0]} failed: {result.stderr}")
        return result.stdout
    try:
        with open(path / "gateway.log", "w+") as gateway_log, open(path / "daemon.log", "w+") as daemon_log:
            gateway = subprocess.Popen([str(binary), "gateway", "--listen", f"127.0.0.1:{gateway_port}", "--data", tmp + "/gateway"], env=env, stdout=gateway_log, stderr=subprocess.STDOUT)
            processes.append(gateway)
            wait_for(lambda: (path / "gateway" / "gateway.db").exists() and "listening" in (path / "gateway.log").read_text(), "gateway")
            join = run("enroll", "--data", tmp + "/gateway", "--host", "127.0.0.1", "--port", str(gateway_port)).strip()
            run("join", join)
            daemon = subprocess.Popen([str(binary), "daemon", "--no-auto-upgrade"], env=env, stdout=daemon_log, stderr=subprocess.STDOUT)
            processes.append(daemon)
            def ready():
                return subprocess.run([str(binary), "status"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0
            wait_for(lambda: ready() and "connected to gateway" in (path / "daemon.log").read_text(), "daemon connection")
            out = run("mcp", "add", "stopcheck", "--", str(mcp))
            if "stopcheck__echo" not in out:
                raise RuntimeError("MCP server did not start: " + out)
            print("build:", subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip())
            print("open: daemon connected; MCP server ready")
            gateway.send_signal(signal.SIGTERM)
            gateway.wait(timeout=10)
            print("disconnect: gateway stopped")
            start = time.monotonic()
            daemon.send_signal(signal.SIGTERM)
            daemon.wait(timeout=5)
            elapsed = time.monotonic() - start
            print(f"stop: daemon exited in {elapsed:.3f}s, status {daemon.returncode}")
            if daemon.returncode != 0 or elapsed >= 1:
                raise RuntimeError("daemon did not stop within one second")
            daemon_log.flush()
            errors = [line for line in (path / "daemon.log").read_text().splitlines() if "error" in line.lower() or "failed" in line.lower()]
            print("errors:", " | ".join(errors) if errors else "none in daemon log")
    finally:
        for process in reversed(processes):
            if process.poll() is None:
                process.kill()
                process.wait()
