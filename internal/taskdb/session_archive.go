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
	Covered        int64               `json:"summary_through_seq"`
	SummaryVersion int                 `json:"summary_version"`
	Messages       []taskstate.Message `json:"messages"`
}

func migrateSessionArchive(ctx context.Context, c *sql.Conn) error {
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS session_segments(session_id VARCHAR(128) NOT NULL, first_seq BIGINT NOT NULL,last_seq BIGINT NOT NULL,object_key TEXT NOT NULL,sha CHAR(64) NOT NULL,byte_size BIGINT NOT NULL,PRIMARY KEY(session_id,first_seq),UNIQUE KEY end_seq(session_id,last_seq))",
		"CREATE TABLE IF NOT EXISTS session_snapshots(session_id VARCHAR(128) PRIMARY KEY,task_id VARCHAR(128) NOT NULL,task_seq BIGINT NOT NULL,revision BIGINT NOT NULL,through_seq BIGINT NOT NULL,object_key TEXT NOT NULL,sha CHAR(64) NOT NULL,byte_size BIGINT NOT NULL,object_last BIGINT NOT NULL)",
	} {
		if _, err := c.ExecContext(ctx, ddl+" ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"); err != nil {
			return err
		}
	}
	ok, err := hasColumn(ctx, c, "entries", "archive_first")
	if err != nil || ok {
		return err
	}
	_, err = c.ExecContext(ctx, "ALTER TABLE entries ADD archive_first BIGINT NULL")
	return err
}

