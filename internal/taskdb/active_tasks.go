package taskdb

// ListActiveTasks includes all running or queued tasks in the selected scope,
// even when a long-running task predates the first page of completed history.
func (d *DB) ListActiveTasks(project, session string) ([]Task, error) {
	where := "WHERE (status IN ('queued','running') OR (status='paused' AND pause_reason='approval'))"
	args := []any{}
	if project != "" {
		where += " AND session_id IN (SELECT id FROM sessions WHERE project_id=?)"
		args = append(args, project)
	}
	if session != "" {
		where += " AND session_id=?"
		args = append(args, session)
	}
	return d.listTasks(where+" ORDER BY created_at DESC,id DESC", args...)
}
