package taskdb

import (
	"context"
	"database/sql"
	"errors"
)

// ArchiveUpToDate reads only indexed session and task coordinates.
// Returns true if all committed log records are sealed AND the latest started
// task's snapshot matches its current revision (or no task has started yet).
func (d *DB) ArchiveUpToDate(ctx context.Context, session string) (bool, error) {
	var committed, archived int64
	var snapTask string
	var snapRev, snapThrough int64
	err := d.QueryRowContext(ctx, `SELECT committed_seq,archived_seq,snapshot_task_id,snapshot_revision,snapshot_through_seq FROM sessions WHERE id=?`, session).Scan(
		&committed, &archived, &snapTask, &snapRev, &snapThrough)
	if err != nil {
		return false, err
	}
	if committed > archived {
		return false, nil
	}
	var taskID string
	var rev int64
	err = d.QueryRowContext(ctx, `SELECT id,reported_revision FROM tasks WHERE session_id=? AND reported_revision>0 ORDER BY session_seq DESC LIMIT 1`, session).Scan(&taskID, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return snapTask == taskID && snapRev == rev && snapThrough == committed, nil
}
