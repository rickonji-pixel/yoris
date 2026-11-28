package taskdb

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// ListTaskPage returns the newest window, in reading order. The cursor is the
// oldest displayed task and remains stable when a task is updated or completed.
func (d *DB) ListTaskPage(project, session, before string, limit int) ([]Task, string, error) {
	if limit < 1 || limit > 100 {
		return nil, "", fmt.Errorf("task page size must be between 1 and 100")
	}
	where := []string{}
	args := []any{}
	order := "created_at DESC,id DESC"
	if session != "" {
		s, err := d.GetSession(session)
		if err != nil {
			return nil, "", err
		}
		if project != "" && project != s.ProjectID {
			return nil, "", sql.ErrNoRows
		}
		where = append(where, "session_id=?")
		args = append(args, session)
		order = "session_seq DESC"
	} else if project != "" {
		if _, err := d.GetProject(project); err != nil {
			return nil, "", err
		}
		where = append(where, "session_id IN (SELECT id FROM sessions WHERE project_id=?)")
		args = append(args, project)
	}
	if before != "" {
		var p, s, created string
		var seq int64
		err := d.QueryRow("SELECT s.project_id,t.session_id,t.created_at,t.session_seq FROM tasks t JOIN sessions s ON s.id=t.session_id WHERE t.id=?", before).Scan(&p, &s, &created, &seq)
		if err != nil {
			return nil, "", err
		}
		if project != "" && p != project || session != "" && s != session {
			return nil, "", sql.ErrNoRows
		}
		if session != "" {
			where = append(where, "session_seq<?")
			args = append(args, seq)
		} else {
			where = append(where, "(created_at<? OR (created_at=? AND id<?))")
			args = append(args, created, created, before)
		}
	}
	filter := ""
	if len(where) > 0 {
		filter = "WHERE " + strings.Join(where, " AND ") + " "
	}
	args = append(args, limit+1)
	rows, err := d.listTasks(filter+"ORDER BY "+order+" LIMIT ?", args...)
	if err != nil {
		return nil, "", err
	}
	var next string
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].ID
	}
	slices.Reverse(rows)
	return rows, next, nil
}
