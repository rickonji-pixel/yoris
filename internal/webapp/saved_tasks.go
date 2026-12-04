package webapp

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

func (s *Server) savedTasks(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "GET") {
		return
	}
	scope := queryScope(r)
	limit := 40
	if raw := r.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			apiError(w, 400, "每页任务数应在 1 到 100 之间")
			return
		}
	}
	tasks, next, e := s.db.ListTaskPage(scope.ProjectID, scope.SessionID, r.URL.Query().Get("before"), limit)
	if e != nil {
		hierarchyError(w, e)
		return
	}
	out := []map[string]any{}
	var previews map[string]taskdb.SteeringPage
	if s.db.IsMySQL() && scope.SessionID != "" {
		previews, e = s.db.SteeringPreviews(tasks)
		if e != nil {
			hierarchyError(w, e)
			return
		}
	}
	for _, t := range tasks {
		controls, err := s.db.Controls(t.ID)
		if err != nil {
			hierarchyError(w, err)
			return
		}
		final, err := s.savedFinal(t)
		if err != nil {
			hierarchyError(w, err)
			return
		}
		item := map[string]any{
			"id": t.ID, "project_id": t.ProjectID, "session_id": t.SessionID,
			"goal": displayGoal(t.Goal), "final": final, "status": t.Status,
			"pause_reason": t.PauseReason, "step": t.Step, "phase": t.Phase, "error": t.Error,
			"created_at": t.Created, "updated": t.Updated,
			"controls": controls, "blocked": t.Status == "cancelled",
		}
		if page, ok := previews[t.ID]; ok {
			item["steering"] = page
		}
		if t.SQLiteArchive != nil {
			item["archive_status"] = t.ArchiveStatus
		}
		out = append(out, item)
	}
	if next != "" {
		w.Header().Set("X-Next-Cursor", next)
	}
	reply(w, 200, out)
}

// Early checkpoints appended the host context to the user goal.
func displayGoal(goal string) string {
	if strings.HasSuffix(goal, "This context is not an additional task.]") {
		if at := strings.LastIndex(goal, "\n\n[Host runtime context:"); at >= 0 {
			return goal[:at]
		}
	}
	return goal
}

func (s *Server) savedFinal(t taskdb.Task) (string, error) {
	if t.Status == "completed" {
		if s.db.IsMySQL() {
			return s.db.FinalAnswer(t.ID)
		}
		st, err := harness.LoadTaskState(s.config.Store, t.ID)
		if err == nil && len(st.Messages) > 0 {
			last := st.Messages[len(st.Messages)-1]
			if last.Role == "assistant" && last.Content != nil {
				return *last.Content, nil
			}
		}
	}
	return "", nil
}

func (s *Server) taskControls(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, "POST") {
		return
	}
	var q struct {
		taskScope
		TaskID    string `json:"task_id"`
		RequestID string `json:"request_id"`
		Decision  string `json:"decision"`
	}
	if !body(w, r, &q) {
		return
	}
	task, e := s.db.TaskMetadata(q.TaskID)
	if e != nil {
		hierarchyError(w, e)
		return
	}
	if !q.matches(task.ProjectID, task.SessionID) || !queryScope(r).matches(task.ProjectID, task.SessionID) {
		hierarchyError(w, sql.ErrNoRows)
		return
	}
	if q.Decision == "cancel" {
		e = s.db.Cancel(q.TaskID)
	} else {
		c, err := s.db.ControlMetadata(q.RequestID)
		e = err
		if e == nil {
			valid := c.TaskID == q.TaskID && ((c.Kind == "recovery" && (q.Decision == "retry" || q.Decision == "skip")) || (c.Kind == "approval" && (q.Decision == "approve" || q.Decision == "reject")))
			if !valid {
				apiError(w, 400, "invalid control decision")
				return
			}
			e = s.db.Decide(c.ID, q.TaskID, q.Decision)
		}
	}
	if e != nil {
		apiError(w, 409, e.Error())
		return
	}
	reply(w, 200, map[string]bool{"ok": true})
}

