// Package taskdb owns project, session, task and execution records.
package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z") }

var ErrDispatchCancelled = errors.New("task cancelled before tool dispatch")
var ErrCompletionCancelled = errors.New("task cancelled before final answer was committed")

// The caller holds the task row (MySQL) or the write transaction (SQLite).
func checkCancellation(tx *sql.Tx, taskID string, onCancel error) error {
	var cancelled bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM control_requests WHERE task_id=? AND kind='cancel' AND decision='cancel')`, taskID).Scan(&cancelled); err != nil {
		return err
	}
	if cancelled {
		return onCancel
	}
	return nil
}

func (d *DB) Project(s taskstate.State, owner string) error {
	return d.ProjectWithCheckpoint(&s, owner, nil, false)
}

// ProjectWithCheckpoint validates a resumed turn before updating its local file.
// SQLite's write lock spans the local rename and the projection, so a competing
// submit cannot enter the session in between those operations.
func (d *DB) ProjectWithCheckpoint(s *taskstate.State, owner string, persist func() error, dispatch bool) error {
	if d.mysql {
		return errors.New("use SaveRuntime to commit MySQL task progress and its checkpoint together")
	}
	tx, err := d.beginAdmission()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = d.checkTransition(tx, *s); err != nil {
		return err
	}
	if persist != nil {
		var current int
		if err = tx.QueryRow("SELECT 1 FROM tasks WHERE id=? AND session_id=? AND owner=? AND reported_revision<=?", s.ID, s.SessionID, owner, s.Revision).Scan(&current); err != nil {
			return err
		}
		if dispatch {
			if err = checkCancellation(tx, s.ID, ErrDispatchCancelled); err != nil {
				return err
			}
		}
		if err = persist(); err != nil {
			return err
		}
	}
	step, phase := s.CompletedSteps, ""
	if s.CurrentStep != nil {
		step = s.CurrentStep.Number
		phase = s.CurrentStep.Phase
	}
	r, e := tx.Exec(`UPDATE tasks SET goal=?,status=?,pause_reason=?,step=?,phase=?,archive_status=CASE WHEN reported_revision<? THEN 'local' ELSE archive_status END,reported_revision=?,error=?,updated_at=? WHERE id=? AND owner=? AND reported_revision<=?`, s.Goal, s.Status, s.PauseReason, step, phase, s.Revision, s.Revision, s.Error, now(), s.ID, owner, s.Revision)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return fmt.Errorf("task ownership or revision changed")
	}
	return tx.Commit()
}

// Release also resolves a cancellation that arrived after the last paused save.
func (d *DB) Release(id, owner string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	release := "UPDATE tasks SET owner='' WHERE id=? AND owner=?"
	if d.mysql {
		release = "UPDATE tasks SET owner='',lease_until=IF(lease_epoch>0 AND status='running',UTC_TIMESTAMP(6),NULL) WHERE id=? AND owner=?"
	}
	if _, err = tx.Exec(release, id, owner); err != nil {
		return err
	}
	var cancelled int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM control_requests WHERE task_id=? AND kind='cancel' AND decision='cancel'`, id).Scan(&cancelled); err != nil {
		return err
	}
	if cancelled != 0 {
		if _, err = d.finishIdle(tx, id, "cancelled", "", true); err != nil {
			return err
		}
	}
	if d.mysql {
		if err = wakeReady(tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type Task struct {
	*SQLiteArchive
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	Created     string `json:"created_at"`
	SessionID   string `json:"session_id"`
	Goal        string `json:"goal"`
	Status      string `json:"status"`
	PauseReason string `json:"pause_reason"`
	Step        int    `json:"step"`
	Phase       string `json:"phase"`
	Owner       string `json:"owner"`
	Revision    int64  `json:"revision"`
	Error       string `json:"error"`
	Updated     string `json:"updated"`
}

// SQLiteArchive tracks whole-checkpoint uploads. Only SQLite task rows include it.
type SQLiteArchive struct {
	Key              string `json:"archive_key"`
	ArchivedRevision int64  `json:"archived_revision"`
	Hash             string `json:"archive_hash"`
	ArchiveStatus    string `json:"archive_status"`
	UploadRevision   int64  `json:"upload_revision"`
	UploadHash       string `json:"upload_hash"`
}

func (d *DB) taskColumns() string {
	const base = `(SELECT project_id FROM sessions WHERE id=tasks.session_id),created_at,id,session_id,goal,status,pause_reason,step,phase,owner,reported_revision,error,updated_at`
	if d.mysql {
		return base
	}
	return base + ",archive_key,archived_revision,archive_hash,archive_status,upload_revision,upload_hash"
}

func (d *DB) scanTaskFields(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	fields := []any{&t.ProjectID, &t.Created, &t.ID, &t.SessionID, &t.Goal, &t.Status, &t.PauseReason, &t.Step, &t.Phase, &t.Owner, &t.Revision, &t.Error, &t.Updated}
	if !d.mysql {
		t.SQLiteArchive = &SQLiteArchive{}
		fields = append(fields, &t.Key, &t.ArchivedRevision, &t.Hash, &t.ArchiveStatus, &t.UploadRevision, &t.UploadHash)
	}
	e := row.Scan(fields...)
	return t, e
}

func (d *DB) scanTask(row interface{ Scan(...any) error }) (Task, error) {
	t, e := d.scanTaskFields(row)
	if e == nil && d.mysql {
		t.Goal, e = d.resolveGoal(context.Background(), t.Goal)
		if e != nil && (t.PauseReason == "input_unavailable" || t.PauseReason == "input_retry") {
			// Operators must still see the reason and be able to cancel or resume.
			t.Goal, e = "", nil
		}
	}
	return t, e
}
func (d *DB) Task(id string) (Task, error) {
	return d.scanTask(d.QueryRow(`SELECT `+d.taskColumns()+` FROM tasks WHERE id=?`, id))
}

// TaskMetadata reads control and ownership information without loading any
// external content. Goal is intentionally empty; display callers use Task.
func (d *DB) TaskMetadata(id string) (Task, error) {
	t, err := d.scanTaskFields(d.QueryRow(`SELECT `+d.taskColumns()+` FROM tasks WHERE id=?`, id))
	t.Goal = ""
	return t, err
}
func (d *DB) Tasks() ([]Task, error) {
	return d.listTasks(`ORDER BY updated_at DESC LIMIT 100`)
}

// PendingArchivesAfter uses an immutable ID cursor so an unavailable snapshot
// cannot starve later tasks on subsequent pages of the same retry pass.
func (d *DB) PendingArchivesAfter(afterID string, limit int) ([]Task, error) {
	if limit < 1 || limit > 100 {
		return nil, fmt.Errorf("archive page size must be between 1 and 100")
	}
	if d.mysql {
		return []Task{}, nil
	}
	return d.listTasks(`WHERE id>? AND reported_revision>0 AND archive_status<>'archived' AND status NOT IN ('running','queued') ORDER BY id LIMIT ?`, afterID, limit)
}
func (d *DB) listTasks(filter string, args ...any) ([]Task, error) {
	rows, e := d.Query(`SELECT `+d.taskColumns()+` FROM tasks `+filter, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, e := d.scanTask(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (d *DB) BeginArchive(id, owner, key string, rev int64, hash string) error {
	if d.mysql {
		return errors.New("whole-checkpoint archives are only available for SQLite tasks")
	}
	r, e := d.Exec(`UPDATE tasks SET archive_status='uploading',archive_key=?,upload_revision=?,upload_hash=? WHERE id=? AND owner=?`, key, rev, hash, id, owner)
	return changed(r, e)
}
func (d *DB) FinishArchive(id string, rev int64, hash string) error {
	if d.mysql {
		return errors.New("whole-checkpoint archives are only available for SQLite tasks")
	}
	r, e := d.Exec(`UPDATE tasks SET archive_status='archived',archived_revision=?,archive_hash=? WHERE id=? AND upload_revision=? AND upload_hash=?`, rev, hash, id, rev, hash)
	return changed(r, e)
}
func changed(r sql.Result, e error) error {
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return fmt.Errorf("stale task update")
	}
	return nil
}

type Control struct {
	Step       int             `json:"step_no"`
	ID         string          `json:"id"`
	TaskID     string          `json:"task_id"`
	Kind       string          `json:"kind"`
	Binding    string          `json:"binding"`
	Payload    json.RawMessage `json:"payload"`
	Decision   string          `json:"decision"`
	Applied    bool            `json:"applied"`
	AppliedSeq int64           `json:"applied_seq,omitempty"`
}

// Runtime-originated decisions must use RequestOwned if they hold a MySQL grant.
func (d *DB) RequestOwned(owner string, c Control) error {
	if !d.mysql {
		return d.Request(c)
	}
	payload, err := d.storedControlPayload(c)
	if err != nil {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockControlOwner(tx, c.TaskID, owner); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO control_requests(id,task_id,kind,binding,step_no,payload,created_at) VALUES(?,?,?,?,?,?,?)`+d.keepExisting(), c.ID, c.TaskID, c.Kind, c.Binding, c.Step, payload, now())
	if err != nil {
		return err
	}
	var valid bool
	err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM control_requests WHERE id=? AND task_id=? AND kind=? AND step_no=? AND binding=?)", c.ID, c.TaskID, c.Kind, c.Step, c.Binding).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return ErrConflict
	}
	return tx.Commit()
}

func lockControlOwner(tx *sql.Tx, id, owner string) error {
	var one int
	err := tx.QueryRow(`SELECT 1 FROM tasks WHERE id=? AND owner=? AND owner<>'' AND (lease_until IS NULL OR lease_until>UTC_TIMESTAMP(6)) FOR UPDATE`, id, owner).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	return checkCancellation(tx, id, ErrDispatchCancelled)
}

func (d *DB) Request(c Control) error {
	payload, e := d.storedControlPayload(c)
	if e != nil {
		return e
	}
	_, e = d.Exec(`INSERT INTO control_requests(id,task_id,kind,binding,step_no,payload,created_at) VALUES(?,?,?,?,?,?,?)`+d.keepExisting(), c.ID, c.TaskID, c.Kind, c.Binding, c.Step, payload, now())
	if e != nil {
		return e
	}
	saved, e := d.ControlMetadata(c.ID)
	if e != nil {
		return e
	}
	if saved.TaskID != c.TaskID || saved.Kind != c.Kind || saved.Step != c.Step || saved.Binding != c.Binding {
		return fmt.Errorf("control request binding changed")
	}
	return nil
}

func (d *DB) CompleteApprovals(task string, step int, callID string) error {
	extract := "json_extract(payload,'$.call_id')"
	if d.mysql {
		extract = "JSON_UNQUOTE(" + extract + ")"
	}
	_, e := d.Exec(`UPDATE control_requests SET applied=1 WHERE task_id=? AND step_no=? AND kind='approval' AND `+extract+"=?", task, step, callID)
	return e
}
func (d *DB) Decide(id, task, decision string) error {
	c, e := d.ControlMetadata(id)
	if e != nil {
		return e
	}
	valid := c.TaskID == task && ((c.Kind == "approval" && (decision == "approve" || decision == "reject")) || (c.Kind == "recovery" && (decision == "retry" || decision == "skip")))
	if !valid {
		return fmt.Errorf("decision does not match control request")
	}
	if d.mysql {
		return d.decideMySQL(c, decision)
	}
	r, e := d.Exec(`UPDATE control_requests SET decision=? WHERE id=? AND task_id=? AND decision='' AND applied=0`, decision, id, task)
	return changed(r, e)
}

func (d *DB) controlColumns() string {
	if d.mysql {
		return `id,task_id,kind,binding,step_no,payload,decision,applied,applied_seq`
	}
	return `id,task_id,kind,binding,step_no,payload,decision,applied,0`
}

// ControlMetadata reads decision and binding state without loading external
// payloads from local disk or COS. Polling loops and Decide use this path.
func (d *DB) ControlMetadata(id string) (Control, error) {
	var c Control
	var p string
	e := d.QueryRow(`SELECT `+d.controlColumns()+` FROM control_requests WHERE id=?`, id).Scan(&c.ID, &c.TaskID, &c.Kind, &c.Binding, &c.Step, &p, &c.Decision, &c.Applied, &c.AppliedSeq)
	return c, e
}

// ControlsMetadata lists pending controls without loading external payloads.
func (d *DB) ControlsMetadata(task string) ([]Control, error) {
	rows, e := d.Query(`SELECT `+d.controlColumns()+` FROM control_requests WHERE task_id=? AND kind<>'steer' AND applied=0 ORDER BY created_at`, task)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Control{}
	for rows.Next() {
		var c Control
		var p string
		if e = rows.Scan(&c.ID, &c.TaskID, &c.Kind, &c.Binding, &c.Step, &p, &c.Decision, &c.Applied, &c.AppliedSeq); e != nil {
			return nil, e
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (d *DB) Control(id string) (Control, error) {
	var c Control
	var p string
	e := d.QueryRow(`SELECT `+d.controlColumns()+` FROM control_requests WHERE id=?`, id).Scan(&c.ID, &c.TaskID, &c.Kind, &c.Binding, &c.Step, &p, &c.Decision, &c.Applied, &c.AppliedSeq)
	if e == nil {
		c.Payload, e = d.resolvedControlPayload(c, p)
	}
	return c, e
}
func (d *DB) Controls(task string) ([]Control, error) {
	rows, e := d.Query(`SELECT `+d.controlColumns()+` FROM control_requests WHERE task_id=? AND kind<>'steer' AND applied=0 ORDER BY created_at`, task)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Control{}
	for rows.Next() {
		var c Control
		var p string
		if e = rows.Scan(&c.ID, &c.TaskID, &c.Kind, &c.Binding, &c.Step, &p, &c.Decision, &c.Applied, &c.AppliedSeq); e != nil {
			return nil, e
		}
		c.Payload, e = d.resolvedControlPayload(c, p)
		if e != nil {
			return nil, e
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (d *DB) Applied(id string) error {
	_, e := d.Exec(`UPDATE control_requests SET applied=1 WHERE id=? AND decision<>''`, id)
	return e
}
func (d *DB) Cancelled(task string) (bool, error) {
	var n int
	e := d.QueryRow(`SELECT count(*) FROM control_requests WHERE task_id=? AND kind='cancel' AND decision='cancel'`, task).Scan(&n)
	return n > 0, e
}
func (d *DB) Sessions() ([]map[string]string, error) {
	rows, e := d.Query(`SELECT id,title,created_at FROM sessions ORDER BY created_at DESC`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var id, title, created string
		if e = rows.Scan(&id, &title, &created); e != nil {
			return nil, e
		}
		out = append(out, map[string]string{"id": id, "title": title, "created_at": created})
	}
	return out, rows.Err()
}
