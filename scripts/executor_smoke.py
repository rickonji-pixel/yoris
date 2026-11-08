#!/usr/bin/env python3
"""Two actual processes, two roots; only synthetic files, no model calls or private data."""
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import time
import urllib.request

BINARY = Path(__file__).resolve().parents[1] / 'outputs/harness'
with tempfile.TemporaryDirectory(prefix='executor-smoke-') as tmp:
    root = Path(tmp)
    control, workspace = root / 'control', root / 'workspace'
    control.mkdir()
    workspace.mkdir()
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        port = sock.getsockname()[1]
    env = {k: v for k, v in os.environ.items() if not any(x in k for x in ('API_KEY', 'TOKEN', 'SECRET', 'HARNESS_'))}
    env.update(HARNESS_EXECUTOR_TOKEN=secrets.token_hex(32), HARNESS_EXECUTOR_ID='smoke', HARNESS_EXECUTOR_URL=f'http://127.0.0.1:{port}')
    proc = subprocess.Popen([str(BINARY), 'executor', '--workspace', str(workspace), '--id', 'smoke', '--addr', f'127.0.0.1:{port}', '--allow-commands', '--backend', 'trusted-host'], cwd=workspace, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
    try:
        for _ in range(100):
            try:
                req = urllib.request.Request(env['HARNESS_EXECUTOR_URL'] + '/v1/info', headers={'Authorization': 'Bearer ' + env['HARNESS_EXECUTOR_TOKEN']})
                with urllib.request.urlopen(req, timeout=1) as r:
                    assert json.load(r)['workspace'] == str(workspace.resolve())
                break
            except OSError:
                if proc.poll() is not None:
                    raise AssertionError(proc.stderr.read())
                time.sleep(.05)
        else:
            raise AssertionError('executor failed to start')
        def call(tool, arguments, ok=True, approve='y\n'):
            result = subprocess.run([str(BINARY), 'call', 'builtin', tool, json.dumps(arguments), '--workspace', str(control)], cwd=control, env=env, input=approve, capture_output=True, text=True, timeout=20)
            assert (result.returncode == 0) == ok, result.stderr
            return json.loads(result.stdout)
        tools = subprocess.run([str(BINARY), 'tools', '--workspace', str(control)], env=env, capture_output=True, text=True, check=True)
        assert len(json.loads(tools.stdout)) == 11
        call('mkdir', {'path': 'src'})
        call('write_file', {'path': 'src/calc.py', 'content': 'def add(a, b):\n    return a - b\n'})
        call('write_file', {'path': 'src/test_calc.py', 'content': 'from calc import add\nassert add(2, 3) == 5\nprint("PASS")\n'})
        failed = call('exec_command', {'command': 'python3 src/test_calc.py', 'yield_ms': 5000})['result']
        assert failed['exit_code'] != 0
        match = call('grep', {'path': 'src', 'query': 'return a'})['result']
        assert match['results'][0]['line'] == 2
        call('edit_file', {'path': 'src/calc.py', 'old_text': 'a - b', 'new_text': 'a + b'}, ok=False, approve='n\n')
        assert 'a - b' in (workspace / 'src/calc.py').read_text()
        call('edit_file', {'path': 'src/calc.py', 'old_text': 'a - b', 'new_text': 'a + b'})
        passed = call('exec_command', {'command': 'python3 src/test_calc.py', 'yield_ms': 5000})['result']
        assert passed['exit_code'] == 0 and 'PASS' in passed['output']
        assert not (control / 'src').exists(), 'server operated on its own workspace'
        call('read_file', {'path': '../control'}, ok=False)
        call('write_file', {'path': 'src/calc.py', 'content': 'bad'}, ok=False)
        (workspace / 'link').symlink_to(control, target_is_directory=True)
        call('write_file', {'path': 'link/escape', 'content': 'bad'}, ok=False)
        running = call('exec_command', {'command': 'printf ready; sleep 20', 'yield_ms': 0})['result']
        polled = call('poll_command', {'job_id': running['job_id'], 'wait_ms': 100})['result']
        assert 'ready' in polled['output']
        stopped = call('stop_command', {'job_id': running['job_id']})['result']
        assert not stopped['running']
        proc.terminate()
        proc.wait(timeout=5)
        disconnected = subprocess.run([str(BINARY), 'call', 'builtin', 'write_file', '{"path":"fallback","content":"bad"}', '--workspace', str(control)], env=env, capture_output=True, text=True)
        assert disconnected.returncode != 0 and not (control / 'fallback').exists()
        print('PASS: real executor + CLI processes; different roots; rg; failing test -> reviewed edit -> passing test; denial; traversal/symlink/overwrite; command polling/stop; disconnect without local fallback.')
    finally:
        if proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=5)
        proc.stderr.close()
