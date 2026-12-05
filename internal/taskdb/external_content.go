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

// ContentStore commits immutable large discrete objects locally before their hashes enter SQL.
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
	rows, err := d.QueryContext(ctx, "SELECT DISTINCT o.object_id FROM objects o JOIN tasks t ON t.id=o.task_id WHERE t.session_id=? AND o.archived=0 ORDER BY o.object_id LIMIT ?", session, limit)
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
	_, err := d.ExecContext(ctx, "UPDATE objects o JOIN tasks t ON t.id=o.task_id SET o.archived=1 WHERE t.session_id=? AND o.object_id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", args...)
	return err
}

// RecoveryControl loads authoritative execution control facts and the saved
// system prompt (if any) directly from MySQL without opening ordinary log files.
func (d *DB) RecoveryControl(id string) (taskstate.State, *taskstate.Message, error) {
	tx, err := d.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return taskstate.State{}, nil, err
	}
	defer tx.Rollback()
	var b []byte
	var goalStored string
	var firstSeq int64
	if err := tx.QueryRow("SELECT c.payload,t.goal,t.first_seq FROM tasks t JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision WHERE t.id=?", id).Scan(&b, &goalStored, &firstSeq); err != nil {
		return taskstate.State{}, nil, err
	}
	var c compactCheckpoint
	if err := json.Unmarshal(b, &c); err != nil {
		return c.State, nil, err
	}
	if c.State.ID != id {
		return c.State, nil, fmt.Errorf("invalid control checkpoint")
	}
	if err := d.restoreCallInputs(tx, &c, true); err != nil {
		return c.State, nil, err
	}
	goal, err := d.resolveGoal(context.Background(), goalStored)
	if err != nil {
		return c.State, nil, err
	}
	c.State.Goal = goal
	c.State.FirstSeq = firstSeq
	var sysMsg *taskstate.Message
	if len(c.Refs) > 0 && c.Refs[0].Message != nil && c.Refs[0].Message.Role == "system" {
		m := *c.Refs[0].Message
		sysMsg = &m
	}
	return c.State, sysMsg, nil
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

// CommitColdTakeover atomically records the cold-takeover gap, advances
// sessions.committed_seq / tasks.last_seq if an ordinary recovery notice was
// appended to active.jsonl, rewinds the session summary ONLY if it covered
// lost unarchived records, marks unavailable pending objects (archived=2), and
// persists the clean recovered task_checkpoints payload so a subsequent crash
// before the first SaveRuntime never re-triggers gap recovery or duplicates notices.
func (d *DB) CommitColdTakeover(ctx context.Context, l Lease, prevCommitted, prevArchived, gapMaxSeq, newCommitted int64, recovered *taskstate.State) error {
	var missingObjs []string
	rows, err := d.QueryContext(ctx, "SELECT DISTINCT object_id FROM objects WHERE task_id=? AND archived=0", l.TaskID)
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
	if _, err = d.lockSession(tx, l.SessionID); err != nil {
		return err
	}
	if err = d.checkRecoveryLease(ctx, tx, l); err != nil {
		return err
	}
	var curCommitted, curArchived, curCut int64
	if err = tx.QueryRowContext(ctx, "SELECT committed_seq,archived_seq,summary_covered_seq FROM sessions WHERE id=?", l.SessionID).Scan(&curCommitted, &curArchived, &curCut); err != nil {
		return err
	}
	if curCommitted != prevCommitted || curArchived != prevArchived {
		return ErrConflict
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
	if newCommitted > curCommitted {
		if _, err = tx.ExecContext(ctx, "UPDATE sessions SET committed_seq=? WHERE id=?", newCommitted, l.SessionID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE tasks SET last_seq=GREATEST(last_seq,?) WHERE id=?", newCommitted, l.TaskID); err != nil {
			return err
		}
	}
	if gapMaxSeq > 0 {
		if _, err = tx.ExecContext(ctx, "UPDATE tasks SET gap_max_seq=GREATEST(gap_max_seq,?) WHERE id=?", gapMaxSeq, l.TaskID); err != nil {
			return err
		}
	}
	// Preserve any valid archived summary; rewind only if summary covered lost unarchived records.
	if curCut > curArchived {
		if _, err = tx.ExecContext(ctx, "UPDATE sessions SET summary_version=0,summary_covered_seq=0,summary='' WHERE id=?", l.SessionID); err != nil {
			return err
		}
	}
	for _, sha := range missingObjs {
		if _, err = tx.ExecContext(ctx, "UPDATE objects SET archived=2 WHERE task_id=? AND object_id=? AND archived=0", l.TaskID, sha); err != nil {
			return err
		}
	}
	if recovered != nil {
		payload, err := d.encodeCheckpoint(tx, *recovered, recovered.MessageSeqs, 0, nil, nil)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE tasks SET step=?,phase='',updated_at=? WHERE id=?", recovered.CompletedSteps, now(), l.TaskID); err != nil {
			return err
		}
		if err = changed(tx.ExecContext(ctx, "UPDATE task_checkpoints SET payload=? WHERE task_id=? AND revision=?", payload, l.TaskID, recovered.Revision)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
