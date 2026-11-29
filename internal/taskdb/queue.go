// MySQL workers share a durable queue and use the database clock for leases.
package taskdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
)

var ErrLeaseLost = errors.New("task execution lease is no longer valid")
var ErrPendingSteering = errors.New("pending user guidance must be processed before completion")

type Lease struct {
	TaskID, SessionID, Goal, Owner string
	Epoch, Revision                int64
}

func (d *DB) ClaimNext(ctx context.Context, workerID string, ttl time.Duration) (Lease, error) {
	if !d.mysql || ttl.Microseconds() <= 0 || strings.TrimSpace(workerID) == "" || len(workerID) > 180 {
		return Lease{}, errors.New("worker claim requires MySQL, a worker identifier and a positive lease")
	}
	tx, err := d.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return Lease{}, err
	}
	defer tx.Rollback()
	var l Lease
	// Separate indexed scans avoid sorting and locking the entire ready queue.
	// Recover abandoned work first. A queued direct CLI/test run can briefly
	// have a legacy owner before it writes its first running checkpoint.
	find := func(q string) error {
		return tx.QueryRowContext(ctx, "SELECT id,session_id,goal,lease_epoch,reported_revision FROM tasks FORCE INDEX(task_queue) WHERE "+q+" ORDER BY lease_until,created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED").Scan(&l.TaskID, &l.SessionID, &l.Goal, &l.Epoch, &l.Revision)
	}
	err = find("status='running' AND lease_until<=UTC_TIMESTAMP(6)")
	if errors.Is(err, sql.ErrNoRows) {
		err = find("status='paused' AND lease_until<=UTC_TIMESTAMP(6)")
	}
	if errors.Is(err, sql.ErrNoRows) {
		ready := "status='queued' AND (lease_until IS NULL OR lease_until<=UTC_TIMESTAMP(6)) AND owner=''"
		if files, ok := d.content.(*sessionarchive.Files); ok && files.Store != nil {
			// A fresh task may run elsewhere. Its preceding turns' bodies must
			// be readable remotely before it enters the model loop.
			ready += ` AND (reported_revision>0 OR NOT EXISTS(
                SELECT 1 FROM tasks prior JOIN entries e ON e.task_id=prior.id
                WHERE prior.session_id=tasks.session_id AND prior.session_seq<tasks.session_seq AND e.archive_first IS NULL))
                AND NOT EXISTS(SELECT 1 FROM tasks prior JOIN objects o ON o.task_id=prior.id
                WHERE prior.session_id=tasks.session_id AND prior.session_seq<tasks.session_seq AND o.archived=0 AND o.body_sha IS NOT NULL)`
		}
		err = find(ready)
	}
	if err != nil {
		return Lease{}, err
	}
	l.Epoch++
	l.Owner = workerID + "/" + fmt.Sprint(l.Epoch) + "/" + rand.Text()
	_, err = tx.ExecContext(ctx, "UPDATE tasks SET status='running',pause_reason='',error='',owner=?,lease_epoch=?,lease_until=TIMESTAMPADD(MICROSECOND,?,UTC_TIMESTAMP(6)),updated_at=? WHERE id=?", l.Owner, l.Epoch, ttl.Microseconds(), now(), l.TaskID)
	if err != nil {
		return Lease{}, err
	}
	if err = tx.Commit(); err != nil {
		return Lease{}, err
	}
	return d.loadClaimedInput(ctx, l, ttl, false)
}

const activeLease = "id=? AND owner=? AND lease_epoch=? AND lease_until>UTC_TIMESTAMP(6)"

func (d *DB) CheckLease(ctx context.Context, l Lease) error {
	var valid bool
	err := d.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE "+activeLease+")", l.TaskID, l.Owner, l.Epoch).Scan(&valid)
	if err == nil && !valid {
		return ErrLeaseLost
	}
	return err
}
func (d *DB) RenewLease(ctx context.Context, l Lease, ttl time.Duration) error {
	if ttl.Microseconds() <= 0 {
		return errors.New("lease duration must be positive")
	}
	res, err := d.ExecContext(ctx, "UPDATE tasks SET lease_until=TIMESTAMPADD(MICROSECOND,?,UTC_TIMESTAMP(6)) WHERE "+activeLease, ttl.Microseconds(), l.TaskID, l.Owner, l.Epoch)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrLeaseLost
	}
	return err
}

// Explicit resume makes a paused task or the most recent failed turn runnable.
// Duplicate requests cannot revoke a worker or rewind a task.
func (d *DB) EnqueueResume(taskID string) error {
	if !d.mysql {
		return errors.New("queued resume requires MySQL")
	}
	task, err := d.Task(taskID)
	if err != nil {
		return err
	}
	tx, err := d.beginAdmission()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = d.lockSession(tx, task.SessionID); err != nil {
		return err
	}
	var status string
	var held bool
	err = tx.QueryRow("SELECT status,owner<>'' AND (lease_until IS NULL OR lease_until>UTC_TIMESTAMP(6)) FROM tasks WHERE id=? FOR UPDATE", taskID).Scan(&status, &held)
	if err != nil {
		return err
	}
	switch status {
	case "queued", "running":
		return tx.Commit()
	case "paused", "failed":
		if held {
			return ErrSessionBusy
		}
		if err = newestTurn(tx, task.SessionID, taskID); err != nil {
			return err
		}
	default:
		return ErrConflict
	}
	// Revoke the old token before making the work visible.
	if _, err = tx.Exec("UPDATE tasks SET owner='',lease_until=NULL,status='queued',updated_at=? WHERE id=?", now(), taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) FailLease(ctx context.Context, l Lease, reason string) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRowContext(ctx, "SELECT status FROM tasks WHERE "+activeLease+" FOR UPDATE", l.TaskID, l.Owner, l.Epoch).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLeaseLost
		}
		return err
	}
	if status != "running" {
		return ErrConflict
	}
	status = "failed"
	if err = checkCancellation(tx, l.TaskID, ErrDispatchCancelled); err != nil {
		if !errors.Is(err, ErrDispatchCancelled) {
			return err
		}
		status, reason = "cancelled", ""
	}
	if _, err = tx.ExecContext(ctx, "UPDATE tasks SET status=?,error=?,owner='',lease_until=NULL,updated_at=? WHERE id=?", status, reason, now(), l.TaskID); err != nil {
		return err
	}
	if err = updateInitialRuntimeStatus(tx, l.TaskID, status, reason); err != nil {
		return err
	}
	return tx.Commit()
}

