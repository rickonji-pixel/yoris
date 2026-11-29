package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// ContentStore commits immutable files locally before their identifiers can enter SQL.
type ContentStore interface {
	PutContent(context.Context, []byte) (string, error)
	GetContent(context.Context, string) ([]byte, error)
	ArchiveContents(context.Context, []string) error
}

// A published immutable object that is missing is a storage incident, not
// evidence that this worker merely lost an unarchived tail.
var ErrPublishedContentUnavailable = errors.New("published context object unavailable")

func publishedError(hash string, err error) error {
	if errors.Is(err, sessionarchive.ErrContentUnavailable) {
		return fmt.Errorf("%w: %s", ErrPublishedContentUnavailable, hash)
	}
	return err
}
func readMessage(ctx context.Context, c ContentStore, hash string) (taskstate.Message, error) {
	var m taskstate.Message
	if c == nil {
		return m, fmt.Errorf("context file store is not configured")
	}
	b, err := c.GetContent(ctx, hash)
	if err != nil {
		return m, err
	}
	if taskstate.Hash(b) != hash {
		return m, fmt.Errorf("context file hash mismatch")
	}
	err = json.Unmarshal(b, &m)
	return m, err
}

func (d *DB) ReadEntry(ctx context.Context, task string, step, pos int) (taskstate.Message, error) {
	var s storedEntry
	var session string
	var seq int64
	if err := d.QueryRowContext(ctx, "SELECT e.session_id,e.context_seq,"+archiveColumns+" FROM entries e "+archiveJoin+" WHERE task_id=? AND step_no=? AND position_no=?", task, step, pos).Scan(s.scan(&session, &seq)...); err != nil {
		return taskstate.Message{}, err
	}
	reader := entryReader{source: d.reader, content: d.content}
	return reader.message(ctx, session, seq, s)
}

func (d *DB) PendingContent(ctx context.Context, session string, limit int) ([]string, error) {
	if limit <= 0 || limit > 4096 {
		return nil, fmt.Errorf("invalid content page limit")
	}
	rows, err := d.QueryContext(ctx, "SELECT DISTINCT o.body_sha FROM objects o JOIN tasks t ON t.id=o.task_id WHERE t.session_id=? AND o.archived=0 AND o.body_sha IS NOT NULL ORDER BY o.body_sha LIMIT ?", session, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
func (d *DB) MarkContentArchived(ctx context.Context, session string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 4096 {
		return fmt.Errorf("invalid content batch")
	}
	args := []any{session}
	for _, hash := range ids {
		if !taskstate.ObjectID.MatchString(hash) {
			return fmt.Errorf("invalid content hash")
		}
		args = append(args, hash)
	}
	_, err := d.ExecContext(ctx, "UPDATE objects o JOIN tasks t ON t.id=o.task_id SET o.archived=1 WHERE t.session_id=? AND o.body_sha IN ("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", args...)
	return err
}

// RecoveryControl loads the authoritative execution facts without opening ordinary
// message files. The initial user input was durably handed off before admission.
func (d *DB) RecoveryControl(id string) (taskstate.State, error) {
	tx, err := d.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return taskstate.State{}, err
	}
	defer tx.Rollback()
	var b []byte
	if err := tx.QueryRow("SELECT c.payload FROM tasks t JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision WHERE t.id=?", id).Scan(&b); err != nil {
		return taskstate.State{}, err
	}
	var c compactCheckpoint
	if err := json.Unmarshal(b, &c); err != nil {
		return c.State, err
	}
	if c.State.ID != id {
		return c.State, fmt.Errorf("invalid control checkpoint")
	}
	if err := d.restoreCallInputs(tx, &c, true); err != nil {
		return c.State, err
	}
	if c.GoalRef != "" {
		m, e := readMessage(context.Background(), d.content, c.GoalRef)
		if e != nil {
			return c.State, publishedError(c.GoalRef, e)
		}
		if m.Content == nil {
			return c.State, fmt.Errorf("invalid durable goal")
		}
		c.State.Goal = *m.Content
	}
	return c.State, nil
}

func (d *DB) checkRecoveryLease(ctx context.Context, tx *sql.Tx, l Lease) error {
	var session string
	if err := tx.QueryRowContext(ctx, "SELECT session_id FROM tasks WHERE "+activeLease+" FOR UPDATE", l.TaskID, l.Owner, l.Epoch).Scan(&session); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLeaseLost
		}
		return err
	}
	if l.SessionID != session {
		return ErrLeaseLost
	}
	return nil
}

