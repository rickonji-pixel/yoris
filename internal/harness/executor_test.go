package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sandbox"
)

func testExecutor(t *testing.T, workspace string, commands bool) (*Executor, *httptest.Server) {
	t.Helper()
	token := strings.Repeat("t", 32)
	e, err := NewExecutor(ExecutorConfig{Backend: "trusted-host", Workspace: workspace, ID: "test-executor", Token: token, AllowCommands: commands})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(e)
	t.Cleanup(func() { server.Close(); e.Close() })
	t.Setenv("HARNESS_EXECUTOR_URL", server.URL)
	t.Setenv("HARNESS_EXECUTOR_ID", "test-executor")
	t.Setenv("HARNESS_EXECUTOR_TOKEN", token)
	return e, server
}
func remoteCall(r *Runner, name string, args map[string]any) Response {
	return r.Call(context.Background(), Binding{PluginID: "builtin", Tool: Tool{Name: name}}, args, sandbox.NewRequestID())
}
func resultObject(t *testing.T, v Response) map[string]any {
	t.Helper()
	if !v.OK {
		t.Fatalf("tool failed: %+v; response=%+v", v.Error, v)
	}
	var out map[string]any
	if err := json.Unmarshal(v.Result, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
func TestExecutorCodingWorkflowAndBoundaries(t *testing.T) {
	target := t.TempDir()
	testExecutor(t, target, true)
	s, _ := NewStore(t.TempDir(), "")
	reviews := 0
	r := &Runner{Store: s, Reviewer: func(_ context.Context, in ReviewInput) Decision {
		reviews++
		if in.Workspace != target {
			t.Fatal(in.Workspace)
		}
		return Decision{Action: Allow}
	}}
	defer r.Close()
	resultObject(t, remoteCall(r, "mkdir", map[string]any{"path": "src"}))
	resultObject(t, remoteCall(r, "write_file", map[string]any{"path": "src/main.py", "content": "print(1 + 1)\n# needle\n"}))
	match := resultObject(t, remoteCall(r, "grep", map[string]any{"path": ".", "query": "^# nee.*", "regex": true}))
	if !strings.Contains(string(mustJSON(match)), `"line":2`) {
		t.Fatal(match)
	}
	resultObject(t, remoteCall(r, "edit_file", map[string]any{"path": "src/main.py", "old_text": "1 + 1", "new_text": "2 + 3"}))
	if v := remoteCall(r, "edit_file", map[string]any{"path": "src/main.py", "old_text": "not-present", "new_text": "oops"}); v.OK {
		t.Fatal("stale edit accepted")
	}
	read := resultObject(t, remoteCall(r, "read_file", map[string]any{"path": "src/main.py", "start_line": 2.0, "max_lines": 1.0}))
	if read["content"] != "# needle\n" {
		t.Fatal(read)
	}
	job := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "python3 src/main.py; test -z \"$HARNESS_EXECUTOR_TOKEN$OPENROUTER_API_KEY\"", "yield_ms": 5000.0}))
	if job["exit_code"] != float64(0) || !strings.Contains(job["output"].(string), "5") {
		t.Fatal(job)
	}
	if reviews != 3 {
		t.Fatal("review count", reviews)
	}
	if _, err := os.Stat(filepath.Join(s.Workspace, "src")); !os.IsNotExist(err) {
		t.Fatal("server workspace accessed")
	}
	os.Symlink(t.TempDir(), filepath.Join(target, "escape"))
	for _, p := range []string{"../x", "/tmp/x", ".secrets/key", "escape/x"} {
		if v := remoteCall(r, "write_file", map[string]any{"path": p, "content": "bad"}); v.OK {
			t.Fatal(p)
		}
	}
	if v := remoteCall(r, "write_file", map[string]any{"path": "src/main.py", "content": "bad"}); v.OK {
		t.Fatal("overwritten")
	}
	if v := remoteCall(r, "grep", map[string]any{"path": ".", "query": "[", "regex": true}); v.OK {
		t.Fatal("invalid regex accepted")
	}
}
func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
func TestExecutorAuthProtocolAndNoFallback(t *testing.T) {
	e, server := testExecutor(t, t.TempDir(), false)
	for _, body := range []string{`{}`, `{"workspace":"/tmp"}`} {
		req := httptest.NewRequest("POST", "/v1/call", strings.NewReader(body))
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		if w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	raw := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/call", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req)
		return w
	}
	if w := raw(strings.Repeat("x", 512*1024+1)); w.Code != 413 {
		t.Fatal(w.Code)
	}
	q := sandbox.CallRequest{Version: 1, RequestID: sandbox.NewRequestID(), Identity: e.Info().Identity, Instance: e.Info().Instance, CallID: "test", Tool: "write_file", Arguments: map[string]any{"path": "once", "content": "ok"}}
	forged := strings.TrimSuffix(string(mustJSON(q)), "}") + `,"workspace":"/tmp","approved":true}`
	if w := raw(forged); w.Code != 400 {
		t.Fatal(w.Body.String())
	}
	q.Identity = "wrong"
	if w := raw(string(mustJSON(q))); !strings.Contains(w.Body.String(), "EXECUTOR_CHANGED") {
		t.Fatal(w.Body.String())
	}
	q.Identity = e.Info().Identity
	if w := raw(string(mustJSON(q))); !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatal(w.Body.String())
	}
	if w := raw(string(mustJSON(q))); !strings.Contains(w.Body.String(), "DUPLICATE_REQUEST") {
		t.Fatal(w.Body.String())
	}
	s, _ := NewStore(t.TempDir(), "")
	r := &Runner{Store: s}
	defer r.Close()
	bindings, err := r.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bindings["builtin__exec_command"]; ok {
		t.Fatal("disabled commands advertised")
	}
	if v := remoteCall(r, "exec_command", map[string]any{"command": "true"}); v.OK {
		t.Fatal("disabled command ran")
	}
	server.Close()
	v := remoteCall(r, "write_file", map[string]any{"path": "no-fallback", "content": "bad"})
	if v.OK || !v.EffectsUnknown {
		t.Fatal(v)
	}
	if _, err := os.Stat(filepath.Join(s.Workspace, "no-fallback")); !os.IsNotExist(err) {
		t.Fatal("fallback")
	}
	for _, url := range []string{"http://example.com", "http://localhost:8770", "https://user:pass@example.com", "https://example.com?x=y"} {
		if validExecutorURL(url) == nil {
			t.Fatal(url)
		}
	}
}
func TestExecutorCommandStopTimeoutOutputAndCancel(t *testing.T) {
	testExecutor(t, t.TempDir(), true)
	s, _ := NewStore(t.TempDir(), "")
	r := &Runner{Store: s, Reviewer: func(context.Context, ReviewInput) Decision { return Decision{Action: Allow} }}
	defer r.Close()
	job := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "printf first; sleep 20; printf should-not-appear", "yield_ms": 0.0}))
	id := job["job_id"]
	stopped := resultObject(t, remoteCall(r, "stop_command", map[string]any{"job_id": id}))
	if stopped["running"] != false {
		t.Fatal(stopped)
	}
	polled := resultObject(t, remoteCall(r, "poll_command", map[string]any{"job_id": id, "cursor": stopped["next_cursor"]}))
	if polled["output"] != "" {
		t.Fatal(polled)
	}
	timed := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "sleep 20", "timeout_seconds": 1.0, "yield_ms": 3000.0}))
	if timed["running"] != false || timed["exit_code"] == float64(0) {
		t.Fatal(timed)
	}
	large := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "python3 -c 'print(\"x\" * 400000)'", "yield_ms": 5000.0}))
	if large["truncated"] != true || large["running"] != false {
		t.Fatal(large)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	v := r.Call(ctx, Binding{PluginID: "builtin", Tool: Tool{Name: "exec_command"}}, map[string]any{"command": "sleep 20", "yield_ms": 5000.0}, "cancelled")
	if v.OK || !v.EffectsUnknown {
		t.Fatal(v)
	}
}
func TestExecutorLostResponseAndDurableReplay(t *testing.T) {
	e, server := testExecutor(t, t.TempDir(), false)
	lost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/call" {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, r)
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		e.ServeHTTP(w, r)
	}))
	defer lost.Close()
	t.Setenv("HARNESS_EXECUTOR_URL", lost.URL)
	s, _ := NewStore(t.TempDir(), "")
	disk, err := OpenTask(s, "lost", false)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	r := &Runner{Store: s, checkpoint: disk}
	v := remoteCall(r, "write_file", map[string]any{"path": "written", "content": "once"})
	if v.OK || !v.EffectsUnknown || disk.Blocked() == nil {
		t.Fatal(v, disk.State)
	}
	b, _ := os.ReadFile(filepath.Join(e.Info().Workspace, "written"))
	if string(b) != "once" {
		t.Fatal("write did not happen")
	}
	// A new record with a durable result must be replayed without another HTTP request.
	t.Setenv("HARNESS_EXECUTOR_URL", server.URL)
	r2 := &Runner{Store: s, checkpoint: disk}
	defer r2.Close()
	bnd := Binding{PluginID: "builtin", Tool: Tool{Name: "write_file"}}
	args := map[string]any{"path": "durable", "content": "kept"}
	v = r2.Call(context.Background(), bnd, args, "same")
	if !v.OK {
		t.Fatal(v)
	}
	if err := os.Remove(filepath.Join(e.Info().Workspace, "durable")); err != nil {
		t.Fatal(err)
	}
	v = r2.Call(context.Background(), bnd, args, "same")
	if !v.OK {
		t.Fatal(v)
	}
	if _, err := os.Stat(filepath.Join(e.Info().Workspace, "durable")); !os.IsNotExist(err) {
		t.Fatal("durable result executed twice")
	}
}

