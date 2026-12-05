"""Two real worker processes, one HTTP ingress and a fault-injected local model.

Run against a disposable local MySQL 8 instance with a root Unix socket account.
Only a newly generated qa_worker_* database is created, used, and removed.
The processes share a durable volume: without COS, v6 does not support
separate empty home directories. Cold-volume recovery has its own Go tests.
"""

import argparse
import concurrent.futures
import contextlib
import hashlib
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CRASH_GOAL = "Clock job for checkpoint recovery"
OTHER_GOAL = "Independent job for the other worker"


def wait_for(description, predicate, seconds=25):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        value = predicate()
        if value:
            return value
        time.sleep(0.05)
    raise TimeoutError(description)


class Fixture:
    def __init__(self):
        self.initial = {goal: 0 for goal in (CRASH_GOAL, OTHER_GOAL)}
        self.release_initial = threading.Event()
        self.release_recovery = threading.Event()
        self.release_dead = threading.Event()
        self.receipts = []
        self.errors = []
        self.lock = threading.Lock()

    def answer(self, messages, stream_prefix):
        goal = next(m["content"] for m in messages if m["role"] == "user")
        tools = [m for m in messages if m["role"] == "tool"]
        if not tools:
            with self.lock:
                self.initial[goal] += 1
            if not self.release_initial.wait(60):
                raise TimeoutError("concurrent first calls")
            if goal == OTHER_GOAL:
                return {"role": "assistant", "content": "Independent job done"}, "stop"
            return {
                "role": "assistant",
                "content": None,
                "tool_calls": [
                    {
                        "id": "clock-once",
                        "type": "function",
                        "function": {"name": "builtin__current_time", "arguments": "{}"},
                    }
                ],
            }, "tool_calls"

        assert goal == CRASH_GOAL and len(tools) == 1 and tools[0]["tool_call_id"] == "clock-once", tools
        value = tools[0]["content"]
        receipt = json.loads(value)
        assert receipt["ok"] and receipt["result"]["unix_seconds"] > 0, receipt
        with self.lock:
            self.receipts.append(value)
            attempt = len(self.receipts)
        stream_prefix("discarded partial" if attempt == 1 else "Clock ")
        if attempt == 1:
            self.release_dead.wait(60)
        else:
            assert attempt == 2 and self.release_recovery.wait(60)
        return {"role": "assistant", "content": "Clock result recovered"}, "stop"


