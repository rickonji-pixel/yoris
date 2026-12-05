package taskdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
)

// SetArchiveReader is used at DB initialization, before sharing it with worker goroutines.
type ArchiveReader interface {
	ReadSegment(context.Context, string, sessionarchive.Object) ([]sessionarchive.Record, error)
}

func (d *DB) SetArchiveReader(r ArchiveReader) {
	d.reader = r
	if c, ok := r.(ContentStore); ok {
		d.content = c
	}
	if l, ok := r.(LogStore); ok {
		d.logs = l
	}
}

type SessionWatermarks struct {
	CommittedSeq      int64
	ArchivedSeq       int64
	SummaryVersion    int
	SummaryCoveredSeq int64
	Summary           string
}

func (d *DB) SessionWatermarks(ctx context.Context, session string) (SessionWatermarks, error) {
	var w SessionWatermarks
	err := d.QueryRowContext(ctx, `SELECT committed_seq,archived_seq,summary_version,summary_covered_seq,summary
		FROM sessions WHERE id=?`, session).Scan(
		&w.CommittedSeq, &w.ArchivedSeq, &w.SummaryVersion, &w.SummaryCoveredSeq, &w.Summary)
	return w, err
}

func (d *DB) ArchiveHead(ctx context.Context, session string) (int64, error) {
	var n int64
	err := d.QueryRowContext(ctx, "SELECT archived_seq FROM sessions WHERE id=?", session).Scan(&n)
	return n, err
}

func (d *DB) ArchiveSegments(ctx context.Context, session string, after int64) ([]sessionarchive.Object, error) {
	rows, err := d.QueryContext(ctx, "SELECT first_seq,last_seq,object_key,sha,byte_size FROM session_segments WHERE session_id=? AND last_seq>? ORDER BY first_seq", session, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionarchive.Object
	for rows.Next() {
		var v sessionarchive.Object
		if err = rows.Scan(&v.First, &v.Last, &v.Key, &v.Hash, &v.Bytes); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// PublishSegment verifies the uploaded segment from remote storage before
// registering it in session_segments and advancing sessions.archived_seq.
func (d *DB) PublishSegment(ctx context.Context, session string, o sessionarchive.Object) error {
	if d.reader == nil || o.First < 1 || o.Last < o.First || o.Last-o.First >= 4096 {
		return fmt.Errorf("invalid segment publication")
	}
	var records []sessionarchive.Record
	var err error
	if verifier, ok := d.reader.(interface {
		VerifyRemoteSegment(context.Context, string, sessionarchive.Object) ([]sessionarchive.Record, []byte, error)
	}); ok {
		records, _, err = verifier.VerifyRemoteSegment(ctx, session, o)
	} else {
		records, err = d.reader.ReadSegment(ctx, session, o)
	}
	if err != nil {
		return err
	}
	if int64(len(records)) != o.Last-o.First+1 {
		return fmt.Errorf("segment length mismatch")
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = d.lockSession(tx, session); err != nil {
		return err
	}
	var committed, head int64
	if err = tx.QueryRowContext(ctx, "SELECT committed_seq,archived_seq FROM sessions WHERE id=?", session).Scan(&committed, &head); err != nil {
		return err
	}
	if o.Last > committed {
		return ErrConflict
	}
	if head >= o.First {
		var existing sessionarchive.Object
		err = tx.QueryRowContext(ctx, "SELECT first_seq,last_seq,object_key,sha,byte_size FROM session_segments WHERE session_id=? AND first_seq=?", session, o.First).Scan(&existing.First, &existing.Last, &existing.Key, &existing.Hash, &existing.Bytes)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if existing == o {
			return nil
		}
		return ErrConflict
	}
	if head+1 != o.First {
		return ErrConflict
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO session_segments(session_id,first_seq,last_seq,object_key,sha,byte_size) VALUES(?,?,?,?,?,?)", session, o.First, o.Last, o.Key, o.Hash, o.Bytes); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE sessions SET archived_seq=? WHERE id=?", o.Last, session); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) ArchivePending(ctx context.Context, after string, limit int) ([]string, error) {
	if limit <= 0 || limit > 4096 {
		return nil, fmt.Errorf("invalid pending page limit")
	}
	rows, err := d.QueryContext(ctx, `SELECT s.id FROM sessions s WHERE s.id>? AND (
		s.committed_seq>s.archived_seq
		OR EXISTS(SELECT 1 FROM objects o JOIN tasks ot ON ot.id=o.task_id WHERE ot.session_id=s.id AND o.archived=0))
		ORDER BY s.id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err = rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
