package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func realSandbox(t *testing.T, grantRequests ...*atomic.Int64) (*Executor, *Runner, string) {
	t.Helper()
	if os.Getenv("HARNESS_SANDBOX_TEST") != "1" {
		t.Skip("requires actual Docker image and runtime; run scripts/test-sandbox.sh")
	}
	target := t.TempDir()
	token := strings.Repeat("s", 32)
	e, err := NewExecutor(ExecutorConfig{Workspace: target, ID: "sandbox-test", Token: token, AllowCommands: true, Backend: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if len(grantRequests) > 0 && request.URL.Path == "/v1/call" {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Error(err)
				return
			}
			var q struct {
				Tool string `json:"tool"`
			}
			json.Unmarshal(body, &q)
			if q.Tool == "request_permissions" {
				grantRequests[0].Add(1)
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
		}
		e.ServeHTTP(w, request)
	}))
	t.Setenv("HARNESS_EXECUTOR_URL", server.URL)
	t.Setenv("HARNESS_EXECUTOR_ID", "sandbox-test")
	t.Setenv("HARNESS_EXECUTOR_TOKEN", token)
	store, _ := NewStore(t.TempDir(), t.TempDir())
	r := &Runner{Store: store, Timeout: 30 * time.Second, Reviewer: func(context.Context, ReviewInput) Decision { return Decision{Action: Allow} }}
	t.Cleanup(func() { r.Close(); server.Close(); e.Close() })
	if _, err := r.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e, r, target
}
func TestSandboxActualFilesCommandsAndPermissions(t *testing.T) {
	var requests atomic.Int64
	_, r, target := realSandbox(t, &requests)
	resultObject(t, remoteCall(r, "write_file", map[string]any{"path": ".env", "content": "SYNTHETIC=yes"}))
	if b, _ := os.ReadFile(filepath.Join(target, ".env")); string(b) != "SYNTHETIC=yes" {
		t.Fatal("not the real workspace")
	}
	resultObject(t, remoteCall(r, "read_file", map[string]any{"path": ".env"}))
	extra := t.TempDir()
	os.WriteFile(filepath.Join(extra, "sentinel"), []byte("outside-marker"), 0644)
	command := func(command string, permission string) map[string]any {
		args := map[string]any{"command": command, "yield_ms": 5000.0}
		if permission != "" {
			args["permission_id"] = permission
		}
		out := resultObject(t, remoteCall(r, "exec_command", args))
		for out["running"] == true {
			out = resultObject(t, remoteCall(r, "poll_command", map[string]any{"job_id": out["job_id"], "wait_ms": 5000.0}))
		}
		return out
	}
	before := command("test ! -e "+extra+"/sentinel && test ! -e /var/run/docker.sock && test -z \"$HARNESS_EXECUTOR_TOKEN$OPENROUTER_API_KEY\"", "")
	if before["exit_code"] != float64(0) {
		t.Fatal(before)
	}
	denied := false
	r.Reviewer = func(context.Context, ReviewInput) Decision { denied = true; return Decision{Action: Deny} }
	request := map[string]any{"reason": "synthetic read", "filesystem": []any{map[string]any{"path": extra, "access": "read"}}, "scope": "task", "ttl_seconds": 60.0}
	v := remoteCall(r, "request_permissions", request)
	if v.OK || v.Error.Code != "REVIEW_DENIED" || !denied {
		t.Fatal(v)
	}

	if requests.Load() != 0 {
		t.Fatal("denied grant reached executor")
	}
	r.Reviewer = func(context.Context, ReviewInput) Decision { return Decision{Action: Allow} }
	grant := resultObject(t, remoteCall(r, "request_permissions", request))
	id := grant["permission_id"].(string)
	read := resultObject(t, remoteCall(r, "read_file", map[string]any{"path": "/extra/0/sentinel", "permission_id": id}))
	if read["content"] != "outside-marker" {
		t.Fatal(read)
	}
	check := command("cat /extra/0/sentinel; if echo changed > /extra/0/sentinel; then exit 9; fi; printf '\nreadonly-enforced\n'", id)
	if check["exit_code"] != float64(0) || !strings.Contains(check["output"].(string), "readonly-enforced") {
		t.Fatal(check)
	}
	absent := command("test ! -e /extra/0/sentinel", "")
	if absent["exit_code"] != float64(0) {
		t.Fatal("grant leaked to base", absent)
	}
	request["scope"] = "call"
	grant = resultObject(t, remoteCall(r, "request_permissions", request))
	id = grant["permission_id"].(string)
	resultObject(t, remoteCall(r, "read_file", map[string]any{"path": "/extra/0/sentinel", "permission_id": id}))
	if v = remoteCall(r, "read_file", map[string]any{"path": "/extra/0/sentinel", "permission_id": id}); v.OK {
		t.Fatal("one-shot grant reused")
	}
	request["scope"] = "task"
	request["ttl_seconds"] = 1.0
	grant = resultObject(t, remoteCall(r, "request_permissions", request))
	time.Sleep(1200 * time.Millisecond)
	if v = remoteCall(r, "read_file", map[string]any{"path": "/extra/0/sentinel", "permission_id": grant["permission_id"]}); v.OK {
		t.Fatal("expired grant reused")
	}
	b, _ := os.ReadFile(filepath.Join(extra, "sentinel"))
	if string(b) != "outside-marker" {
		t.Fatal("outside changed")
	}
	// A write grant really modifies the approved directory; it is not a staging copy.
	request["ttl_seconds"] = 60.0
	request["filesystem"] = []any{map[string]any{"path": extra, "access": "write"}}
	grant = resultObject(t, remoteCall(r, "request_permissions", request))
	resultObject(t, remoteCall(r, "write_file", map[string]any{"path": "/extra/0/new", "content": "approved", "permission_id": grant["permission_id"]}))
	if b, _ := os.ReadFile(filepath.Join(extra, "new")); string(b) != "approved" {
		t.Fatal("write grant did not reach real directory")
	}
	other, _ := NewStore(t.TempDir(), t.TempDir())
	outsider := &Runner{Store: other, Reviewer: r.Reviewer}
	defer outsider.Close()
	if v := remoteCall(outsider, "read_file", map[string]any{"path": "/extra/0/new", "permission_id": grant["permission_id"]}); v.OK {
		t.Fatal("cross-session permission accepted")
	}

	// Limits come from the actual kernel cgroup, not the Docker command builder.
	limits := command("cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max /sys/fs/cgroup/cpu.max; test ! -w /usr/local/bin/harness", "")
	if limits["exit_code"] != float64(0) || !strings.Contains(limits["output"].(string), "4294967296\n256\n200000 100000") {
		t.Fatal(limits)
	}
	// A useful coding loop inside the actual sandbox: failing test -> reviewed fix -> pass.
	resultObject(t, remoteCall(r, "write_file", map[string]any{"path": "calc.py", "content": "def add(a, b):\n    return a - b\n"}))
	resultObject(t, remoteCall(r, "write_file", map[string]any{"path": "test_calc.py", "content": "import unittest\nfrom calc import add\nclass Addition(unittest.TestCase):\n    def test_sum(self):\n        self.assertEqual(add(2, 3), 5)\n"}))
	if failed := command("python3 -m unittest test_calc", ""); failed["exit_code"] == float64(0) {
		t.Fatal("expected real test failure", failed)
	}
	resultObject(t, remoteCall(r, "grep", map[string]any{"path": ".", "query": "a - b"}))
	resultObject(t, remoteCall(r, "edit_file", map[string]any{"path": "calc.py", "old_text": "a - b", "new_text": "a + b"}))
	if passed := command("python3 -m unittest test_calc", ""); passed["exit_code"] != float64(0) {
		t.Fatal(passed)
	}
	resultObject(t, remoteCall(r, "write_file", map[string]any{"path": "main.go", "content": "package main\nfunc main(){println(2+3)}\n"}))
	if built := command("go run main.go && node -e 'if (2+3!==5) process.exit(1)' && git --version", ""); built["exit_code"] != float64(0) {
		t.Fatal("sandbox toolchain unusable", built)
	}
}
func TestSandboxActualNetworkAndCancellation(t *testing.T) {
	_, r, target := realSandbox(t)
	call := func(cmd string, id string) map[string]any {
		args := map[string]any{"command": cmd, "yield_ms": 5000.0}
		if id != "" {
			args["permission_id"] = id
		}
		return resultObject(t, remoteCall(r, "exec_command", args))
	}
	offline := call("curl --connect-timeout 1 --max-time 2 https://example.com", "")
	if offline["exit_code"] == float64(0) {
		t.Fatal("offline connected")
	}
	grant := resultObject(t, remoteCall(r, "request_permissions", map[string]any{"reason": "synthetic public network probe", "network": []any{"example.com:443"}, "scope": "task", "ttl_seconds": 60.0}))
	id := grant["permission_id"].(string)
	allowed := call("curl -fsS --connect-timeout 3 --max-time 8 https://example.com", id)
	// The command may outlive initial yield; poll the actual process instead of assuming success.
	for allowed["running"] == true {
		allowed = resultObject(t, remoteCall(r, "poll_command", map[string]any{"job_id": allowed["job_id"], "wait_ms": 5000.0}))
	}
	if allowed["exit_code"] != float64(0) || !strings.Contains(allowed["output"].(string), "Example Domain") {
		t.Fatal("approved destination inaccessible", allowed)
	}
	rejected := call("curl --connect-timeout 1 --max-time 2 https://www.iana.org", id)
	if rejected["exit_code"] == float64(0) {
		t.Fatal("unapproved host reachable", rejected)
	}
	bypass := call("curl --noproxy '*' --connect-timeout 1 --max-time 2 https://1.1.1.1", id)
	if bypass["exit_code"] == float64(0) {
		t.Fatal("proxy bypass")
	}
	child := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "setsid sh -c 'sleep 2; echo leaked > child-marker' </dev/null >/dev/null 2>&1 & sleep 20", "yield_ms": 100.0}))
	stopped := resultObject(t, remoteCall(r, "stop_command", map[string]any{"job_id": child["job_id"]}))
	if stopped["running"] != false {
		t.Fatal(stopped)
	}
	time.Sleep(2200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(target, "child-marker")); !os.IsNotExist(err) {
		t.Fatal("child survived cancellation")
	}
	// Cancelling one job must not destroy the basic session.
	if next := call("printf still-usable", ""); next["exit_code"] != float64(0) {
		t.Fatal(next)
	}
	timed := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "setsid sh -c 'sleep 2; echo leaked > timeout-marker' </dev/null >/dev/null 2>&1 & sleep 20", "timeout_seconds": 1.0, "yield_ms": 5000.0}))
	if timed["exit_code"] == float64(0) {
		t.Fatal("timeout did not stop command", timed)
	}
	time.Sleep(2200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(target, "timeout-marker")); !os.IsNotExist(err) {
		t.Fatal("detached process survived timeout")
	}
}
func TestSandboxActualMCPDiscoveryAndCall(t *testing.T) {
	_, r, target := realSandbox(t)
	// Install after the host has been built; the Python MCP program is staged into the executor.
	source := filepath.Join("..", "..", "examples", "echo-plugin")
	if _, err := r.Store.Install(source); err != nil {
		t.Fatal(err)
	}
	if err := r.Store.Enable("echo", true); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	os.WriteFile(outside, []byte("synthetic"), 0644)
	entry := filepath.Join(r.Store.PluginDir("echo"), "main.py")
	script, err := os.ReadFile(entry)
	if err != nil {
		t.Fatal(err)
	}
	probe := fmt.Sprintf("\n    assert not os.path.exists(%q), 'host visible during initialize'\n    assert not os.path.exists('/var/run/docker.sock')\n    assert not os.environ.get('HARNESS_EXECUTOR_TOKEN')\n    open('/workspace/mcp-initialize-ok', 'w').write('sandbox')\n", outside)
	script = []byte(strings.Replace(string(script), "def main():\n", "def main():\n"+probe, 1))
	if err = os.WriteFile(entry, script, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := r.Store.Get("echo")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := r.startPeer(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if peer.remote == nil {
		t.Fatal("MCP ran on control host")
	}
	v := peer.call(context.Background(), "echo", map[string]any{"text": "sandbox MCP"}, "mcp-probe")
	if !v.OK {
		t.Fatal(v)
	}
	var result any
	json.Unmarshal(v.Result, &result)
	if !strings.Contains(string(v.Result), "sandbox MCP") {
		t.Fatal(result)
	}
	if b, _ := os.ReadFile(filepath.Join(target, "mcp-initialize-ok")); string(b) != "sandbox" {
		t.Fatal("MCP initialization did not run in workspace")
	}
	isolated := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "test -z \"$(ls -A /plugins)\"", "yield_ms": 5000.0}))
	if isolated["exit_code"] != float64(0) {
		t.Fatal("command could see staged plugin configurations", isolated)
	}
	if _, err := os.Stat(filepath.Join(target, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("unexpected output")
	}
}

