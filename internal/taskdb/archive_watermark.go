package taskdb

import "context"

// ArchiveUpToDate returns true when all committed log records in the session
// have been sealed into session_segments.
func (d *DB) ArchiveUpToDate(ctx context.Context, session string) (bool, error) {
	var committed, archived int64
	if err := d.QueryRowContext(ctx, `SELECT committed_seq,archived_seq FROM sessions WHERE id=?`, session).Scan(&committed, &archived); err != nil {
		return false, err
	}
	return committed <= archived, nil
}
