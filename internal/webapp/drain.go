package webapp

import (
	"localharness/internal/taskdb"
	"net/http"
)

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
	db, e := taskdb.Open(s.config.Store.Home)
	if e != nil {
		apiError(w, 500, e.Error())
		return
	}
	defer db.Close()
	var owned int
	if e = db.QueryRow(`SELECT count(*) FROM tasks WHERE owner<>''`).Scan(&owned); e != nil {
		apiError(w, 500, e.Error())
		return
	}
	if owned > active {
		active = owned
	}
	var unarchived int
	if e = db.QueryRow(`SELECT count(*) FROM tasks WHERE archive_status<>'archived' OR archived_revision<>reported_revision`).Scan(&unarchived); e != nil {
		apiError(w, 500, e.Error())
		return
	}
	reply(w, 200, map[string]any{"draining": draining, "active_tasks": active, "unarchived_tasks": unarchived, "ready": draining && active == 0 && unarchived == 0})
}
