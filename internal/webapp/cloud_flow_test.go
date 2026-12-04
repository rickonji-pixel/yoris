package webapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskworker"
	"github.com/go-sql-driver/mysql"
)

// Queue consumers see all tasks; use a sibling database per integration test.
func isolateCloudFlowDB(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires a disposable MySQL server")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	name := fmt.Sprintf("qa_web_flow_%d", time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	})
	cfg.DBName = name
	t.Setenv("HARNESS_MYSQL_DSN", cfg.FormatDSN())
	t.Setenv("HARNESS_REDIS_URL", "")
	config := filepath.Join(t.TempDir(), "service.json")
	if err = os.WriteFile(config, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_CONFIG", config)
}

// With COS disabled, independent ingress processes share the persistent volume.
func secondIngress(t *testing.T, first *Server) *Server {
	t.Helper()
	cfg := first.config
	var err error
	cfg.Store, err = harness.NewStore(cfg.Store.Workspace, cfg.Store.Home)
	if err != nil {
		t.Fatal(err)
	}
	next, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	return next
}

// v5 retains coordinate-based reads and project isolation, not keyword search.
func TestMySQLProjectHistoryRead(t *testing.T) {
	isolateCloudFlowDB(t)
	s := fixture(t)
	create := func(title string) string {
		return hierarchyObject(t, s, "POST", "/api/projects", map[string]string{"title": title}, 201)["id"].(string)
	}
	a, b := create("资料甲"), create("资料乙")
	const first = "北门交付，复购率分母按首购已支付用户。"
	long := strings.Repeat("核实后的明细。", 230) + first
	var source string
	s.config.Client = &harness.ModelClient{Key: "test", HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		var input struct {
			Messages []harness.Message `json:"messages"`
			Tools    []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			return nil, err
		}
		for _, def := range input.Tools {
			if def.Function.Name == "builtin__history_search" {
				t.Error("disabled keyword search exposed to model")
			}
		}
		last := input.Messages[len(input.Messages)-1]
		reply := map[string]any{"role": "assistant"}
		finish := "stop"
		call := func(name, id string, args any) {
			bytes, _ := json.Marshal(args)
			finish = "tool_calls"
			reply["tool_calls"] = []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "builtin__" + name, "arguments": string(bytes)}}}
		}
		switch {
		case last.Role == "user" && strings.Contains(*last.Content, "记下口径"):
			reply["content"] = long
		case last.Role == "user" && strings.Contains(*last.Content, "另一项目"):
			reply["content"] = "另一份独立材料"
		case last.Role == "user":
			call("history_read", "read-first", map[string]any{"task_id": source, "position": 0, "step": 1, "offset": 0})
		case last.ToolCallID == "read-first":
			var response struct {
				OK     bool               `json:"ok"`
				Result taskdb.HistoryPage `json:"result"`
			}
			if err := json.Unmarshal([]byte(*last.Content), &response); err != nil || !response.OK || !response.Result.More || response.Result.Next != 1200 {
				return nil, fmt.Errorf("unexpected first history page: %s", *last.Content)
			}
			call("history_read", "read", map[string]any{"task_id": source, "position": 0, "step": 1, "offset": response.Result.Next})
		case last.ToolCallID == "read":
			var response struct {
				OK     bool               `json:"ok"`
				Result taskdb.HistoryPage `json:"result"`
			}
			if err := json.Unmarshal([]byte(*last.Content), &response); err != nil || !response.OK || !strings.Contains(response.Result.Text, first) {
				return nil, fmt.Errorf("source mismatch %s", *last.Content)
			}
			reply["content"] = "依据原话，分母为首购已支付用户。"
		default:
			return nil, fmt.Errorf("unexpected message")
		}
		data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": reply, "finish_reason": finish}}})
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})}}
	run := func(project, goal string) (string, string) {
		row := hierarchyObject(t, s, "POST", "/api/runs", map[string]string{"project_id": project, "goal": goal, "mode": "agent"}, 202)
		id := row["id"].(string)
		workerCtx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- taskworker.Run(workerCtx, s.db, taskworker.Config{
				ID: "history-test", Slots: 1, Poll: 10 * time.Millisecond, Lease: 5 * time.Second, Timeout: s.config.Timeout,
				Store: s.config.Store, Client: s.config.Client, Reviewer: s.config.Reviewer,
			})
		}()
		defer func() {
			stop()
			if e := <-done; e != nil {
				t.Error(e)
			}
		}()
		end := await(t, s, id, func(v map[string]any) bool { return v["done"] == true })
		if end["status"] != "completed" {
			t.Fatalf("failed run: %+v", end)
		}
		return id, end["final"].(string)
	}
	source, _ = run(a, "记下口径。")
	outside, _ := run(b, "另一项目。")
	// Restart with a fresh server object and the same durable volume.
	// Cold storage reconstruction is exercised by sessionpersist tests with COS.
	cfg := s.config
	s.Close()
	cfg.Store, _ = harness.NewStore(cfg.Store.Workspace, cfg.Store.Home)
	var err error
	s, err = New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	reader, answer := run(a, "新开会话查一下之前是怎么定义的。")
	if answer != "依据原话，分母为首购已支付用户。" {
		t.Fatal(answer)
	}
	saved := hierarchyList(t, s, "/api/tasks?project_id="+a)
	if len(saved) != 2 {
		t.Fatal(saved)
	}
	for _, row := range saved {
		if _, ok := row["archive_status"]; ok {
			t.Fatal("MySQL task reported a SQLite archive status", row)
		}
	}
	drain := hierarchyObject(t, s, "GET", "/api/drain", nil, 200)
	if missing, ok := drain["missing_checkpoints"].(float64); !ok || drain["unarchived_tasks"] != missing {
		t.Fatal(drain)
	}
	db, err := taskdb.Open(cfg.Store.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var lastSeq int64
	if err = db.QueryRow("SELECT last_seq FROM tasks WHERE id=?", reader).Scan(&lastSeq); err != nil || lastSeq < 5 {
		t.Fatal(lastSeq, err)
	}
	ref := taskdb.Citation{TaskID: source, Step: 1, Position: 0}
	if _, err = db.ReadProjectHistory(context.Background(), outside, ref, 0); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("foreign citation: %v", err)
	}
	hits, err := db.SearchProjectHistory(context.Background(), outside, "复购率")
	if err == nil || !strings.Contains(err.Error(), "尚未配置") || len(hits) != 0 {
		t.Fatal(hits, err)
	}
	page, err := db.ReadProjectHistory(context.Background(), reader, ref, 0)
	if err != nil || !page.More || page.Next != 1200 {
		t.Fatal(page, err)
	}
}

