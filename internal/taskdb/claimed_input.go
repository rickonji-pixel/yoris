package taskdb

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
)

func (d *DB) loadClaimedInput(ctx context.Context, l Lease, ttl time.Duration, resolution bool) (Lease, error) {
	read, cancel := context.WithTimeout(ctx, min(15*time.Second, ttl/2))
	goal, err := d.resolveGoal(read, l.Goal)
	cancel()
	if err == nil {
		l.Goal = goal
		return l, nil
	}
	// The claim already committed. Settle under its ownership token, even if
	// the requesting client disconnected. A newer owner cannot be displaced.
	repair, end := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer end()
	permanent := errors.Is(err, ErrPublishedContentUnavailable) || errors.Is(err, sessionarchive.ErrContentCorrupt) || errors.Is(err, sessionarchive.ErrContentUnavailable) || errors.Is(err, fs.ErrPermission)
	status, reason, detail := "queued", "input_retry", "暂时无法读取任务原始输入，将在 5 秒后重试。"
	if permanent || resolution {
		status, reason, detail = "paused", "input_unavailable", "无法读取任务原始输入。请检查读取权限并恢复原始对象或原持久卷，再恢复任务。"
	}
	tx, e := d.BeginTx(repair, nil)
	if e != nil {
		return Lease{}, errors.Join(err, e)
	}
	defer tx.Rollback()
	var one int
	if e = tx.QueryRowContext(repair, "SELECT 1 FROM tasks WHERE id=? AND owner=? AND lease_epoch=? FOR UPDATE", l.TaskID, l.Owner, l.Epoch).Scan(&one); e != nil {
		return Lease{}, errors.Join(err, e)
	}
	if e = checkCancellation(tx, l.TaskID, ErrDispatchCancelled); e != nil {
		if !errors.Is(e, ErrDispatchCancelled) {
			return Lease{}, errors.Join(err, e)
		}
		status, reason, detail = "cancelled", "", ""
	}
	if _, e = tx.ExecContext(repair, `UPDATE tasks SET status=?,pause_reason=?,error=?,owner='',lease_until=IF(?='queued',TIMESTAMPADD(SECOND,5,UTC_TIMESTAMP(6)),NULL),updated_at=? WHERE id=?`, status, reason, detail, status, now(), l.TaskID); e != nil {
		return Lease{}, errors.Join(err, e)
	}
	if status != "queued" {
		if e = updateInitialRuntimeStatus(tx, l.TaskID, status, detail); e != nil {
			return Lease{}, errors.Join(err, e)
		}
	}
	return Lease{}, errors.Join(err, tx.Commit())
}