func TestExecutorBindingChangeAndReviewDenial(t *testing.T) {
	e, server := testExecutor(t, t.TempDir(), true)
	s, _ := NewStore(t.TempDir(), "")
	r := &Runner{Store: s, Reviewer: func(context.Context, ReviewInput) Decision { return Decision{Action: Deny} }}
	defer r.Close()
	if err := r.connectExecutor(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := signature(r.executorBinding())
	_ = server
	if v := remoteCall(r, "exec_command", map[string]any{"command": "touch denied"}); v.OK || v.Error.Code != "REVIEW_DENIED" {
		t.Fatal(v)
	}
	if _, err := os.Stat(filepath.Join(e.Info().Workspace, "denied")); !os.IsNotExist(err) {
		t.Fatal("review bypass")
	}
	if v := remoteCall(r, "write_file", map[string]any{"path": "decimal", "content": "one\ntwo\n"}); !v.OK {
		t.Fatal(v)
	}
	resultObject(t, remoteCall(r, "read_file", map[string]any{"path": "decimal", "start_line": json.Number("1.0"), "max_lines": json.Number("1e0")}))
	// Same endpoint, same executor ID, different workspace/instance: old binding must fail.
	replacement, err := NewExecutor(ExecutorConfig{Backend: "trusted-host", Workspace: t.TempDir(), ID: e.Info().ID, Token: strings.Repeat("t", 32), AllowCommands: true})
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	var selected atomic.Pointer[Executor]
	selected.Store(e)
	routed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { selected.Load().ServeHTTP(w, q) }))
	defer routed.Close()
	r.executor.endpoint = routed.URL
	before = signature(r.executorBinding())
	t.Setenv("HARNESS_EXECUTOR_URL", routed.URL)
	selected.Store(replacement)
	v := remoteCall(r, "write_file", map[string]any{"path": "changed", "content": "no"})
	if v.OK || v.Error.Code != "EXECUTOR_CHANGED" {
		t.Fatal(v)
	}
	fresh := &Runner{Store: s}
	defer fresh.Close()
	if err := fresh.connectExecutor(context.Background()); err != nil {
		t.Fatal(err)
	}
	if before == signature(fresh.executorBinding()) {
		t.Fatal("recovery signature ignored target change")
	}
}
func TestExecutorTaskCleanupKillsChildren(t *testing.T) {
	e, _ := testExecutor(t, t.TempDir(), true)
	s, _ := NewStore(t.TempDir(), "")
	r := &Runner{Store: s, cleanupCommands: true, Reviewer: func(context.Context, ReviewInput) Decision { return Decision{Action: Allow} }}
	job := resultObject(t, remoteCall(r, "exec_command", map[string]any{"command": "(sleep 1; echo leaked > child-marker) & wait", "yield_ms": 0.0}))
	r.Close()
	polled := resultObject(t, remoteCall(r, "poll_command", map[string]any{"job_id": job["job_id"]}))
	if polled["running"] != false {
		t.Fatal("command not reaped", polled)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(e.Info().Workspace, "child-marker")); !os.IsNotExist(err) {
		t.Fatal("child escaped process-group cleanup")
	}
}