// Two ingress processes can submit, observe, approve and cancel the same task
// before either has a model client or a local run object.
func TestMySQLRemoteTaskControls(t *testing.T) {
	isolateCloudFlowDB(t)
	a := fixture(t)
	b := secondIngress(t, a)
	a.config.Client, b.config.Client = nil, nil
	submit := func(s *Server, req map[string]string) map[string]any {
		return hierarchyObject(t, s, "POST", "/api/runs", req, 202)
	}
	goal := map[string]string{"mode": "agent", "client_request_id": randomID(), "goal": "remote control test"}
	start := submit(a, goal)
	id, session := start["id"].(string), start["session_id"].(string)
	if x := submit(b, goal); x["id"] != id || x["replay"] != true {
		t.Fatal(x)
	}
	if x := submit(b, map[string]string{"mode": "agent", "session_id": session, "client_request_id": randomID(), "goal": "additional guidance"}); x["task_id"] != id {
		t.Fatal(x)
	}
	path := "/api/runs/" + id
	if x := hierarchyObject(t, b, "GET", path, nil, 200); x["done"] != false || x["status"] != "queued" {
		t.Fatal(x)
	}
	list := hierarchyObject(t, b, "GET", "/api/runs?session_id="+session, nil, 200)
	if list["active_id"] != id {
		t.Fatal(list)
	}
	lease, e := a.db.ClaimNext(context.Background(), "control-test", 10*time.Second)
	if e != nil || lease.TaskID != id {
		t.Fatal(lease, e)
	}
	c := taskdb.Control{ID: randomID(), TaskID: id, Kind: "approval", Step: 1, Binding: "frozen", Payload: json.RawMessage(`{"call_id":"test","tool":"reports__save","reason":"approval needed"}`)}
	if e = a.db.Request(c); e != nil {
		t.Fatal(e)
	}
	snapshot := hierarchyObject(t, b, "GET", path, nil, 200)
	if snapshot["status"] != "waiting_approval" || snapshot["pending"].(map[string]any)["id"] != c.ID {
		t.Fatal(snapshot)
	}
	hierarchyObject(t, b, "POST", path+"/approve", map[string]any{"approve": true, "approval_id": c.ID}, 200)
	got, e := a.db.Control(c.ID)
	if e != nil || got.Decision != "approve" {
		t.Fatal(got, e)
	}
	hierarchyObject(t, b, "POST", path+"/approve", map[string]any{"approve": false, "approval_id": c.ID}, 409)
	hierarchyObject(t, b, "POST", path+"/cancel", map[string]string{}, 200)
	yes, e := a.db.Cancelled(id)
	if e != nil || !yes {
		t.Fatal(yes, e)
	}
	if e = a.db.FailLease(context.Background(), lease, "test teardown"); e != nil {
		t.Fatal(e)
	}
	if x := hierarchyObject(t, b, "GET", path, nil, 200); x["done"] != true || x["status"] != "cancelled" {
		t.Fatal(x)
	}
}

