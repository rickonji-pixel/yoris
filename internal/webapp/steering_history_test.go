package webapp

import (
	"fmt"
	"net/url"
	"os"
	"testing"
)

func TestMySQLSteeringVisibleAfterReconnect(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires a disposable MySQL database")
	}
	t.Setenv("HARNESS_MYSQL_DSN", dsn)
	s := fixture(t)
	project := hierarchyObject(t, s, "POST", "/api/projects", map[string]string{"title": "steering transcript"}, 201)["id"].(string)
	first := hierarchyObject(t, s, "POST", "/api/runs", map[string]string{"mode": "agent", "project_id": project, "goal": "原问题"}, 202)
	id, session := first["id"].(string), first["session_id"].(string)
	scope := "?project_id=" + url.QueryEscape(project) + "&session_id=" + url.QueryEscape(session)
	run := "/api/runs/" + id
	for i := 0; i < 6; i++ {
		text := fmt.Sprintf("补充%d", i)
		if i >= 4 {
			text = "相同内容"
		}
		body := map[string]string{"mode": "agent", "project_id": project, "session_id": session, "client_request_id": fmt.Sprintf("%s-r%d", id, i), "goal": text}
		if v := hierarchyObject(t, s, "POST", "/api/runs", body, 202); v["id"] != id {
			t.Fatal(v)
		}
		if i == 5 {
			hierarchyObject(t, s, "POST", "/api/runs", body, 202)
		}
	}
	// Applied messages must remain visible alongside pending ones.
	if _, err := s.db.Exec("UPDATE control_requests SET applied=1 WHERE task_id=? AND kind='steer'", id); err != nil {
		t.Fatal(err)
	}
	check := func(page map[string]any) string {
		t.Helper()
		msgs := page["messages"].([]any)
		want := []string{"补充2", "补充3", "相同内容", "相同内容"}
		if len(msgs) != len(want) {
			t.Fatal(msgs)
		}
		for i, v := range msgs {
			if v.(map[string]any)["text"] != want[i] {
				t.Fatal(msgs)
			}
		}
		return page["before"].(string)
	}
	snapshot := hierarchyObject(t, s, "GET", run+scope, nil, 200)
	cursor := check(snapshot["steering"].(map[string]any))
	unchanged := hierarchyObject(t, s, "GET", run+scope+"&last_steering=steer-"+id+"-r5", nil, 200)
	if unchanged["steering"] != nil {
		t.Fatal("repeated the same payload")
	}
	page := hierarchyObject(t, s, "GET", run+"/steering"+scope+"&before="+url.QueryEscape(cursor), nil, 200)
	earlier := page["messages"].([]any)
	if len(earlier) != 2 || earlier[0].(map[string]any)["text"] != "补充0" || earlier[1].(map[string]any)["text"] != "补充1" || page["before"] != nil {
		t.Fatal(page)
	}
	if err := s.db.Cancel(id); err != nil {
		t.Fatal(err)
	}
	tasks := hierarchyList(t, s, "/api/tasks"+scope)
	if len(tasks) != 1 {
		t.Fatal(tasks)
	}
	check(tasks[0]["steering"].(map[string]any))
	if w := request(s, "GET", run+"/steering?project_id=unrelated", nil); w.Code != 404 {
		t.Fatal(w.Code)
	}
}
