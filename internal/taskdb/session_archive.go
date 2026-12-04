package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// SetArchiveReader is used at DB initialization, before sharing it with worker goroutines.
type ArchiveReader interface {
	ReadSegment(context.Context, string, sessionarchive.Object) ([]sessionarchive.Record, error)
	ReadSnapshot(context.Context, string, sessionarchive.Object) ([]byte, error)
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

type SnapshotRef struct {
	Object                     sessionarchive.Object
	TaskID                     string
	TaskSeq, Revision, Through int64
}

// SnapshotView contains model input only. SQL remains authoritative for which
// rows are inherited, their order, and every transition of the running task.
type SnapshotView struct {
	CompletedSteps int                 `json:"completed_steps,omitempty"`
	PriorMessages  int                 `json:"prior_messages,omitempty"`
	Context        *taskstate.Context  `json:"context,omitempty"`
	Memory         taskstate.Memory    `json:"memory,omitempty"`
	Objects        []taskstate.Object  `json:"objects,omitempty"`
	History        []taskstate.History `json:"history,omitempty"`
	Session        string              `json:"session_id"`
	Task           string              `json:"task_id"`
	Revision       int64               `json:"task_revision"`
	Through        int64               `json:"through_seq"`
	NextStepSeq    int64               `json:"next_step_seq,omitempty"`
	Covered        int64               `json:"summary_through_seq"`
	SummaryVersion int                 `json:"summary_version"`
	Messages       []taskstate.Message `json:"messages"`
	MessageSeqs    []int64             `json:"message_seqs,omitempty"`
}

type SessionWatermarks struct {
	CommittedSeq int64
	ArchivedSeq  int64
	Snapshot     SnapshotRef
}

func (d *DB) SessionWatermarks(ctx context.Context, session string) (SessionWatermarks, error) {
	var w SessionWatermarks
	err := d.QueryRowContext(ctx, `SELECT committed_seq,archived_seq,
		snapshot_task_id,snapshot_task_seq,snapshot_revision,snapshot_through_seq,
		snapshot_key,snapshot_sha,snapshot_bytes,snapshot_last
		FROM sessions WHERE id=?`, session).Scan(
		&w.CommittedSeq, &w.ArchivedSeq,
		&w.Snapshot.TaskID, &w.Snapshot.TaskSeq, &w.Snapshot.Revision, &w.Snapshot.Through,
		&w.Snapshot.Object.Key, &w.Snapshot.Object.Hash, &w.Snapshot.Object.Bytes, &w.Snapshot.Object.Last)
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

func (d *DB) ArchiveSnapshot(ctx context.Context, session string) (SnapshotRef, error) {
	return archiveSnapshot(ctx, d.DB, session)
}

type snapshotQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func archiveSnapshot(ctx context.Context, db snapshotQuery, session string) (SnapshotRef, error) {
	var v SnapshotRef
	err := db.QueryRowContext(ctx, `SELECT snapshot_task_id,snapshot_task_seq,snapshot_revision,snapshot_through_seq,
		snapshot_key,snapshot_sha,snapshot_bytes,snapshot_last FROM sessions WHERE id=?`, session).Scan(
		&v.TaskID, &v.TaskSeq, &v.Revision, &v.Through,
		&v.Object.Key, &v.Object.Hash, &v.Object.Bytes, &v.Object.Last)
	if errors.Is(err, sql.ErrNoRows) {
		return SnapshotRef{}, nil
	}
	return v, err
}

func (d *DB) snapshotView(ctx context.Context, tx *sql.Tx, session string, maxOrdinal, after int64) *SnapshotView {
	if d.reader == nil || maxOrdinal < 1 {
		return nil
	}
	ref, err := archiveSnapshot(ctx, tx, session)
	if err != nil || ref.Object.Key == "" || ref.TaskSeq > maxOrdinal || ref.Through <= after {
		return nil
	}
	b, err := d.reader.ReadSnapshot(ctx, session, ref.Object)
	if err != nil {
		return nil
	}
	var view SnapshotView
	if json.Unmarshal(b, &view) != nil || view.Session != session || view.Task != ref.TaskID || view.Revision != ref.Revision || view.Through != ref.Through {
		return nil
	}
	return &view
}

// PublishSnapshot atomically advances the session snapshot pointer and returns
// the exact replaced SnapshotRef so callers clean up the true predecessor.
// Never accepts revision <= 0 (unstarted queued tasks).
func (d *DB) PublishSnapshot(ctx context.Context, session string, v SnapshotRef) (SnapshotRef, error) {
	if v.Through < 0 || v.TaskID == "" || v.Revision <= 0 || v.Object.Bytes < 1 || len(v.Object.Hash) != 64 || v.Object.Key == "" || v.Object.First != 0 {
		return SnapshotRef{}, fmt.Errorf("invalid snapshot publication")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return SnapshotRef{}, err
	}
	defer tx.Rollback()
	if _, err = d.lockSession(tx, session); err != nil {
		return SnapshotRef{}, err
	}
	var task string
	var ord, rev, head, tip int64
	err = tx.QueryRowContext(ctx, `SELECT t.id,t.session_seq,t.reported_revision,s.archived_seq,s.committed_seq
		FROM sessions s JOIN tasks t ON t.session_id=s.id
		WHERE s.id=? AND t.reported_revision>0 ORDER BY t.session_seq DESC LIMIT 1`, session).Scan(&task, &ord, &rev, &head, &tip)
	if err != nil {
		return SnapshotRef{}, err
	}
	if task != v.TaskID || v.TaskSeq != ord || rev != v.Revision || v.Through > head || v.Through != tip {
		return SnapshotRef{}, ErrConflict
	}
	old, err := archiveSnapshot(ctx, tx, session)
	if err != nil {
		return SnapshotRef{}, err
	}
	if old.Object.Key != "" && (old.TaskSeq > ord || old.TaskSeq == ord && old.Revision >= rev || old.Through > v.Through) {
		if old == v {
			return SnapshotRef{}, nil
		}
		return SnapshotRef{}, ErrConflict
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET
		snapshot_task_id=?,snapshot_task_seq=?,snapshot_revision=?,snapshot_through_seq=?,
		snapshot_key=?,snapshot_sha=?,snapshot_bytes=?,snapshot_last=?
		WHERE id=?`,
		task, ord, rev, v.Through, v.Object.Key, v.Object.Hash, v.Object.Bytes, v.Object.Last, session)
	if err != nil {
		return SnapshotRef{}, err
	}
	return old, tx.Commit()
}

// ArchiveView loads the newest started (reported_revision > 0) task checkpoint
// in the session along with its committed_seq watermark. Queued revision-0
// tasks are intentionally excluded so they never overwrite a real snapshot.
func (d *DB) ArchiveView(ctx context.Context, session string) (taskstate.State, int64, int64, error) {
	var s taskstate.State
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return s, 0, 0, err
	}
	defer tx.Rollback()
	var id string
	var ord, firstSeq, committed, archived int64
	var payload []byte
	err = tx.QueryRowContext(ctx, `SELECT t.id,t.session_seq,t.first_seq,c.payload,s.committed_seq,s.archived_seq
		FROM sessions s
		JOIN tasks t ON t.session_id=s.id
		JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision
		WHERE s.id=? AND t.reported_revision>0 ORDER BY t.session_seq DESC LIMIT 1`, session).Scan(
		&id, &ord, &firstSeq, &payload, &committed, &archived)
	if err == nil {
		var supplied []taskstate.Message
		var suppliedSeqs []int64
		if view := d.snapshotView(ctx, tx, session, ord, 0); view != nil {
			supplied, suppliedSeqs = view.Messages, view.MessageSeqs
		}
		s, err = d.readCheckpoint(ctx, tx, payload, id, firstSeq, committed, archived, supplied, suppliedSeqs, len(supplied) > 0)
	}
	return s, ord, committed, err
}

func (d *DB) ArchivePending(ctx context.Context, after string, limit int) ([]string, error) {
	if limit <= 0 || limit > 4096 {
		return nil, fmt.Errorf("invalid pending page limit")
	}
	rows, err := d.QueryContext(ctx, `SELECT s.id FROM sessions s WHERE s.id>? AND (
		s.committed_seq>s.archived_seq
		OR EXISTS(SELECT 1 FROM objects o JOIN tasks ot ON ot.id=o.task_id WHERE ot.session_id=s.id AND o.archived=0)
		OR EXISTS(SELECT 1 FROM tasks t WHERE t.session_id=s.id AND t.reported_revision>0 AND (s.snapshot_task_seq=0 OR t.session_seq>s.snapshot_task_seq OR (t.session_seq=s.snapshot_task_seq AND t.reported_revision>s.snapshot_revision))))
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
