package webapp

import "net/http"

// Deployment must poll ready before removing task files. This does not back up SQLite/workspaces.
func (s *Server) drain(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" && r.Method != "GET" {
		apiError(w, 405, "GET or POST required")
		return
	}
	if r.Method == "POST" {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.cancelAll()
	}
	s.mu.Lock()
	draining := s.closed
	active := 0
	for _, run := range s.runs {
		run.mu.Lock()
		if !run.done {
			active++
		}
		run.mu.Unlock()
	}
	s.mu.Unlock()
	var owned int
	if e := s.db.QueryRow(`SELECT count(*) FROM tasks WHERE owner<>''`).Scan(&owned); e != nil {
		apiError(w, 500, e.Error())
		return
	}
	if owned > active {
		active = owned
	}
	var unavailable int
	query := `SELECT count(*) FROM tasks WHERE (reported_revision>0 OR status NOT IN ('failed','cancelled')) AND (archive_status<>'archived' OR archived_revision<>reported_revision)`
	if s.db.IsMySQL() {
		query = `SELECT count(*) FROM tasks t LEFT JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision WHERE c.task_id IS NULL`
	}
	if e := s.db.QueryRow(query).Scan(&unavailable); e != nil {
		apiError(w, 500, e.Error())
		return
	}
	result := map[string]any{"draining": draining, "active_tasks": active, "unarchived_tasks": unavailable, "ready": draining && active == 0 && unavailable == 0}
	if s.db.IsMySQL() {
		// Keep unarchived_tasks as an alias for existing deployment scripts.
		result["missing_checkpoints"] = unavailable
	}
	reply(w, 200, result)
}
