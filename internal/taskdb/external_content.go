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

// ContentStore commits immutable discrete objects locally before their hashes enter SQL.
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

func (d *DB) PendingContent(ctx context.Context, session string, limit int) ([]string, error) {
	if limit <= 0 || limit > 4096 {
		return nil, fmt.Errorf("invalid content page limit")
	}
	rows, err := d.QueryContext(ctx, "SELECT DISTINCT o.body_sha FROM objects o JOIN tasks t ON t.id=o.task_id WHERE t.session_id=? AND o.archived=0 ORDER BY o.body_sha LIMIT ?", session, limit)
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

// TaskSeqBounds returns the first and last log sequence numbers assigned to task.
func (d *DB) TaskSeqBounds(ctx context.Context, id string) (first, last int64, err error) {
	err = d.QueryRowContext(ctx, "SELECT first_seq,last_seq FROM tasks WHERE id=?", id).Scan(&first, &last)
	return first, last, err
}

// RecoveryControl loads authoritative execution control facts without opening
// ordinary session log files. The initial user input was durably published
// before admission.
func (d *DB) RecoveryControl(id string) (taskstate.State, error) {
	tx, err := d.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return taskstate.State{}, err
	}
	defer tx.Rollback()
	var b []byte
	var firstSeq int64
	if err := tx.QueryRow("SELECT c.payload,t.first_seq FROM tasks t JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision WHERE t.id=?", id).Scan(&b, &firstSeq); err != nil {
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
	c.State.FirstSeq = firstSeq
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

// MarkUnavailableTail confirms lost unarchived discrete objects (archived=2)
// and records gap_max_seq on the task. Only the leased takeover path calls this.
func (d *DB) MarkUnavailableTail(ctx context.Context, l Lease, gapMaxSeq int64) error {
	var missingObjs []string
	rows, err := d.QueryContext(ctx, "SELECT DISTINCT body_sha FROM objects WHERE task_id=? AND archived=0", l.TaskID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sha string
		if err = rows.Scan(&sha); err != nil {
			rows.Close()
			return err
		}
		if _, err = d.content.GetContent(ctx, sha); errors.Is(err, sessionarchive.ErrContentUnavailable) {
			missingObjs = append(missingObjs, sha)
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
	if gapMaxSeq == 0 && len(missingObjs) == 0 {
		var marked bool
		err = tx.QueryRowContext(ctx, "SELECT (gap_max_seq>0) OR EXISTS(SELECT 1 FROM objects WHERE task_id=? AND archived=2) FROM tasks WHERE id=?", l.TaskID, l.TaskID).Scan(&marked)
		if err != nil {
			return err
		}
		if !marked {
			return sql.ErrNoRows
		}
	}
	if gapMaxSeq > 0 {
		if _, err = tx.ExecContext(ctx, "UPDATE tasks SET gap_max_seq=GREATEST(gap_max_seq,?) WHERE id=?", gapMaxSeq, l.TaskID); err != nil {
			return err
		}
	}
	for _, sha := range missingObjs {
		if _, err = tx.ExecContext(ctx, "UPDATE objects SET archived=2 WHERE task_id=? AND body_sha=? AND archived=0", l.TaskID, sha); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RestoreSessionView rewinds the session summary ONLY if the current summary
// belonged to the lost unarchived tail. An already-archived valid summary
// (covered <= archived_seq and readable from COS) is never discarded.
func (d *DB) RestoreSessionView(ctx context.Context, l Lease, ref SnapshotRef, base *taskstate.Context) error {
	// Check readability of the current summary outside the write transaction.
	var curVer int
	var curCut, curArch int64
	var curSumRef, curMemRef string
	if err := d.QueryRowContext(ctx, "SELECT summary_version,summary_covered_seq,summary_ref,memory_ref,archived_seq FROM sessions WHERE id=?", l.SessionID).Scan(
		&curVer, &curCut, &curSumRef, &curMemRef, &curArch); err != nil {
		return err
	}
	curReadable := false
	if curVer > 0 && curCut <= curArch && curSumRef != "" {
		if _, err := d.content.GetContent(ctx, curSumRef); err == nil {
			if curMemRef == "" {
				curReadable = true
			} else if _, err := d.content.GetContent(ctx, curMemRef); err == nil {
				curReadable = true
			}
		}
	}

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
	var cut, arch int64
	var sumRef, memRef string
	if err = tx.QueryRowContext(ctx, "SELECT summary_version,summary_covered_seq,summary_ref,memory_ref,archived_seq FROM sessions WHERE id=?", l.SessionID).Scan(
		&latest, &cut, &sumRef, &memRef, &arch); err != nil {
		return err
	}
	if latest == 0 {
		return tx.Commit()
	}
	// Preserve any valid, already-archived summary even if snapshot lagged behind.
	if curReadable && latest == curVer && cut == curCut && sumRef == curSumRef && memRef == curMemRef && cut <= arch {
		return tx.Commit()
	}
	if base == nil || base.SessionVersion == 0 {
		_, err = tx.ExecContext(ctx, "UPDATE sessions SET summary_version=0,summary_covered_seq=0,summary_ref='',memory_ref='' WHERE id=?", l.SessionID)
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
		_, err = tx.ExecContext(ctx, "UPDATE sessions SET summary_version=?,summary_covered_seq=?,summary_ref=?,memory_ref=? WHERE id=?",
			base.SessionVersion, base.CoveredThroughSeq, taskstate.Hash([]byte(base.SessionSummary)), mem, l.SessionID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
