// Package taskdb owns the control plane; messages and tool details stay in state.json.
package taskdb

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"localharness/internal/taskstate"
	_ "modernc.org/sqlite"
	"os"
	"path/filepath"
	"time"
)

type DB struct{ *sql.DB }

func Open(home string) (*DB, error) {
	if e := os.MkdirAll(home, 0700); e != nil {
		return nil, e
	}
	db, e := sql.Open("sqlite", filepath.Join(home, "runtime.sqlite"))
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	_, e = db.Exec(`PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL;
 CREATE TABLE IF NOT EXISTS sessions(id TEXT PRIMARY KEY,title TEXT NOT NULL,created_at TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS tasks(id TEXT PRIMARY KEY,session_id TEXT NOT NULL,goal TEXT NOT NULL,status TEXT NOT NULL,pause_reason TEXT NOT NULL DEFAULT '',step INTEGER NOT NULL DEFAULT 0,phase TEXT NOT NULL DEFAULT '',owner TEXT NOT NULL DEFAULT '',reported_revision INTEGER NOT NULL DEFAULT 0,archive_key TEXT NOT NULL DEFAULT '',archived_revision INTEGER NOT NULL DEFAULT 0,archive_hash TEXT NOT NULL DEFAULT '',archive_status TEXT NOT NULL DEFAULT 'local',upload_revision INTEGER NOT NULL DEFAULT 0,upload_hash TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS control_requests(id TEXT PRIMARY KEY,task_id TEXT NOT NULL,kind TEXT NOT NULL,binding TEXT NOT NULL,step_no INTEGER NOT NULL DEFAULT 0,payload TEXT NOT NULL,decision TEXT NOT NULL DEFAULT '',applied INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS control_task ON control_requests(task_id,kind,applied);
 CREATE INDEX IF NOT EXISTS tasks_session ON tasks(session_id,updated_at);`)
	if e != nil {
		db.Close()
		return nil, e
	}
	rows, e := db.Query(`PRAGMA table_info(control_requests)`)
	if e != nil {
		db.Close()
		return nil, e
	}
	found := false
	for rows.Next() {
		var cid, nn, pk int
		var name, typ string
		var def any
		if e = rows.Scan(&cid, &name, &typ, &nn, &def, &pk); e != nil {
			rows.Close()
			db.Close()
			return nil, e
		}
		if name == "step_no" {
			found = true
		}
	}
	rows.Close()
	if !found {
		if _, e = db.Exec(`ALTER TABLE control_requests ADD COLUMN step_no INTEGER NOT NULL DEFAULT 0`); e != nil {
			db.Close()
			return nil, e
		}
	}
	return &DB{db}, nil
}
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// Claim is called only while holding the local task's OS file lock. A dead process releases that lock.
func (d *DB) Claim(s taskstate.State, owner string) error {
	tx, e := d.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	title := s.Goal
	if len([]rune(title)) > 100 {
		title = string([]rune(title)[:100])
	}
	if _, e = tx.Exec(`INSERT OR IGNORE INTO sessions VALUES(?,?,?)`, s.SessionID, title, now()); e != nil {
		return e
	}
	if _, e = tx.Exec(`INSERT OR IGNORE INTO tasks(id,session_id,goal,status,updated_at) VALUES(?,?,?,?,?)`, s.ID, s.SessionID, s.Goal, s.Status, now()); e != nil {
		return e
	}
	if _, e = tx.Exec(`UPDATE tasks SET owner=? WHERE id=?`, owner, s.ID); e != nil {
		return e
	}
	return tx.Commit()
}
func (d *DB) Project(s taskstate.State, owner string) error {
	step, phase := s.CompletedSteps, ""
	if s.CurrentStep != nil {
		step = s.CurrentStep.Number
		phase = s.CurrentStep.Phase
	}
	r, e := d.Exec(`UPDATE tasks SET goal=?,status=?,pause_reason=?,step=?,phase=?,archive_status=CASE WHEN reported_revision<? THEN 'local' ELSE archive_status END,reported_revision=?,error=?,updated_at=? WHERE id=? AND owner=? AND reported_revision<=?`, s.Goal, s.Status, s.PauseReason, step, phase, s.Revision, s.Revision, s.Error, now(), s.ID, owner, s.Revision)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return fmt.Errorf("task ownership or revision changed")
	}
	return nil
}
func (d *DB) Release(id, owner string) {
	d.Exec(`UPDATE tasks SET owner='' WHERE id=? AND owner=?`, id, owner)
}

type Task struct {
	ID               string `json:"id"`
	SessionID        string `json:"session_id"`
	Goal             string `json:"goal"`
	Status           string `json:"status"`
	PauseReason      string `json:"pause_reason"`
	Step             int    `json:"step"`
	Phase            string `json:"phase"`
	Owner            string `json:"owner"`
	Revision         int64  `json:"revision"`
	Key              string `json:"archive_key"`
	ArchivedRevision int64  `json:"archived_revision"`
	Hash             string `json:"archive_hash"`
	ArchiveStatus    string `json:"archive_status"`
	UploadRevision   int64  `json:"upload_revision"`
	UploadHash       string `json:"upload_hash"`
	Error            string `json:"error"`
	Updated          string `json:"updated"`
}

const columns = `id,session_id,goal,status,pause_reason,step,phase,owner,reported_revision,archive_key,archived_revision,archive_hash,archive_status,upload_revision,upload_hash,error,updated_at`

