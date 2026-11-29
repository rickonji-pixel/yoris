package taskdb

import (
	"database/sql"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
)

// Do not leave an archive-blocked continuation looking like an ordinary empty
// queue. The claim gate uses the same boundaries and clears this notice on claim.
func (d *DB) notePendingPredecessor(tx *sql.Tx, task string) error {
	files, ok := d.content.(*sessionarchive.Files)
	if !ok || files.Store == nil {
		return nil
	}
	var pending bool
	err := tx.QueryRow(`SELECT EXISTS(
        SELECT 1 FROM tasks self JOIN tasks prior
        ON prior.session_id=self.session_id AND prior.session_seq<self.session_seq
        WHERE self.id=? AND (
            EXISTS(SELECT 1 FROM entries e WHERE e.task_id=prior.id AND e.archive_first IS NULL)
            OR EXISTS(SELECT 1 FROM objects o WHERE o.task_id=prior.id AND o.archived=0 AND o.body_sha IS NOT NULL)))`, task).Scan(&pending)
	if err != nil || !pending {
		return err
	}
	_, err = tx.Exec(`UPDATE tasks SET error=? WHERE id=? AND status='queued'`,
		"等待上一轮会话归档后继续；若原磁盘已丢失，请恢复原卷，或取消本任务后新建会话。", task)
	return err
}