func TestMySQLWorkerApprovalFromSecondIngress(t *testing.T) {
	isolateCloudFlowDB(t)
	a := fixture(t)
	b := secondIngress(t, a)
	answer := &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Messages []harness.Message `json:"messages"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		res := `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"save","tool_calls":[{"id":"save","type":"function","function":{"name":"reports__save","arguments":"{\"filename\":\"worker.md\",\"content\":\"approved output\"}"}}]}}]}`
		if body.Messages[len(body.Messages)-1].Role == "tool" {
			res = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"saved"}}]}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(res))}, nil
	})}
	row := hierarchyObject(t, a, "POST", "/api/runs", map[string]any{"mode": "agent", "goal": "save a report after approval"}, 202)
	id := row["id"].(string)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- taskworker.Run(ctx, a.db, taskworker.Config{ID: "report", Slots: 1, Poll: 10 * time.Millisecond, Lease: 4 * time.Second, Timeout: 2 * time.Second, Store: a.config.Store, Client: &harness.ModelClient{Key: "test", HTTP: answer}, Reviewer: a.config.Reviewer})
	}()
	defer func() {
		stop()
		if e := <-done; e != nil {
			t.Error(e)
		}
	}()
	pending := await(t, b, id, func(x map[string]any) bool { return x["pending"] != nil })
	if pending["status"] != "waiting_approval" || pending["done"] != false {
		t.Fatal(pending)
	}
	// A human responds after the worker times out and releases its slot.
	// The other ingress must still display and accept the pending approval.
	await(t, b, id, func(x map[string]any) bool {
		task, err := a.db.Task(id)
		return err == nil && task.Owner == "" && x["status"] == "waiting_approval" && x["done"] == false
	})
	hierarchyObject(t, b, "POST", "/api/runs/"+id+"/approve", map[string]any{"approval_id": pending["pending"].(map[string]any)["id"], "approve": true}, 200)
	final := await(t, b, id, func(x map[string]any) bool { return x["done"] == true })
	if final["status"] != "completed" || final["final"] != "saved" {
		t.Fatal(final)
	}
	data, err := os.ReadFile(filepath.Join(a.config.Store.Workspace, "outputs", "reports", "worker.md"))
	if err != nil || !strings.Contains(string(data), "approved output") {
		t.Fatal(string(data), err)
	}
}