func (d *DB) ArchiveHead(ctx context.Context, session string) (int64, error) {
	var n int64
	err := d.QueryRowContext(ctx, "SELECT COALESCE(MAX(last_seq),0) FROM session_segments WHERE session_id=?", session).Scan(&n)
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

// Return one bounded page of accepted entries (including partial tool groups with durable receipts).
func (d *DB) ArchiveEntries(ctx context.Context, session string, after int64, limit int) ([]sessionarchive.Record, error) {
	if after < 0 || limit <= 0 || limit > 4096 {
		return nil, fmt.Errorf("invalid journal page")
	}
	rows, err := d.QueryContext(ctx, "SELECT context_seq,task_id,step_no,position_no,message_hash,byte_size,confirmed_missing FROM entries WHERE session_id=? AND context_seq>? AND archive_first IS NULL ORDER BY context_seq LIMIT ?", session, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionarchive.Record
	var size int
	for rows.Next() {
		var r sessionarchive.Record
		var h string
		var bytes int
		var missing bool
		if err = rows.Scan(&r.Seq, &r.TaskID, &r.Step, &r.Position, &h, &bytes, &missing); err != nil {
			return nil, err
		}
		// Another archiver may have published a competing page. Caller reloads the head.
		if r.Seq != after+int64(len(out))+1 {
			return nil, ErrConflict
		}
		size += bytes
		if size > 4<<20 && len(out) > 0 {
			break
		}
		if missing {
			r.MissingSHA = h
		} else if r.Message, err = readMessage(ctx, d.content, h); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) PublishSegment(ctx context.Context, session string, o sessionarchive.Object) error {
	if d.reader == nil || o.First < 1 || o.Last < o.First || o.Last-o.First >= 4096 {
		return fmt.Errorf("invalid segment publication")
	}
	// Check object and payloads before opening a write transaction. A hash of the
	// uploaded object alone cannot prove its rows match those about to be evicted.
	records, err := d.reader.ReadSegment(ctx, session, o)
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
	var head int64
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(last_seq),0) FROM session_segments WHERE session_id=?", session).Scan(&head); err != nil {
		return err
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
	rows, err := tx.QueryContext(ctx, "SELECT context_seq,task_id,step_no,position_no,message_hash,confirmed_missing FROM entries WHERE session_id=? AND context_seq BETWEEN ? AND ? AND archive_first IS NULL ORDER BY context_seq", session, o.First, o.Last)
	if err != nil {
		return err
	}
	count := 0
	for rows.Next() {
		var seq int64
		var task, hash string
		var step, pos int
		var missing bool
		if err = rows.Scan(&seq, &task, &step, &pos, &hash, &missing); err != nil {
			rows.Close()
			return err
		}
		if count >= len(records) {
			rows.Close()
			return ErrConflict
		}
		r := records[count]
		wire, e := json.Marshal(r.Message)
		valid := r.MissingSHA == "" && !missing && taskstate.Hash(wire) == hash || missing && r.MissingSHA == hash
		if e != nil || seq != o.First+int64(count) || r.Seq != seq || task != r.TaskID || step != r.Step || pos != r.Position || !valid {
			rows.Close()
			return fmt.Errorf("archive record mismatch at %d", seq)
		}
		count++
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if count != len(records) {
		return ErrConflict
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO session_segments(session_id,first_seq,last_seq,object_key,sha,byte_size) VALUES(?,?,?,?,?,?)", session, o.First, o.Last, o.Key, o.Hash, o.Bytes); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE entries SET archive_first=? WHERE session_id=? AND context_seq BETWEEN ? AND ? AND archive_first IS NULL`, o.First, session, o.First, o.Last)
	if err != nil {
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
	err := db.QueryRowContext(ctx, "SELECT task_id,task_seq,revision,through_seq,object_key,sha,byte_size,object_last FROM session_snapshots WHERE session_id=?", session).Scan(&v.TaskID, &v.TaskSeq, &v.Revision, &v.Through, &v.Object.Key, &v.Object.Hash, &v.Object.Bytes, &v.Object.Last)
	if errors.Is(err, sql.ErrNoRows) {
		return SnapshotRef{}, nil
	}
	return v, err
}

// A snapshot miss is optional. SQL coordinates and hashes still drive the
// reconstruction, fetching any missing original from its segment or hot tail.
func (d *DB) snapshotMessages(ctx context.Context, tx *sql.Tx, session string, maxOrdinal, after int64) []taskstate.Message {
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
	return view.Messages
}

func (d *DB) PublishSnapshot(ctx context.Context, session string, v SnapshotRef) error {
	if v.Through < 0 || v.TaskID == "" || v.Object.Bytes < 1 || len(v.Object.Hash) != 64 || v.Object.Key == "" || v.Object.First != 0 {
		return fmt.Errorf("invalid snapshot publication")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = d.lockSession(tx, session); err != nil {
		return err
	}
	var task string
	var ord, rev, head, tip int64
	err = tx.QueryRowContext(ctx, `SELECT t.id,t.session_seq,t.reported_revision,COALESCE((SELECT MAX(last_seq) FROM session_segments WHERE session_id=t.session_id),0), COALESCE((SELECT MAX(context_seq) FROM entries WHERE session_id=t.session_id),0) FROM tasks t WHERE session_id=? ORDER BY session_seq DESC LIMIT 1`, session).Scan(&task, &ord, &rev, &head, &tip)
	if err != nil {
		return err
	}
	if task != v.TaskID || v.TaskSeq != ord || rev != v.Revision || v.Through > head || v.Through != tip {
		return ErrConflict
	}
	var old SnapshotRef
	err = tx.QueryRowContext(ctx, "SELECT task_id,task_seq,revision,through_seq,object_key,sha,byte_size,object_last FROM session_snapshots WHERE session_id=? FOR UPDATE", session).Scan(&old.TaskID, &old.TaskSeq, &old.Revision, &old.Through, &old.Object.Key, &old.Object.Hash, &old.Object.Bytes, &old.Object.Last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if old.TaskID != "" && (old.TaskSeq > ord || old.TaskSeq == ord && old.Revision >= rev || old.Through > v.Through) {
		if old == v {
			return nil
		}
		return ErrConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_snapshots(session_id,task_id,task_seq,revision,through_seq,object_key,sha,byte_size,object_last) VALUES(?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE task_id=VALUES(task_id),task_seq=VALUES(task_seq),revision=VALUES(revision),through_seq=VALUES(through_seq),object_key=VALUES(object_key),sha=VALUES(sha),byte_size=VALUES(byte_size),object_last=VALUES(object_last)`, session, task, ord, rev, v.Through, v.Object.Key, v.Object.Hash, v.Object.Bytes, v.Object.Last)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) ArchiveView(ctx context.Context, session string) (taskstate.State, int64, int64, error) {
	var s taskstate.State
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return s, 0, 0, err
	}
	defer tx.Rollback()
	var id string
	var ord, through int64
	var payload []byte
	err = tx.QueryRowContext(ctx, `SELECT t.id,t.session_seq,c.payload,COALESCE((SELECT MAX(context_seq) FROM entries WHERE session_id=t.session_id),0) FROM tasks t JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision WHERE t.session_id=? ORDER BY t.session_seq DESC LIMIT 1`, session).Scan(&id, &ord, &payload, &through)
	if err == nil {
		messages := d.snapshotMessages(ctx, tx, session, ord, 0)
		s, err = d.readCheckpoint(ctx, tx, payload, id, messages, len(messages) > 0)
	}
	return s, ord, through, err
}

func (d *DB) ArchivePending(ctx context.Context, after string, limit int) ([]string, error) {
	if limit <= 0 || limit > 4096 {
		return nil, fmt.Errorf("invalid pending page limit")
	}
	rows, err := d.QueryContext(ctx, `SELECT s.id FROM sessions s LEFT JOIN session_snapshots v ON v.session_id=s.id WHERE s.id>? AND (
 EXISTS(SELECT 1 FROM entries e WHERE e.session_id=s.id AND e.context_seq>COALESCE((SELECT MAX(last_seq) FROM session_segments p WHERE p.session_id=s.id),0))
 OR EXISTS(SELECT 1 FROM objects o JOIN tasks ot ON ot.id=o.task_id WHERE ot.session_id=s.id AND o.archived=0 AND o.body_sha IS NOT NULL)
 OR EXISTS(SELECT 1 FROM tasks t WHERE t.session_id=s.id AND (v.task_seq IS NULL OR t.session_seq>v.task_seq OR (t.session_seq=v.task_seq AND t.reported_revision>v.revision))))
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
