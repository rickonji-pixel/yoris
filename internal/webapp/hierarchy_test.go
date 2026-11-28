package webapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

func hierarchyObject(t *testing.T, s *Server, method, path string, payload any, code int) map[string]any {
	t.Helper()
	w := request(s, method, path, payload)
	if w.Code != code {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, code, w.Body.String())
	}
	return object(t, w)
}

func hierarchyList(t *testing.T, s *Server, path string) []map[string]any {
	t.Helper()
	w := request(s, "GET", path, nil)
	var rows []map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rows) != nil || rows == nil {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	return rows
}

func TestWebProjectConversation(t *testing.T) {
	s := fixture(t)
	makeProject := func(title string) string {
		return hierarchyObject(t, s, "POST", "/api/projects", map[string]string{"title": title}, 201)["id"].(string)
	}
	a, b := makeProject("项目甲"), makeProject("项目乙")
	bSession := hierarchyObject(t, s, "POST", "/api/sessions", map[string]string{"title": "单独讨论", "project_id": b}, 201)["id"].(string)
	var calls atomic.Int32
	allowed := make(chan struct{})
	release := func() {
		select {
		case <-allowed:
		default:
			close(allowed)
		}
	}
	defer release()
	s.config.Client = &harness.ModelClient{Key: "test", HTTP: &http.Client{Transport: transportFunc(func(q *http.Request) (*http.Response, error) {
		call := calls.Add(1)
		var input struct {
			Messages []harness.Message `json:"messages"`
		}
		if err := json.NewDecoder(q.Body).Decode(&input); err != nil {
			return nil, err
		}
		if call == 1 {
			select {
			case <-allowed:
			case <-q.Context().Done():
				return nil, q.Context().Err()
			}
		}
		answers := []string{"北门交付", "照原计划", "独立回复"}
		if int(call) > len(answers) {
			return nil, fmt.Errorf("unexpected model invocation %d", call)
		}
		// Use protocol messages delivered to the actual HTTP model client.
		hasFirstAnswer := false
		for _, m := range input.Messages {
			if m.Content != nil && m.Role == "assistant" && strings.Contains(*m.Content, answers[0]) {
				hasFirstAnswer = true
			}
		}
		if call == 2 && !hasFirstAnswer {
			t.Error("follow-up lost previous assistant answer")
		}
		if call == 3 && hasFirstAnswer {
			t.Error("unrelated project received previous answer")
		}
		response := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, answers[call-1])
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response))}, nil
	})}}
	payload := map[string]string{"mode": "agent", "goal": "交付地点定在哪里？", "client_request_id": randomID(), "project_id": a}
	post := func(server *Server, p any) map[string]any {
		return hierarchyObject(t, server, "POST", "/api/runs", p, 202)
	}
	first := post(s, payload)
	id, session := first["task_id"].(string), first["session_id"].(string)
	if first["id"] != id || first["project_id"] != a || session == "" || session == id || first["replay"] != false {
		t.Fatal(first)
	}
	replay := post(s, payload)
	if replay["id"] != id || replay["session_id"] != session || replay["replay"] != true {
		t.Fatal(replay)
	}

	crossScope := "?project_id=" + b + "&session_id=" + session
	for _, path := range []string{"/api/tasks", "/api/runs", "/api/runs/" + id} {
		hierarchyObject(t, s, "GET", path+crossScope, nil, 404)
	}
	hierarchyObject(t, s, "POST", "/api/runs/"+id+"/cancel", map[string]string{"project_id": b}, 404)
	hierarchyObject(t, s, "POST", "/api/task-controls", map[string]string{"project_id": b, "task_id": id, "decision": "cancel"}, 404)
	hierarchyObject(t, s, "POST", "/api/runs", map[string]string{"project_id": b, "session_id": session, "resume_id": id, "mode": "agent"}, 404)
	hierarchyObject(t, s, "POST", "/api/runs", map[string]string{"project_id": a, "session_id": session, "mode": "agent", "goal": "还在运行"}, 409)
	hierarchyObject(t, s, "POST", "/api/runs", map[string]string{"project_id": a, "mode": "agent", "client_request_id": payload["client_request_id"], "goal": "different"}, 409)
	if history := hierarchyList(t, s, "/api/tasks?project_id="+b); len(history) != 0 {
		t.Fatal(history)
	}
	if live := hierarchyObject(t, s, "GET", "/api/runs?project_id="+b, nil, 200); len(live["tasks"].([]any)) != 0 || live["active_id"] != "" {
		t.Fatal(live)
	}
	if sessions := hierarchyList(t, s, "/api/sessions?project_id="+a); len(sessions) != 1 || sessions[0]["id"] != session {
		t.Fatal(sessions)
	}

	release()
	finished := func(v map[string]any) bool { return v["done"] == true }
	if result := await(t, s, id, finished); result["final"] != "北门交付" {
		t.Fatal(result)
	}
	// Restart with a new token and an empty live run cache.
	s.Close()
	restarted, err := New(context.Background(), s.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	client := restarted.config.Client
	restarted.config.Client = nil
	if replay := post(restarted, payload); replay["id"] != id || replay["replay"] != true {
		t.Fatal(replay)
	}
	hierarchyObject(t, restarted, "POST", "/api/runs", map[string]string{"mode": "agent", "project_id": a, "goal": "新任务需要模型", "client_request_id": randomID()}, 400)
	restarted.config.Client = client
	if v := post(restarted, payload); v["replay"] != true || v["task_id"] != id {
		t.Fatal(v)
	}
	if v := hierarchyObject(t, restarted, "GET", "/api/runs/"+id+"?project_id="+a+"&after=3", nil, 200); v["final"] != "北门交付" || v["persisted"] != true || v["next"] != float64(3) {
		t.Fatal(v)
	}
	second := post(restarted, map[string]string{"project_id": a, "session_id": session, "mode": "agent", "goal": "按刚才的地点继续"})
	if result := await(t, restarted, second["id"].(string), finished); result["final"] != "照原计划" {
		t.Fatal(result)
	}
	other := post(restarted, map[string]string{"project_id": b, "session_id": bSession, "mode": "agent", "goal": "另一件事"})
	if result := await(t, restarted, other["id"].(string), finished); result["final"] != "独立回复" {
		t.Fatal(result)
	}
	history := hierarchyList(t, restarted, "/api/tasks?project_id="+a+"&session_id="+session)
	if len(history) != 2 || history[0]["id"] != id || history[1]["id"] != second["id"] || history[0]["final"] != "北门交付" || history[1]["goal"] != "按刚才的地点继续" || calls.Load() != 3 {
		t.Fatal(history, calls.Load())
	}
}

