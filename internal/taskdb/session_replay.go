package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
)

// WriteSessionLog streams an inclusive range of accepted protocol messages.
// A zero upper bound freezes the current end; later appends never extend an export.
func (d *DB) WriteSessionLog(ctx context.Context, project, session string, first, last int64, dst io.Writer) error {
	if !d.IsMySQL() || first < 1 || last < 0 || (last > 0 && last < first) {
		return fmt.Errorf("session log export requires MySQL and a valid sequence range")
	}
	var end int64
	if err := d.QueryRowContext(ctx, `SELECT COALESCE((SELECT MAX(context_seq) FROM entries WHERE session_id=s.id),0)
		FROM sessions s WHERE s.id=? AND s.project_id=?`, session, project).Scan(&end); err != nil {
		return err
	}
	if last == 0 {
		last = end
	}
	if last > end {
		return fmt.Errorf("last sequence %d exceeds session end %d", last, end)
	}
	reader := entryReader{source: d.reader, content: d.content}
	out := json.NewEncoder(dst)
	for next := first; next <= last; {
		rows, err := d.QueryContext(ctx, `SELECT e.context_seq,e.task_id,e.step_no,e.position_no,`+archiveColumns+
			` FROM entries e `+archiveJoin+` WHERE e.session_id=? AND e.context_seq BETWEEN ? AND ? ORDER BY e.context_seq LIMIT 32`, session, next, last)
		if err != nil {
			return err
		}
		count, err := writeLogPage(ctx, rows, &reader, session, next, out)
		if err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("missing session log at sequence %d", next)
		}
		next += count
	}
	return nil
}

func writeLogPage(ctx context.Context, rows *sql.Rows, reader *entryReader, session string, start int64, out *json.Encoder) (int64, error) {
	defer rows.Close()
	var count int64
	for rows.Next() {
		var record sessionarchive.Record
		var row storedEntry
		if err := rows.Scan(row.scan(&record.Seq, &record.TaskID, &record.Step, &record.Position)...); err != nil {
			return count, err
		}
		if record.Seq != start+count {
			return count, fmt.Errorf("session log gap at %d", start+count)
		}
		m, err := reader.message(ctx, session, record.Seq, row)
		if row.missing && errors.Is(err, sessionarchive.ErrContentUnavailable) {
			record.MissingSHA = row.hash
		} else if err != nil {
			return count, err
		} else {
			record.Message = m
		}
		if err = out.Encode(record); err != nil {
			return count, err
		}
		count++
	}
	return count, rows.Err()
}