// Task state, final answers and approval decisions survive loss of the live stream.
func (s *Server) savedRun(w http.ResponseWriter, r *http.Request, taskID string) {
	row, err := s.db.Task(taskID)
	if err != nil {
		hierarchyError(w, err)
		return
	}
	if !queryScope(r).matches(row.ProjectID, row.SessionID) {
		hierarchyError(w, sql.ErrNoRows)
		return
	}
	final, err := s.savedFinal(row)
	if err != nil {
		hierarchyError(w, err)
		return
	}
	after, ok := readCursor(w, r)
	if !ok {
		return
	}
	events := []json.RawMessage{}
	next, more := int64(after), false
	status, done := row.Status, true
	var pending *pendingApproval
	var steering *taskdb.SteeringPage
	if s.db.IsMySQL() {
		latest, err := s.db.LatestSteeringID(row.ID)
		if err != nil {
			hierarchyError(w, err)
			return
		}
		if latest != r.URL.Query().Get("last_steering") {
			page, err := s.db.SteeringPage(row.ID, "")
			if err != nil {
				hierarchyError(w, err)
				return
			}
			steering = &page
		}
		var streamErr error
		events, next, more, streamErr = s.live.Read(r.Context(), row.ID, int64(after))
		if streamErr != nil {
			events, next, more = []json.RawMessage{}, int64(after), false
		}
		waitingApproval := status == "paused" && row.PauseReason == "approval"
		done = status != "queued" && status != "running" && !waitingApproval && !more
		if status == "running" || waitingApproval {
			controls, e := s.db.Controls(row.ID)
			if e != nil {
				hierarchyError(w, e)
				return
			}
			for _, c := range controls {
				if c.Kind == "approval" && c.Decision == "" {
					pending = &pendingApproval{ID: c.ID}
					if e = json.Unmarshal(c.Payload, &pending.ApprovalRequest); e != nil {
						hierarchyError(w, e)
						return
					}
					status = "waiting_approval"
					break
				}
			}
		}
	}
	reply(w, 200, map[string]any{
		"id": row.ID, "task_id": row.ID, "project_id": row.ProjectID, "session_id": row.SessionID,
		"goal": displayGoal(row.Goal), "status": status, "error": row.Error, "final": final,
		"events": events, "next": next, "pending": pending, "done": done, "persisted": true, "steering": steering,
	})
}

func (s *Server) olderSteering(w http.ResponseWriter, r *http.Request, id string) {
	if !method(w, r, "GET") {
		return
	}
	row, err := s.db.Task(id)
	if err == nil && !queryScope(r).matches(row.ProjectID, row.SessionID) {
		err = sql.ErrNoRows
	}
	if err != nil {
		hierarchyError(w, err)
		return
	}
	page, err := s.db.SteeringPage(id, r.URL.Query().Get("before"))
	if err != nil {
		hierarchyError(w, err)
		return
	}
	reply(w, 200, page)
}

func (s *Server) savedRunAction(w http.ResponseWriter, r *http.Request, id, action string) {
	if !method(w, r, "POST") {
		return
	}
	var in struct {
		taskScope
		ID      string `json:"approval_id"`
		Approve *bool  `json:"approve"`
	}
	if !body(w, r, &in) {
		return
	}
	row, e := s.db.TaskMetadata(id)
	if e == nil && (!queryScope(r).matches(row.ProjectID, row.SessionID) || !in.matches(row.ProjectID, row.SessionID)) {
		e = sql.ErrNoRows
	}
	if e != nil {
		hierarchyError(w, e)
		return
	}
	switch action {
	case "cancel":
		e = s.db.Cancel(id)
	case "approve":
		if in.Approve == nil || in.ID == "" {
			apiError(w, 400, "approval_id and approve boolean required")
			return
		}
		if row.Status != "running" && !(row.Status == "paused" && row.PauseReason == "approval") {
			apiError(w, 409, "approval expired")
			return
		}
		decision := "reject"
		if *in.Approve {
			decision = "approve"
		}
		e = s.db.Decide(in.ID, id, decision)
	default:
		apiError(w, 404, "unknown task operation")
		return
	}
	if e != nil {
		apiError(w, 409, e.Error())
		return
	}
	reply(w, 200, map[string]bool{"ok": true})
}