func (d *DB) PauseLeaseForEvidence(ctx context.Context, l Lease, reason string) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = d.checkRecoveryLease(ctx, tx, l); err != nil {
		return err
	}
	if err = checkCancellation(tx, l.TaskID, ErrDispatchCancelled); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE tasks SET status='paused',pause_reason='recovery',error=?,owner='',lease_until=NULL,updated_at=? WHERE id=?", reason, now(), l.TaskID); err != nil {
		return err
	}
	if err = updateInitialRuntimeStatus(tx, l.TaskID, "paused", reason); err != nil {
		return err
	}
	return tx.Commit()
}

// A missing file is confirmed only by the leased recovery path, never by a background
// scanner that happens to run on another machine. A storage outage is not a gap.
func (d *DB) MarkUnavailableTail(ctx context.Context, l Lease) error {
	type candidate struct {
		key string
		seq int64
	}
	var missing []candidate
	rows, err := d.QueryContext(ctx, "SELECT message_hash,context_seq FROM entries WHERE task_id=? AND archive_first IS NULL AND confirmed_missing=0 AND NOT (step_no=0 AND position_no=0) UNION ALL SELECT DISTINCT o.body_sha,0 FROM objects o JOIN tasks t ON t.id=o.task_id WHERE t.id=? AND o.archived=0 AND o.body_sha IS NOT NULL", l.TaskID, l.TaskID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var x candidate
		if err = rows.Scan(&x.key, &x.seq); err != nil {
			rows.Close()
			return err
		}
		if _, err = d.content.GetContent(ctx, x.key); errors.Is(err, sessionarchive.ErrContentUnavailable) {
			missing = append(missing, x)
		} else if err != nil {
			rows.Close()
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = d.checkRecoveryLease(ctx, tx, l); err != nil {
		return err
	}
	if len(missing) == 0 {
		var marked bool
		err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM entries WHERE task_id=? AND confirmed_missing=1) OR EXISTS(SELECT 1 FROM objects o JOIN tasks t ON t.id=o.task_id WHERE t.id=? AND o.archived=2)", l.TaskID, l.TaskID).Scan(&marked)
		if err != nil {
			return err
		}
		if !marked {
			return sql.ErrNoRows
		}
	}

	for _, x := range missing {
		if x.seq != 0 {
			_, err = tx.ExecContext(ctx, "UPDATE entries SET confirmed_missing=1 WHERE session_id=? AND context_seq=? AND message_hash=? AND archive_first IS NULL", l.SessionID, x.seq, x.key)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE objects o JOIN tasks t ON t.id=o.task_id SET o.archived=2 WHERE t.id=? AND o.body_sha=? AND o.archived=0", l.TaskID, x.key)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RestoreSessionView rewinds the compression boundary with its summary bytes.
// Only the lease holder may discard a newer unpublished view. Immutable entries
// retain their original sequence numbers, even across a lost tail.
func (d *DB) RestoreSessionView(ctx context.Context, l Lease, ref SnapshotRef, base *taskstate.Context) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = d.lockSession(tx, l.SessionID); err != nil {
		return err
	}
	if err = d.checkRecoveryLease(ctx, tx, l); err != nil {
		return err
	}
	published, err := archiveSnapshot(ctx, tx, l.SessionID)
	if err != nil {
		return err
	}
	if published != ref {
		return ErrConflict
	}
	var latest int
	var cut int64
	err = tx.QueryRowContext(ctx, "SELECT version,covered_through_seq FROM context_views WHERE session_id=? FOR UPDATE", l.SessionID).Scan(&latest, &cut)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if base == nil || base.SessionVersion == 0 {
		_, err = tx.ExecContext(ctx, "DELETE FROM context_views WHERE session_id=?", l.SessionID)
	} else {
		if ref.Object.Key == "" || base.CoveredThroughSeq > ref.Through || base.SessionVersion > latest || base.CoveredThroughSeq > cut || base.SessionSummary == "" {
			return ErrConflict
		}
		if base.SessionVersion == latest && base.CoveredThroughSeq != cut {
			return ErrConflict
		}
		var mem string
		if base.SessionMemory != "" {
			if _, err = d.objectBytes(tx, l.TaskID, []byte(base.SessionMemory)); err != nil {
				return err
			}
			mem = taskstate.Hash([]byte(base.SessionMemory))
		}
		if _, err = d.objectBytes(tx, l.TaskID, []byte(base.SessionSummary)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE context_views SET version=?,covered_through_seq=?,summary=?,memory_view=? WHERE session_id=?", base.SessionVersion, base.CoveredThroughSeq, taskstate.Hash([]byte(base.SessionSummary)), mem, l.SessionID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
