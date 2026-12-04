package taskdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
)

// WriteSessionLog streams an inclusive range of committed protocol records
// from sealed segments (local cache / COS) and local active.jsonl.
// A zero upper bound freezes the current committed end.
func (d *DB) WriteSessionLog(ctx context.Context, project, session string, first, last int64, dst io.Writer) error {
	if !d.IsMySQL() || first < 1 || last < 0 || (last > 0 && last < first) {
		return fmt.Errorf("session log export requires MySQL and a valid sequence range")
	}
	var committed, archived int64
	if err := d.QueryRowContext(ctx, `SELECT committed_seq,archived_seq FROM sessions WHERE id=? AND project_id=?`, session, project).Scan(&committed, &archived); err != nil {
		return err
	}
	if last == 0 {
		last = committed
	}
	if last > committed {
		return fmt.Errorf("last sequence %d exceeds session end %d", last, committed)
	}
	if last == 0 {
		return nil
	}
	reader := &sessionLogReader{
		source:       d.reader,
		logs:         d.logs,
		session:      session,
		committedSeq: committed,
		archivedSeq:  archived,
	}
	out := json.NewEncoder(dst)
	const pageSize int64 = 64
	for next := first; next <= last; {
		end := min(next+pageSize-1, last)
		recs, err := reader.readRange(ctx, d.DB, next, end)
		if err != nil {
			return err
		}
		for _, rec := range recs {
			if err = out.Encode(rec); err != nil {
				return err
			}
		}
		next = end + 1
	}
	return nil
}
