package webapp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

func TestWebRestartResumeAndPrivateState(t *testing.T) {
	s := fixture(t)
	token := strings.Repeat("x", 32)
	executor, err := harness.NewExecutor(harness.ExecutorConfig{Backend: "trusted-host", Workspace: s.config.Store.Workspace, ID: "web-test", Token: token})
	if err != nil {
		t.Fatal(err)
	}
	defer executor.Close()
	endpoint := httptest.NewServer(executor)
	defer endpoint.Close()
	t.Setenv("HARNESS_EXECUTOR_URL", endpoint.URL)
	t.Setenv("HARNESS_EXECUTOR_TOKEN", token)
	t.Setenv("HARNESS_EXECUTOR_ID", "web-test")
	calls := 0
	client := &harness.ModelClient{Key: "test", HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		body, _ := io.ReadAll(r.Body)
		answer := `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"recovered"}}]}`
		if calls == 1 {
			answer = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","reasoning":"private-thought","reasoning_content":"private-compatible-thought","tool_calls":[{"id":"write","type":"function","function":{"name":"builtin__write_file","arguments":"{\"path\":\"once.txt\",\"content\":\"persisted\"}"}}]}}]}`
		}
		if calls == 2 {
			return nil, fmt.Errorf("synthetic model interruption")
		}
		if calls == 3 && (!strings.Contains(string(body), "private-thought") || !strings.Contains(string(body), "tool_call_id") || !strings.Contains(string(body), "private-compatible-thought")) {
			t.Error("context not restored")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(answer))}, nil
	})}}
	s.config.Client = client
	w := request(s, "POST", "/api/runs", map[string]any{"mode": "agent", "goal": "create once.txt"})
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	id := object(t, w)["id"].(string)
	await(t, s, id, func(v map[string]any) bool { return v["done"] == true })
	s.Close()
	restarted, e := New(context.Background(), Config{Store: s.config.Store, Client: client})
	if e != nil {
		t.Fatal(e)
	}
	defer restarted.Close()
	summary := request(restarted, "GET", "/api/tasks", nil)
	if summary.Code != 200 || strings.Contains(summary.Body.String(), "private-thought") {
		t.Fatal(summary.Body.String())
	}
	w = request(restarted, "POST", "/api/runs", map[string]any{"mode": "agent", "resume_id": id})
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	newID := object(t, w)["id"].(string)
	done := await(t, restarted, newID, func(v map[string]any) bool { return v["done"] == true })
	if done["status"] != "completed" || done["final"] != "recovered" || calls != 3 {
		t.Fatal(done, calls)
	}
	b, _ := os.ReadFile(filepath.Join(s.config.Store.Workspace, "once.txt"))
	if string(b) != "persisted" {
		t.Fatal(string(b))
	}
	if _, e := os.Stat(filepath.Join(s.config.Store.Home, "tasks", id, "events.jsonl")); !os.IsNotExist(e) {
		t.Fatal("display events should not be persisted", e)
	}
}

func TestDrainDoesNotClaimUnarchivedStateReady(t *testing.T) {
	s := fixture(t)
	d, e := harness.OpenTask(s.config.Store, "drain-test", false)
	if e != nil {
		t.Fatal(e)
	}
	d.State.Status = "paused"
	d.State.Goal = "synthetic"
	if e = d.Save(); e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	response := request(s, "POST", "/api/drain", nil)
	v := object(t, response)
	if v["ready"] != false || v["draining"] != true || v["unarchived_tasks"] != float64(1) {
		t.Fatal(v)
	}
	if _, e = d.DB.Exec(`UPDATE tasks SET archive_status='archived',archived_revision=reported_revision WHERE id='drain-test'`); e != nil {
		t.Fatal(e)
	}
	d.Close()
	v = object(t, request(s, "GET", "/api/drain", nil))
	if v["ready"] != true {
		t.Fatal(v)
	}
}
