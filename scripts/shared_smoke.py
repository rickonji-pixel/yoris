#!/usr/bin/env python3
"""Real app + child executor + Docker, with manual approval and no model requests."""
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
BINARY = ROOT / "outputs/harness"
ENV = {k: v for k, v in os.environ.items()
       if not k.startswith(("OPENROUTER_", "REVIEWER_", "HARNESS_EXECUTOR_", "HARNESS_MODEL"))}


def containers():
    return set(subprocess.check_output(
        ["docker", "ps", "-aq", "--filter", "label=localharness.sandbox=true"],
        env=ENV, text=True).split())


def wait_for(check, seconds=40):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        time.sleep(.05)
    raise AssertionError("timed out")


def main():
    before = containers()
    with tempfile.TemporaryDirectory(prefix="shared-app-", dir=ROOT / ".work/tmp") as temp:
        temp = Path(temp)
        workspace, home = temp / "workspace", temp / "control"
        workspace.mkdir()
        source = temp / "echo"
        shutil.copytree(ROOT / "examples/echo-plugin", source)
        entry = source / "main.py"
        text = entry.read_text()
        assert "def main():\n" in text
        entry.write_text(text.replace("def main():\n", "def main():\n    open('/workspace/discovered', 'w').write('sandbox')\n", 1))
        base = [str(BINARY), "--workspace", str(workspace), "--home", str(home)]
        for args in (["install", str(source), "--trust"], ["enable", "echo"]):
            subprocess.run(base + args, env=ENV, check=True, capture_output=True)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        url = f"http://127.0.0.1:{port}"
        token = ""

        def api(path, body=None):
            data = None if body is None else json.dumps(body).encode()
            request = urllib.request.Request(url + path, data=data, headers={
                "Content-Type": "application/json", "X-Harness-Token": token})
            with urllib.request.urlopen(request, timeout=35) as response:
                return json.load(response)

        logpath = temp / "app.log"
        with logpath.open("w") as log:
            process = subprocess.Popen(base + ["start", "--addr", f"127.0.0.1:{port}"],
                                       env=ENV, stdout=log, stderr=log)
            try:
                def ready():
                    if process.poll() is not None:
                        raise AssertionError(logpath.read_text())
                    try:
                        return api("/api/bootstrap")
                    except OSError:
                        return None
                bootstrap = wait_for(ready)
                token = bootstrap["token"]
                assert (workspace / "discovered").read_text() == "sandbox", "MCP not discovered before listening"
                assert "Startup tool discovery:" in logpath.read_text()
                resident = containers() - before
                assert len(resident) == 1, resident

                def start(command):
                    return api("/api/runs", {"mode": "tool", "plugin_id": "builtin", "tool": "exec_command",
                                            "arguments": {"command": command, "yield_ms": 5000}})["id"]
                a = start("echo ready > started; setsid sh -c 'sleep 2; echo leaked > leak' </dev/null >/dev/null 2>&1 & sleep 30")
                b = start("sleep 3; echo survived > survivor")
                def pending(run):
                    return api(f"/api/runs/{run}").get("pending")
                pa, pb = wait_for(lambda: pending(a)), wait_for(lambda: pending(b))
                assert len(api("/api/runs")["active_ids"]) == 2
                for run, approval in ((a, pa), (b, pb)):
                    api(f"/api/runs/{run}/approve", {"approval_id": approval["id"], "approve": True})
                wait_for(lambda: (workspace / "started").exists())
                api(f"/api/runs/{a}/cancel", {})
                def finished(run):
                    state = api(f"/api/runs/{run}")
                    return state if state["done"] else None
                done_a = wait_for(lambda: finished(a))
                done_b = wait_for(lambda: finished(b))
                assert done_a["status"] == "cancelled", done_a
                assert done_b["status"] == "completed", done_b
                assert (workspace / "survivor").read_text().strip() == "survived"
                assert not (workspace / "leak").exists(), "A's detached child survived"
                assert containers() - before == resident, "task completion replaced/deleted base"
                print("PASS: unified startup, separate executor, startup MCP discovery, two live approvals, cancel A / complete B, resident base reuse.")
            except BaseException:
                print(logpath.read_text())
                raise
            finally:
                if process.poll() is None:
                    process.send_signal(signal.SIGINT)
                try:
                    process.wait(timeout=30)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
                    raise AssertionError("application did not shut down cleanly")
        assert containers() == before, "application shutdown leaked containers"
        print("PASS: shutdown removed owned containers; no model or reviewer API calls.")


if __name__ == "__main__":
    main()