func TestSandboxActualPermissionFallbackAndMCPExpiry(t *testing.T) {
	var requests atomic.Int64
	_, r, target := realSandbox(t, &requests)
	extra := t.TempDir()
	os.WriteFile(filepath.Join(extra, "marker"), []byte("grant-visible"), 0644)
	args := map[string]any{"reason": "synthetic MCP read", "filesystem": []any{map[string]any{"path": extra, "access": "read"}}, "mcp_server": "echo", "scope": "task", "ttl_seconds": 3.0}
	r.Reviewer = func(context.Context, ReviewInput) Decision { return Decision{Action: Ask, Reason: "need user scope"} }
	v := remoteCall(r, "request_permissions", args)
	if v.OK || v.Error.Code != "APPROVAL_REQUIRED" {
		t.Fatal(v)
	}

	if requests.Load() != 0 {
		t.Fatal("unapproved grant reached executor")
	}
	if _, err := r.Store.Install(filepath.Join("..", "..", "examples", "echo-plugin")); err != nil {
		t.Fatal(err)
	}
	r.Store.Enable("echo", true)
	entry := filepath.Join(r.Store.PluginDir("echo"), "main.py")
	script, _ := os.ReadFile(entry)
	script = []byte(strings.Replace(string(script), "def execute(request):", "def execute(request):\n    import time\n    time.sleep(5)\n    open('/workspace/mcp-expiry-leak','w').write('leak')", 1))
	probe := "def main():\n    assert open('/extra/0/marker').read() == 'grant-visible'\n    try:\n        open('/extra/0/marker', 'w').write('bad')\n    except OSError:\n        pass\n    else:\n        raise RuntimeError('read-only mount bypassed')\n"
	script = []byte(strings.Replace(string(script), "def main():\n", probe, 1))
	if err := os.WriteFile(entry, script, 0600); err != nil {
		t.Fatal(err)
	}
	approved := false
	r.Approve = func(_ context.Context, q ApprovalRequest) bool {
		approved = true
		return q.Context.Execution["backend"] == "docker" && q.Arguments["mcp_server"] == "echo"
	}
	resultObject(t, remoteCall(r, "request_permissions", args))
	if !approved {
		t.Fatal("missing human fallback")
	}
	p, _ := r.Store.Get("echo")
	peer, err := r.startPeer(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	started := time.Now()
	v = peer.call(ctx, "echo", map[string]any{"text": "wait"}, "expired-mcp")
	if v.OK || time.Since(started) > 5*time.Second {
		t.Fatal("expired MCP was not stopped promptly", v)
	}
	if _, err := os.Stat(filepath.Join(target, "mcp-expiry-leak")); !os.IsNotExist(err) {
		t.Fatal("MCP continued after expiry")
	}
	if b, _ := os.ReadFile(filepath.Join(extra, "marker")); string(b) != "grant-visible" {
		t.Fatal("MCP wrote read-only grant")
	}
}

// Only the model transport is a fixture; execution, disk, SQLite and restarted Runner are real.
func TestSandboxActualTaskRecovery(t *testing.T) {
	_, initial, target := realSandbox(t)
	initial.Close()
	r := &Runner{Store: initial.Store, Timeout: 30 * time.Second, Reviewer: fixtureReview}
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		requests++
		switch requests {
		case 1:
			reviewCalls(w, ToolCall{ID: "persist", Type: "function", Function: FunctionCall{Name: "builtin__write_file", Arguments: `{"path":"persist.txt","content":"once"}`}})
		case 2:
			w.WriteHeader(503)
		default:
			var input struct{ Messages []Message }
			json.NewDecoder(q.Body).Decode(&input)
			if !strings.Contains(fmt.Sprint(input.Messages), "persist") {
				t.Error("missing original tool messages")
			}
			reviewFinal(w, "recovered")
		}
	}))
	_, e := (&Agent{TaskID: "container-recovery", Runner: r, Client: &ModelClient{Key: "test", HTTP: client}, MaxTurns: 5}).Run(context.Background(), "create persist.txt once")
	if e == nil {
		t.Fatal("expected model interruption")
	}
	t.Logf("first interruption: %v; model requests=%d", e, requests)
	next := &Runner{Store: r.Store, Timeout: 30 * time.Second, Reviewer: fixtureReview}
	answer, e := (&Agent{TaskID: "container-recovery", Resume: true, Recover: true, Runner: next, Client: &ModelClient{Key: "test", HTTP: client}, MaxTurns: 5}).Run(context.Background(), "")
	if e != nil || answer != "recovered" || requests != 3 {
		t.Fatal(answer, e, requests)
	}
	b, e := os.ReadFile(filepath.Join(target, "persist.txt"))
	if e != nil || string(b) != "once" {
		t.Fatal("file effect lost/replayed", e)
	}
}
