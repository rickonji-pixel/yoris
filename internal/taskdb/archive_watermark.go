package taskdb

import (
	"context"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
)

// A takeover with an old snapshot reads only segments that contain a newer
// record from this particular task. Earlier tasks may span many years.
func (d *DB) ArchivedTaskSegments(ctx context.Context, session, task string, after int64) ([]sessionarchive.Object, error) {
	rows, err := d.QueryContext(ctx, `SELECT DISTINCT p.first_seq,p.last_seq,p.object_key,p.sha,p.byte_size
 FROM entries e JOIN session_segments p ON p.session_id=e.session_id AND p.first_seq=e.archive_first
 WHERE e.task_id=? AND e.session_id=? AND e.context_seq>? ORDER BY p.first_seq`, task, session, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionarchive.Object
	for rows.Next() {
		var o sessionarchive.Object
		if err := rows.Scan(&o.First, &o.Last, &o.Key, &o.Hash, &o.Bytes); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ArchiveUpToDate reads only indexed coordinates. An idle timer or duplicate
// terminal notification can skip decoding the checkpoint and fetching cold data.
func (d *DB) ArchiveUpToDate(ctx context.Context, session string) (bool, error) {
	var current bool
	err := d.QueryRowContext(ctx, `SELECT COALESCE(v.task_id=t.id AND v.revision=t.reported_revision
 AND v.through_seq=COALESCE((SELECT MAX(e.context_seq) FROM entries e WHERE e.session_id=t.session_id),0),0)
 FROM tasks t LEFT JOIN session_snapshots v ON v.session_id=t.session_id
 WHERE t.session_id=? ORDER BY t.session_seq DESC LIMIT 1`, session).Scan(&current)
	return current, err
}
