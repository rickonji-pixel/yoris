package webapp

import (
	"localharness/internal/harness"
	"localharness/internal/taskdb"
	"net/http"
	"strings"
)

func (s *Server) savedTasks(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "GET") {
		return
	}
	db, e := taskdb.Open(s.config.Store.Home)
	if e != nil {
		apiError(w, 500, e.Error())
		return
	}
	defer db.Close()
	tasks, e := db.Tasks()
	if e != nil {
		apiError(w, 500, e.Error())
		return
	}
	out := []map[string]any{}
	for _, t := range tasks {
		if session := r.URL.Query().Get("session_id"); session != "" && session != t.SessionID {
			continue
		}
		final := ""
		if t.Status == "completed" {
			st, err := harness.LoadTaskState(s.config.Store, t.ID)
			if err == nil && len(st.Messages) > 0 {
				last := st.Messages[len(st.Messages)-1]
				if last.Content != nil {
					final = *last.Content
				}
			}
		}
		controls, _ := db.Controls(t.ID)
		out = append(out, map[string]any{"id": t.ID, "session_id": t.SessionID, "goal": strings.Split(t.Goal, "\n\n[Host runtime context:")[0], "status": t.Status, "pause_reason": t.PauseReason, "step": t.Step, "phase": t.Phase, "error": t.Error, "updated": t.Updated, "final": final, "archive_status": t.ArchiveStatus, "controls": controls, "blocked": t.Status == "cancelled"})
	}
	reply(w, 200, out)
}
func (s *Server) taskControls(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "POST") {
		return
	}
	var q struct {
		TaskID    string `json:"task_id"`
		RequestID string `json:"request_id"`
		Decision  string `json:"decision"`
	}
	if !body(w, r, &q) {
		return
	}
	db, e := taskdb.Open(s.config.Store.Home)
	if e != nil {
		apiError(w, 500, e.Error())
		return
	}
	defer db.Close()
	if q.Decision == "cancel" {
		if _, e = db.Task(q.TaskID); e == nil {
			e = db.Cancel(q.TaskID)
		}
	} else {
		c, err := db.Control(q.RequestID)
		e = err
		if e == nil {
			valid := c.TaskID == q.TaskID && ((c.Kind == "recovery" && (q.Decision == "retry" || q.Decision == "skip")) || (c.Kind == "approval" && (q.Decision == "approve" || q.Decision == "reject")))
			if !valid {
				apiError(w, 400, "invalid control decision")
				return
			}
			e = db.Decide(c.ID, q.TaskID, q.Decision)
		}
	}
	if e != nil {
		apiError(w, 409, e.Error())
		return
	}
	reply(w, 200, map[string]bool{"ok": true})
}
func (s *Server) sessions(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "GET") {
		return
	}
	db, e := taskdb.Open(s.config.Store.Home)
	if e != nil {
		apiError(w, 500, e.Error())
		return
	}
	defer db.Close()
	rows, e := db.Query(`SELECT id,title,created_at FROM sessions ORDER BY created_at DESC LIMIT 100`)
	if e != nil {
		apiError(w, 500, e.Error())
		return
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var id, title, created string
		if e = rows.Scan(&id, &title, &created); e != nil {
			apiError(w, 500, e.Error())
			return
		}
		out = append(out, map[string]string{"id": id, "title": title, "created_at": created})
	}
	reply(w, 200, out)
}