// Adds v3 queue fields to existing installations. DDL is restartable; the
// caller holds the installation lock and has stopped workers of older versions.
func migrateWorkerQueue(ctx context.Context, conn *sql.Conn) error {
	for _, col := range []struct{ name, definition string }{{"lease_epoch", "BIGINT NOT NULL DEFAULT 0"}, {"lease_until", "DATETIME(6) NULL"}} {
		var exists bool
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='tasks' AND column_name=?)", col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := conn.ExecContext(ctx, "ALTER TABLE tasks ADD COLUMN "+col.name+" "+col.definition); err != nil {
				return err
			}
		}
	}
	var indexed bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name='tasks' AND index_name='task_queue')").Scan(&indexed); err != nil {
		return err
	}
	if !indexed {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE tasks ADD INDEX task_queue(status,lease_until,created_at,id)"); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "UPDATE tasks SET lease_until=UTC_TIMESTAMP(6) WHERE (status='running' OR (status='paused' AND owner<>'')) AND lease_epoch=0 AND lease_until IS NULL"); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, "UPDATE tasks SET owner='' WHERE status='queued' AND lease_epoch=0")
	return err
}

type Steering struct{ ID, Text string }

func (d *DB) PendingSteering(taskID string) ([]Steering, error) {
	rows, err := d.Query(`SELECT id,payload FROM control_requests WHERE task_id=? AND kind='steer' AND applied=0 ORDER BY created_at,id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Steering
	for rows.Next() {
		var s Steering
		if err = rows.Scan(&s.ID, &s.Text); err != nil {
			return nil, err
		}
		s.Text, err = d.steeringText(context.Background(), []byte(s.Text))
		if err != nil {
			return nil, err
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

// A manual, verified result is installed while execution is paused. A live
// worker keeps priority. The resolving process also has a bounded grant if it dies.
func (d *DB) ClaimResolution(ctx context.Context, id string) (Lease, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return Lease{}, err
	}
	defer tx.Rollback()
	l := Lease{TaskID: id}
	err = tx.QueryRowContext(ctx, `SELECT session_id,goal,reported_revision,lease_epoch FROM tasks WHERE id=? AND status='paused' AND (owner='' OR lease_until<=UTC_TIMESTAMP(6)) FOR UPDATE`, id).Scan(&l.SessionID, &l.Goal, &l.Revision, &l.Epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, ErrSessionBusy
	}
	if err != nil {
		return Lease{}, err
	}
	l.Epoch++
	l.Owner = "resolve/" + fmt.Sprint(l.Epoch) + "/" + rand.Text()
	if err = checkCancellation(tx, id, ErrDispatchCancelled); err != nil {
		return Lease{}, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE tasks SET owner=?,lease_epoch=?,lease_until=TIMESTAMPADD(MINUTE,1,UTC_TIMESTAMP(6)) WHERE id=?", l.Owner, l.Epoch, id); err != nil {
		return Lease{}, err
	}
	if err = tx.Commit(); err != nil {
		return Lease{}, err
	}
	return d.loadClaimedInput(ctx, l, time.Minute, true)
}

// Called under the task row lock after a control decision or worker release.
// This also covers a decision arriving before the recovering worker saves its pause.
func wakeReady(tx *sql.Tx, task string) error {
	_, err := tx.Exec(`UPDATE tasks SET status='queued',lease_until=NULL,updated_at=?
	WHERE id=? AND status='paused' AND owner='' AND lease_epoch>0 AND
	(pause_reason='resolved' OR EXISTS(SELECT 1 FROM control_requests c WHERE c.task_id=tasks.id
	AND c.step_no=tasks.step AND c.kind IN ('approval','recovery') AND c.decision<>'' AND c.applied=0))`, now(), task)
	return err
}

func (d *DB) decideMySQL(c Control, decision string) error {
	tx, err := d.beginAdmission()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRow("SELECT status FROM tasks WHERE id=? FOR UPDATE", c.TaskID).Scan(&status); err != nil {
		return err
	}
	if status == "completed" || status == "cancelled" || status == "failed" {
		return ErrConflict
	}
	if err = checkCancellation(tx, c.TaskID, ErrDispatchCancelled); err != nil {
		return err
	}
	if err = changed(tx.Exec("UPDATE control_requests SET decision=? WHERE id=? AND task_id=? AND (decision='' OR decision=?) AND applied=0", decision, c.ID, c.TaskID, decision)); err != nil {
		return err
	}
	if err = wakeReady(tx, c.TaskID); err != nil {
		return err
	}
	return tx.Commit()
}