func TestFailedWorkerStartReleasesSession(t *testing.T) {
	s := fixture(t)
	s.config.Client = &harness.ModelClient{Key: "test"}
	// Prevent the worker from acquiring its execution lock after durable submission.
	path := filepath.Join(s.config.Store.Home, "tasks")
	if err := os.WriteFile(path, []byte("startup failure fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	first := hierarchyObject(t, s, "POST", "/api/runs", map[string]string{"mode": "agent", "goal": "first"}, 202)
	waitFailed := func(v map[string]any) bool { return v["done"] == true }
	if row := await(t, s, first["id"].(string), waitFailed); row["status"] != "failed" {
		t.Fatal(row)
	}
	second := hierarchyObject(t, s, "POST", "/api/runs", map[string]string{"mode": "agent", "session_id": first["session_id"].(string), "goal": "second"}, 202)
	if row := await(t, s, second["id"].(string), waitFailed); row["status"] != "failed" {
		t.Fatal(row)
	}
}

func TestWebResumeSubmissionBeforeFirstCheckpoint(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		t.Run(fmt.Sprintf("claimed=%v", claimed), func(t *testing.T) {
			s := fixture(t)
			project := hierarchyObject(t, s, "POST", "/api/projects", map[string]string{"title": "待恢复"}, 201)["id"].(string)
			id, key, goal := randomID(), randomID(), "恢复原任务"
			// Recreate the committed states on either side of Claim, before any
			// model request or checkpoint write. No worker from that process survives.
			if taskID, replay, err := s.db.Submit(project, "", id, key, goal); err != nil || replay || taskID != id {
				t.Fatal(taskID, replay, err)
			}
			task, err := s.db.Task(id)
			if err != nil {
				t.Fatal(err)
			}
			session := task.SessionID
			if session == id {
				t.Fatal("implicit session needs its own ID")
			}
			if claimed {
				err := s.db.Claim(harness.TaskState{Version: 3, ID: id, SessionID: session, Status: "queued", Goal: goal}, "dead-owner")
				if err != nil {
					t.Fatal(err)
				}
			}
			s.Close()
			cfg := s.config
			var calls atomic.Int32
			cfg.Client = &harness.ModelClient{Key: "test", HTTP: &http.Client{Transport: transportFunc(func(q *http.Request) (*http.Response, error) {
				calls.Add(1)
				answer := `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"已恢复"}}]}`
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(answer))}, nil
			})}}
			restarted, err := New(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			ack := hierarchyObject(t, restarted, "POST", "/api/runs", map[string]string{"mode": "agent", "client_request_id": key, "project_id": project, "goal": goal}, 202)
			if ack["replay"] != true || ack["task_id"] != id || calls.Load() != 0 {
				t.Fatal(ack, calls.Load())
			}
			hierarchyObject(t, restarted, "POST", "/api/runs", map[string]string{"mode": "agent", "project_id": project, "session_id": session, "goal": "重复创建新任务"}, 409)
			worker := hierarchyObject(t, restarted, "POST", "/api/runs", map[string]string{"mode": "agent", "project_id": project, "session_id": session, "resume_id": id}, 202)
			if worker["task_id"] != id {
				t.Fatal(worker)
			}
			row := await(t, restarted, worker["id"].(string), func(r map[string]any) bool { return r["done"] == true })
			if row["status"] != "completed" || row["final"] != "已恢复" || calls.Load() != 1 {
				t.Fatal(row, calls.Load())
			}
			rows := hierarchyList(t, restarted, "/api/tasks?project_id="+project+"&session_id="+session)
			if len(rows) != 1 || rows[0]["id"] != id || rows[0]["final"] != "已恢复" {
				t.Fatal(rows)
			}
		})
	}
}