func scan(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	e := row.Scan(&t.ID, &t.SessionID, &t.Goal, &t.Status, &t.PauseReason, &t.Step, &t.Phase, &t.Owner, &t.Revision, &t.Key, &t.ArchivedRevision, &t.Hash, &t.ArchiveStatus, &t.UploadRevision, &t.UploadHash, &t.Error, &t.Updated)
	return t, e
}
func (d *DB) Task(id string) (Task, error) {
	return scan(d.QueryRow(`SELECT `+columns+` FROM tasks WHERE id=?`, id))
}
func (d *DB) Tasks() ([]Task, error) {
	return d.listTasks(`ORDER BY updated_at DESC LIMIT 100`)
}
func (d *DB) PendingArchives() ([]Task, error) {
	return d.listTasks(`WHERE archive_status<>'archived' AND status NOT IN ('running','queued') ORDER BY updated_at LIMIT 100`)
}
func (d *DB) listTasks(filter string) ([]Task, error) {
	rows, e := d.Query(`SELECT ` + columns + ` FROM tasks ` + filter)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, e := scan(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (d *DB) BeginArchive(id, owner, key string, rev int64, hash string) error {
	r, e := d.Exec(`UPDATE tasks SET archive_status='uploading',archive_key=?,upload_revision=?,upload_hash=? WHERE id=? AND owner=?`, key, rev, hash, id, owner)
	return changed(r, e)
}
func (d *DB) FinishArchive(id string, rev int64, hash string) error {
	r, e := d.Exec(`UPDATE tasks SET archive_status='archived',archived_revision=?,archive_hash=? WHERE id=? AND upload_revision=? AND upload_hash=?`, rev, hash, id, rev, hash)
	return changed(r, e)
}
func changed(r sql.Result, e error) error {
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return fmt.Errorf("stale task update")
	}
	return nil
}

type Control struct {
	Step     int             `json:"step_no"`
	ID       string          `json:"id"`
	TaskID   string          `json:"task_id"`
	Kind     string          `json:"kind"`
	Binding  string          `json:"binding"`
	Payload  json.RawMessage `json:"payload"`
	Decision string          `json:"decision"`
	Applied  bool            `json:"applied"`
}

func (d *DB) Request(c Control) error {
	_, e := d.Exec(`INSERT OR IGNORE INTO control_requests(id,task_id,kind,binding,step_no,payload,created_at) VALUES(?,?,?,?,?,?,?)`, c.ID, c.TaskID, c.Kind, c.Binding, c.Step, string(c.Payload), now())
	if e != nil {
		return e
	}
	saved, e := d.Control(c.ID)
	if e != nil {
		return e
	}
	if saved.TaskID != c.TaskID || saved.Kind != c.Kind || saved.Step != c.Step || saved.Binding != c.Binding {
		return fmt.Errorf("control request binding changed")
	}
	return nil
}

func (d *DB) CompleteApprovals(task string, step int, callID string) error {
	_, e := d.Exec(`UPDATE control_requests SET applied=1 WHERE task_id=? AND step_no=? AND kind='approval' AND json_extract(payload,'$.call_id')=?`, task, step, callID)
	return e
}
func (d *DB) Decide(id, task, decision string) error {
	c, e := d.Control(id)
	if e != nil {
		return e
	}
	valid := c.TaskID == task && ((c.Kind == "approval" && (decision == "approve" || decision == "reject")) || (c.Kind == "recovery" && (decision == "retry" || decision == "skip")))
	if !valid {
		return fmt.Errorf("decision does not match control request")
	}
	r, e := d.Exec(`UPDATE control_requests SET decision=? WHERE id=? AND task_id=? AND decision='' AND applied=0`, decision, id, task)
	return changed(r, e)
}
func (d *DB) Control(id string) (Control, error) {
	var c Control
	var p string
	e := d.QueryRow(`SELECT id,task_id,kind,binding,step_no,payload,decision,applied FROM control_requests WHERE id=?`, id).Scan(&c.ID, &c.TaskID, &c.Kind, &c.Binding, &c.Step, &p, &c.Decision, &c.Applied)
	c.Payload = json.RawMessage(p)
	return c, e
}
func (d *DB) Controls(task string) ([]Control, error) {
	rows, e := d.Query(`SELECT id,task_id,kind,binding,step_no,payload,decision,applied FROM control_requests WHERE task_id=? AND applied=0 ORDER BY created_at`, task)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Control{}
	for rows.Next() {
		var c Control
		var p string
		if e = rows.Scan(&c.ID, &c.TaskID, &c.Kind, &c.Binding, &c.Step, &p, &c.Decision, &c.Applied); e != nil {
			return nil, e
		}
		c.Payload = json.RawMessage(p)
		out = append(out, c)
	}
	return out, rows.Err()
}
func (d *DB) Applied(id string) error {
	_, e := d.Exec(`UPDATE control_requests SET applied=1 WHERE id=? AND decision<>''`, id)
	return e
}
func (d *DB) Cancel(task string) error {
	c := Control{ID: task + "-cancel", TaskID: task, Kind: "cancel", Payload: json.RawMessage(`{}`)}
	if e := d.Request(c); e != nil {
		return e
	}
	_, e := d.Exec(`UPDATE control_requests SET decision='cancel' WHERE id=?`, c.ID)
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