def model_server(fixture):
    class Model(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            try:
                request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                streaming = any(m["role"] == "tool" for m in request["messages"])

                def send_chunk(text, reason=None):
                    data = {
                        "choices": [
                            {
                                "index": 0,
                                "delta": {"role": "assistant", "content": text},
                                "finish_reason": reason,
                            }
                        ]
                    }
                    self.wfile.write(("data: " + json.dumps(data) + "\n\n").encode())
                    self.wfile.flush()

                def prefix(text):
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.end_headers()
                    send_chunk(text)

                message, reason = fixture.answer(request["messages"], prefix)
                if streaming:
                    send_chunk("result recovered", "stop")
                    self.wfile.write(b"data: [DONE]\n\n")
                    return
                reply = json.dumps({"choices": [{"message": message, "finish_reason": reason}]}).encode()
            except (BrokenPipeError, ConnectionResetError):
                return
            except Exception as err:
                fixture.errors.append(repr(err))
                self.send_error(500)
                return
            try:
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(reply)))
                self.end_headers()
                self.wfile.write(reply)
            except (BrokenPipeError, ConnectionResetError):
                pass  # Expected for the request whose client was killed.

    server = ThreadingHTTPServer(("127.0.0.1", 0), Model)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def verify(binary, sock, directory, redis_url, expect_stream):
    database = "qa_worker_" + uuid.uuid4().hex
    mysql = ["mysql", "--no-defaults", "--protocol=SOCKET", "--socket=" + sock, "-uroot", "-NBr"]

    def query(statement, use_db=True):
        argv = mysql + ([database] if use_db else []) + ["-e", statement]
        return subprocess.check_output(argv, text=True, timeout=10).rstrip("\n")

    def field(task, expression):
        return query(f"SELECT {expression} FROM tasks WHERE id='{task}'")

    def session_records(task):
        session_id = field(task, "session_id")
        committed = int(query(f"SELECT committed_seq FROM sessions WHERE id='{session_id}'"))
        digest = hashlib.sha256(session_id.encode("utf-8")).hexdigest()
        log_path = directory / "shared-state" / "sessions" / digest / "active.jsonl"
        rows = []
        if log_path.exists():
            for line in log_path.read_text(encoding="utf-8").splitlines():
                line = line.strip()
                if not line:
                    continue
                rec = json.loads(line)
                if rec.get("seq", 0) <= committed:
                    rows.append(rec)
        return rows

    fixture = Fixture()
    db_version = query("SELECT VERSION()", False)
    query("CREATE DATABASE " + database, False)
    with contextlib.ExitStack() as cleanup:
        cleanup.callback(query, "DROP DATABASE " + database, False)
        model = model_server(fixture)
        cleanup.callback(model.server_close)
        cleanup.callback(model.shutdown)
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            addr = "127.0.0.1:" + str(listener.getsockname()[1])
        work = directory / "workspace"
        work.mkdir()
        config = directory / "local.json"
        config.write_text("{}")
        env = {
            "PATH": os.environ["PATH"],
            "HOME": str(directory),
            "HARNESS_CONFIG": str(config),
            "HARNESS_MYSQL_DSN": f"root@unix({sock})/{database}",
            "HARNESS_MODEL_API_KEY": "local-synthetic",
            "HARNESS_MODEL": "local-synthetic",
            "HARNESS_MODEL_BASE_URL": f"http://127.0.0.1:{model.server_port}",
        }
        if redis_url:
            env["HARNESS_REDIS_URL"] = redis_url
        processes = {}

        def terminate(proc):
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=5)

        def start(name, args):
            output = cleanup.enter_context((directory / (name + ".log")).open("w"))
            process_env = (
                env
                if name != "ingress"
                else {k: v for k, v in env.items() if not k.startswith("HARNESS_MODEL")}
            )
            proc = subprocess.Popen(
                [str(binary), *args, "--home", str(directory / "shared-state"), "--workspace", str(work)],
                env=process_env,
                stdin=subprocess.DEVNULL,
                stdout=output,
                stderr=subprocess.STDOUT,
            )
            processes[name] = proc
            cleanup.callback(terminate, proc)

        def api(path, body=None):
            req = urllib.request.Request(
                "http://" + addr + path,
                data=None if body is None else json.dumps(body).encode(),
                headers={"Content-Type": "application/json", "X-Harness-Token": token},
            )
            with urllib.request.urlopen(req, timeout=4) as response:
                return json.load(response)

        def bootstrap():
            if processes["ingress"].poll() is not None:
                raise RuntimeError("HTTP ingress exited")
            try:
                return api("/api/bootstrap")["token"]
            except urllib.error.URLError:
                return None

        start("ingress", ["serve", "--addr", addr])
        token = ""
        token = wait_for("ingress bootstrap", bootstrap)

        def submit(goal):
            return api(
                "/api/runs", {"mode": "agent", "goal": goal, "client_request_id": uuid.uuid4().hex}
            )["task_id"]

        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            crash, other = list(pool.map(submit, (CRASH_GOAL, OTHER_GOAL)))
        assert query("SELECT COUNT(*) FROM tasks WHERE status='queued' AND owner=''") == "2"
        assert not any(fixture.initial.values()), "ingress executed a submitted task"
        initial = api("/api/runs/" + crash)
        assert initial["status"] == "queued" and not initial["done"], initial
        assert set(api("/api/runs")["active_ids"]) == {crash, other}
        for name in ("alpha", "beta"):
            start(name, ["worker", "--id", name, "--slots", "1", "--poll", "100ms", "--lease", "6s"])
        try:
            wait_for("both tasks reach model at the same time", lambda: all(fixture.initial.values()))
            owner_c = field(crash, "SUBSTRING_INDEX(owner,'/',1)")
            owner_o = field(other, "SUBSTRING_INDEX(owner,'/',1)")
            assert {owner_c, owner_o} == {"alpha", "beta"}, (owner_c, owner_o)
            epoch = int(field(crash, "lease_epoch"))
            assert epoch == 1 and field(other, "lease_epoch") == "1"
            original_lease = field(crash, "lease_until")
            wait_for(
                "worker renews while the upstream model is blocked",
                lambda: field(crash, "lease_until") > original_lease,
                seconds=6,
            )
            fixture.release_initial.set()
            wait_for("original worker sent durable tool receipt", lambda: len(fixture.receipts) == 1)
            wait_for("other worker becomes free", lambda: field(other, "status") == "completed")
            assert sum(
                1
                for r in session_records(crash)
                if r.get("task_id") == crash and r.get("message", {}).get("role") == "tool"
            ) == 1
            assert field(crash, "reported_revision") != "0"
            remaining = float(
                field(crash, "TIMESTAMPDIFF(MICROSECOND,UTC_TIMESTAMP(6),lease_until)/1000000")
            )
            if expect_stream:

                def find_delta(after, text):
                    snapshot = api(f"/api/runs/{crash}?after={after}")
                    for event in snapshot["events"]:
                        if event["type"] == "assistant_delta" and event["message"] == text:
                            return snapshot["next"], event["message_id"], snapshot["events"]

                cursor, old_id, _ = wait_for(
                    "old partial streamed over Redis", lambda: find_delta(0, "discarded partial")
                )
            victim = processes[owner_c]
            victim.kill()
            victim.wait(timeout=5)
            assert victim.returncode == -signal.SIGKILL
            killed = time.monotonic()
            wait_for("survivor receives the same tool result", lambda: len(fixture.receipts) >= 2, 25)
            delay = time.monotonic() - killed
            assert field(crash, "SUBSTRING_INDEX(owner,'/',1)") == owner_o
            assert int(field(crash, "lease_epoch")) == epoch + 1
            assert delay >= remaining - 0.5, (delay, remaining)
            assert fixture.receipts[0] == fixture.receipts[1]
            if expect_stream:
                _, new_id, recovered_events = wait_for(
                    "new owner streamed after old cursor", lambda: find_delta(cursor, "Clock ")
                )
                assert old_id != new_id and old_id.split("/")[-1] == new_id.split("/")[-1]
                assert any(e["type"] == "worker_resumed" for e in recovered_events), recovered_events
            fixture.release_dead.set()
            fixture.release_recovery.set()

            def finished():
                status = field(crash, "status")
                if status in ("failed", "paused", "cancelled"):
                    raise AssertionError((status, field(crash, "error")))
                return status == "completed"

            wait_for("recovered task commits final reply", finished)
            crash_records = [r for r in session_records(crash) if r.get("task_id") == crash]
            crash_step = int(field(crash, "step"))
            assert sum(1 for r in crash_records if r.get("message", {}).get("role") == "tool") == 1
            assert sum(
                1
                for r in crash_records
                if r.get("message", {}).get("role") == "assistant"
                and r.get("step") == crash_step
                and r.get("position", 0) == 0
            ) == 1
            assert field(crash, "final_answer") == "Clock result recovered"
            snapshot = api("/api/runs/" + crash)
            assert snapshot["done"] and snapshot["final"] == "Clock result recovered", snapshot
            assert api("/api/runs")["active_ids"] == []
            assert fixture.initial == {CRASH_GOAL: 1, OTHER_GOAL: 1} and not fixture.errors, (
                fixture.errors
            )
            print(
                json.dumps(
                    {
                        "mysql": db_version,
                        "submitted_without_workers": 2,
                        "simultaneously_running_on": [owner_c, owner_o],
                        "killed_worker": owner_c,
                        "killed_pid": victim.pid,
                        "signal": "SIGKILL",
                        "recovered_by": owner_o,
                        "survivor_pid": processes[owner_o].pid,
                        "takeover_seconds": round(delay, 2),
                        "lease_epochs": [epoch, epoch + 1],
                        "same_receipt_after_restart": True,
                        "tool_receipt_rows": 1,
                        "final_reply_rows": 1,
                        "real_redis_epoch_stream": expect_stream,
                        "redis_unavailable": bool(redis_url and not expect_stream),
                        "completed": 2,
                    },
                    indent=2,
                )
            )
        finally:
            fixture.release_initial.set()
            fixture.release_dead.set()
            fixture.release_recovery.set()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mysql-socket", required=True)
    parser.add_argument("--harness", type=Path, required=True, help="compiled cmd/harness binary")
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--redis-url", help="isolated Redis endpoint for cross-process stream tests")
    group.add_argument(
        "--unavailable-redis",
        action="store_true",
        help="configure an unreachable Redis and verify MySQL-only progress",
    )
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="harness_worker_test_") as tmp:
        directory = Path(tmp)
        try:
            redis_url = args.redis_url
            if args.unavailable_redis:
                with socket.socket() as unavailable:
                    unavailable.bind(("127.0.0.1", 0))
                    redis_url = "redis://127.0.0.1:" + str(unavailable.getsockname()[1])
                    verify(args.harness.resolve(), args.mysql_socket, directory, redis_url, False)
            else:
                verify(args.harness.resolve(), args.mysql_socket, directory, redis_url, bool(redis_url))
        except BaseException:
            for log in directory.glob("*.log"):
                print(log.name, log.read_text()[-3000:])
            raise
