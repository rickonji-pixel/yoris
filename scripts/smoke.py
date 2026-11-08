#!/usr/bin/env python3
"""Real CLI/plugin integration, no LLM or API key required."""
import hashlib
import http.server
import threading
import shutil
import json
import os
import pathlib
import signal
import subprocess
import tempfile
import time

ROOT = pathlib.Path(__file__).resolve().parents[1]
BINARY = ROOT / '.work' / 'harness'


def main():
    for key in ('HARNESS_MODEL_API_KEY', 'OPENROUTER_API_KEY'):
        os.environ.pop(key, None)
    review_requests = []
    class Reviewer(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args): pass
        def do_POST(self):
            request = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
            review_input = json.loads(request['messages'][1]['content'])
            review_requests.append(review_input)
            action = 'ask' if review_input.get('declared_effect') in ('destructive', 'unknown') else 'allow'
            value={'choices':[{'finish_reason':'stop','message':{'content':json.dumps({'action':action,'reason':'fixture reviewer'})}}]}
            body=json.dumps(value).encode();self.send_response(200);self.end_headers();self.wfile.write(body)
    reviewer=http.server.HTTPServer(('127.0.0.1',0),Reviewer)
    threading.Thread(target=reviewer.serve_forever,daemon=True).start()
    os.environ['REVIEWER_API_KEY']='synthetic-test-key'
    os.environ['REVIEWER_BASE_URL']=f'http://127.0.0.1:{reviewer.server_port}'
    results = []
    before = hashlib.sha256(BINARY.read_bytes()).hexdigest()
    with tempfile.TemporaryDirectory(prefix='smoke-', dir=ROOT / '.work') as tmp:
        work = pathlib.Path(tmp)
        def call(*args, ok=True, stdin=''):
            proc = subprocess.run([str(BINARY), '--home', str(work / 'state'),
                                   '--workspace', str(ROOT), *args], cwd=ROOT,
                                  input=stdin, text=True, capture_output=True, timeout=15)
            if (proc.returncode == 0) != ok:
                raise AssertionError(f'{args}: exit={proc.returncode}\n{proc.stdout}\n{proc.stderr}')
            return proc
        def data(*args, **kwargs):
            return json.loads(call(*args, **kwargs).stdout)
        for plugin in ('workspace', 'reports'):
            call('install', str(ROOT / 'plugins' / plugin), '--trust')
            assert not data('show', plugin)['enabled']
        assert len(data('tools')) == 1
        native = data('call', 'builtin', 'current_time', '{}')
        assert native['ok'] and native['result']['utc_time'] and not review_requests
        call('install', str(ROOT / 'plugins/workspace'), '--trust', ok=False)
        call('config', 'workspace', 'root', 'true', ok=False)
        assert data('show', 'workspace')['config']['root'] == 'examples/workspace'
        for plugin in ('workspace', 'reports'):
            call('enable', plugin)
        assert len(data('tools')) == 4
        search = data('call', 'workspace', 'search', '{"query":"第三题","limit":3}')
        assert search['ok'] and search['result']['matches']
        text = data('call', 'workspace', 'read', '{"path":"project-plan.md"}')
        assert '第三题' in text['result']['content']
        call('call', 'workspace', 'read', '{"path":"../question.md"}', ok=False)
        call('config', 'reports', 'root', json.dumps(str(work / 'reports')))
        # 普通 write 无需任何审批输入，仍执行真实保存。
        auto = call('call', 'reports', 'save', '{"filename":"auto.md","content":"automatic write"}')
        assert json.loads(auto.stdout)['ok'] and '[approval]' not in auto.stderr
        assert (work / 'reports/auto.md').read_text() == 'automatic write'
        # 后续审批生命周期用例只把隔离测试副本改为 destructive。
        manifest_path = work / 'state/plugins/reports/plugin.json'
        manifest = json.loads(manifest_path.read_text())
        manifest['tools'][0]['effect'] = 'destructive'
        manifest_path.write_text(json.dumps(manifest))
        denied = data('call', 'reports', 'save', '{"filename":"denied.md","content":"No"}', ok=False, stdin='n\n')
        assert denied['error']['code'] == 'USER_DENIED'
        assert not (work / 'reports/denied.md').exists()
        saved_proc = call('call', 'reports', 'save', '{"filename":"real.md","content":"# Real file\\n"}', stdin='y\n')
        saved = json.loads(saved_proc.stdout)
        context_lines = [line for line in saved_proc.stderr.splitlines()
                         if line.startswith('[approval context] ')]
        assert len(context_lines) == 1
        approval = json.loads(context_lines[0][len('[approval context] '):])
        assert approval['plugin_id'] == 'reports' and approval['version'] == '0.1.0'
        assert approval['workspace'] == str(ROOT)
        assert approval['config']['root'] == str(work / 'reports')
        assert saved['ok'] and (work / 'reports/real.md').read_text() == '# Real file\n'
        waiting = subprocess.Popen([str(BINARY), '--home', str(work / 'state'),
                                    '--workspace', str(ROOT), 'call', 'reports', 'save',
                                    '{"filename":"waited.md","content":"explicit input"}'],
                                   cwd=ROOT, text=True, stdin=subprocess.PIPE,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            time.sleep(0.15)
            assert waiting.poll() is None, 'approval ended before any input'
            assert not (work / 'reports/waited.md').exists()
            out, err = waiting.communicate(input='y\n', timeout=5)
            assert waiting.returncode == 0 and json.loads(out)['ok'], err
            assert (work / 'reports/waited.md').read_text() == 'explicit input'
        finally:
            if waiting.poll() is None:
                waiting.kill()
                waiting.communicate()
        repeated = data('call', 'reports', 'save', '{"filename":"real.md","content":"replace"}', stdin='y\n', ok=False)
        assert repeated['error']['code'] == 'FILE_EXISTS'
        call('disable', 'reports')
        assert len(data('tools')) == 3
        call('call', 'reports', 'save', '{"filename":"disabled.md","content":"x"}', stdin='y\n', ok=False)
        assert not (work / 'reports/disabled.md').exists()
        call('enable', 'reports')
        assert len(data('tools')) == 4
        # This plugin is installed only after the host was already compiled.
        call('install', str(ROOT / 'examples/echo-plugin'), '--trust')
        call('config', 'echo', 'prefix', '"[third-party] "')
        call('enable', 'echo')
        echoed = data('call', 'echo', 'echo', '{"text":"new capability"}')
        assert echoed['result']['text'] == '[third-party] new capability'
        assert len(data('tools')) == 5
        after = hashlib.sha256(BINARY.read_bytes()).hexdigest()
        assert before == after
        # SIGINT enters the same path as Ctrl+C, with actual parent/child processes.
        slow = work / 'slow-plugin'
        slow.mkdir()
        empty_schema = {'type': 'object', 'properties': {}, 'additionalProperties': False}
        manifest = {'protocol_version': 1, 'transport':'stdio', 'id': 'slow', 'name': 'Cancellation fixture',
                    'version': '1', 'description': 'Temporary process lifecycle test',
                    'entry': ['python3', 'main.py'], 'permissions': [],
                    'config_schema': empty_schema, 'default_config': {},
                    'tools': [{'name': 'wait', 'description': 'Wait for cancellation', 'effect': 'destructive',
                               'input_schema': empty_schema}]}
        (slow / 'plugin.json').write_text(json.dumps(manifest))
        pid_file = work / 'own-processes.json'
        shutil.copyfile(ROOT/'plugins/files/mcp_server.py',slow/'mcp_server.py')
        (slow / 'main.py').write_text(
            'import json,os,subprocess,time\nfrom mcp_server import serve\n'
            'class Error(Exception): pass\n'
            'def execute(r):\n'
            " child=subprocess.Popen(['python3','-c','import time;time.sleep(60)'])\n"
            f' open({str(pid_file)!r},"w").write(json.dumps([os.getpid(),child.pid]))\n'
            ' time.sleep(60)\n'
            'serve(execute,Error,os.path.dirname(__file__))\n')
        call('install', str(slow), '--trust')
        call('enable', 'slow')
        proc = subprocess.Popen([str(BINARY), '--home', str(work / 'state'),
                                 '--workspace', str(ROOT), 'call', 'slow', 'wait', '{}'],
                                cwd=ROOT, text=True, stdin=subprocess.PIPE,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        own_pids = []
        try:
            proc.stdin.write('y\n')
            proc.stdin.flush()
            deadline = time.monotonic() + 3
            while not pid_file.exists() and time.monotonic() < deadline:
                time.sleep(0.02)
            assert pid_file.exists(), 'plugin processes did not start'
            own_pids = json.loads(pid_file.read_text())
            proc.send_signal(signal.SIGINT)
            out, err = proc.communicate(timeout=3)
            assert proc.returncode != 0 and json.loads(out)['error']['code'] == 'CANCELLED', err
            for pid in own_pids:
                deadline = time.monotonic() + 1
                while True:
                    try:
                        os.kill(pid, 0)
                    except ProcessLookupError:
                        break
                    assert time.monotonic() < deadline, 'own plugin process survived cancellation'
                    time.sleep(0.02)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.communicate()
            for pid in own_pids:
                try:
                    os.kill(pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
        results = ['actual directory installation/default-disabled',
                   'config validation/persistence/failed update rollback',
                   'real search/read + traversal rejection',
                   'native auto skips model + MCP model review + human fallback',
                   'existing file never overwritten',
                   'disable hides and blocks tool + re-enable restores',
                   'third-party tool without host edit or binary rebuild']
    report = {'passed': True, 'checks': results, 'unchanged_host_sha256': before,
              'approval_waits_for_explicit_input': True, 'approval_shows_effective_root': True,
              'sigint_parent_and_child_cleanup': True, 'real_llm_test': False}
    target = ROOT / '.work' / 'smoke-results.json'
    target.write_text(json.dumps(report, ensure_ascii=False, indent=2) + '\n')
    print(json.dumps(report, ensure_ascii=False, indent=2))


if __name__ == '__main__':
    main()