func TestTaskHistoryPagination(t *testing.T) {
	s := fixture(t)
	project := hierarchyObject(t, s, "POST", "/api/projects", map[string]string{"title": "历史分页"}, 201)["id"].(string)
	other := hierarchyObject(t, s, "POST", "/api/projects", map[string]string{"title": "其他"}, 201)["id"].(string)
	session := hierarchyObject(t, s, "POST", "/api/sessions", map[string]string{"title": "分页", "project_id": project}, 201)["id"].(string)
	var ids []string
	for i := 0; i < 5; i++ {
		id := randomID()
		if _, _, err := s.db.Submit(project, session, id, randomID(), fmt.Sprintf("消息 %d", i)); err != nil {
			t.Fatal(err)
		}
		if err := s.db.FailQueued(id, "模拟已完成的提交"); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	base := "/api/tasks?project_id=" + project + "&session_id=" + session
	page := func(path string, want []string, next string) {
		t.Helper()
		w := request(s, "GET", path, nil)
		var rows []map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != len(want) || w.Header().Get("X-Next-Cursor") != next {
			t.Fatalf("page %s: %d rows=%v next=%q", path, w.Code, rows, w.Header().Get("X-Next-Cursor"))
		}
		for i, id := range want {
			if rows[i]["id"] != id {
				t.Fatal(rows, want)
			}
		}
	}
	page(base+"&limit=2", ids[3:], ids[3])
	page(base+"&limit=2&before="+ids[3], ids[1:3], ids[1])
	page(base+"&limit=2&before="+ids[1], ids[:1], "")
	page("/api/tasks?project_id="+project+"&limit=2&before="+ids[3], ids[1:3], ids[1])
	hierarchyObject(t, s, "GET", "/api/tasks?project_id="+other+"&before="+ids[3], nil, 404)
	hierarchyObject(t, s, "GET", base+"&limit=101", nil, 400)
}