func TestAgentCodingToolsAndTargetBoundResume(t *testing.T) {
	target := t.TempDir()
	testExecutor(t, target, true)
	s, _ := NewStore(t.TempDir(), "")
	calls := []struct {
		name string
		args map[string]any
	}{
		{"write_file", map[string]any{"path": "calc.py", "content": "value = 2 - 3\nassert value == 5\nprint('PASS')\n"}},
		{"exec_command", map[string]any{"command": "python3 calc.py", "yield_ms": 5000}},
		{"edit_file", map[string]any{"path": "calc.py", "old_text": "2 - 3", "new_text": "2 + 3"}},
		{"exec_command", map[string]any{"command": "python3 calc.py", "yield_ms": 5000}},
	}
	step := 0
	model := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var request struct {
			Messages []Message `json:"messages"`
		}
		json.NewDecoder(q.Body).Decode(&request)
		if step == 2 || step == 4 {
			last := request.Messages[len(request.Messages)-1]
			if last.Content == nil {
				t.Error("missing tool result")
			} else {
				var response Response
				json.Unmarshal([]byte(*last.Content), &response)
				var result map[string]any
				json.Unmarshal(response.Result, &result)
				exit := result["exit_code"]
				if (step == 2 && exit == float64(0)) || (step == 4 && exit != float64(0)) {
					t.Error("wrong test outcome", result)
				}
			}
		}
		if step == len(calls) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"fixed and tested"}}]}`))
			return
		}
		call := calls[step]
		step++
		reviewCalls(w, ToolCall{ID: sandbox.NewRequestID(), Type: "function", Function: FunctionCall{Name: "builtin__" + call.name, Arguments: string(mustJSON(call.args))}})
	}))}
	r := &Runner{Store: s, Reviewer: func(context.Context, ReviewInput) Decision { return Decision{Action: Allow} }}
	answer, err := (&Agent{TaskID: "coding", Client: model, Runner: r}).Run(context.Background(), "Fix the synthetic arithmetic bug and run its test")
	if err != nil || answer != "fixed and tested" {
		t.Fatal(answer, err)
	}
	b, _ := os.ReadFile(filepath.Join(target, "calc.py"))
	if !strings.Contains(string(b), "2 + 3") {
		t.Fatal(string(b))
	}
	// A different live executor must not resume a persisted task even when its model is unchanged.
	testExecutor(t, t.TempDir(), true)
	_, err = (&Agent{TaskID: "coding", Resume: true, Client: model, Runner: &Runner{Store: s}}).Run(context.Background(), "ignored on resume")
	if err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatal("target change did not block recovery", err)
	}
}
