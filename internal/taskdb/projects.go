package taskdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
	"modernc.org/sqlite"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

const DefaultProjectID = "default"
const defaultProjectTitle = "默认项目"

var ErrConflict = errors.New("identifier is already used for different data")
var ErrSessionBusy = errors.New("session already has an unfinished task")

type Project struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}
type Session struct {
	Created   string `json:"created_at"`
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
}

func (d *DB) GetProject(id string) (Project, error) {
	var p Project
	err := d.QueryRow("SELECT id,title FROM projects WHERE id=?", id).Scan(&p.ID, &p.Title)
	return p, err
}
func (d *DB) ListProjects() ([]Project, error) {
	rows, err := d.Query("SELECT id,title FROM projects ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []Project{}
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Title); err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}
func (d *DB) CreateProject(id, title string) error {
	_, err := d.Exec("INSERT INTO projects(id,title,created_at) VALUES(?,?,?)", id, title, now())
	return conflictOnDuplicate(err)
}
func (d *DB) GetSession(id string) (Session, error) {
	var s Session
	err := d.QueryRow("SELECT id,project_id,title,created_at FROM sessions WHERE id=?", id).Scan(&s.ID, &s.ProjectID, &s.Title, &s.Created)
	return s, err
}
func (d *DB) ListSessions(project string) ([]Session, error) {
	if _, err := d.GetProject(project); err != nil {
		return nil, err
	}
	rows, err := d.Query("SELECT id,project_id,title,created_at FROM sessions WHERE project_id=? ORDER BY created_at DESC,id", project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := []Session{}
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.ProjectID, &s.Title, &s.Created); err != nil {
			return nil, err
		}
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}
func (d *DB) CreateSession(project, id, title string) error {
	r, err := d.Exec("INSERT INTO sessions(id,title,project_id,created_at) SELECT ?,?,id,? FROM projects WHERE id=?", id, title, now(), project)
	if err != nil {
		return conflictOnDuplicate(err)
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}
func (d *DB) ListSessionTasks(project, session string) ([]Task, error) {
	if session == "" {
		if _, err := d.GetProject(project); err != nil {
			return nil, err
		}
		return d.listTasks("WHERE session_id IN (SELECT id FROM sessions WHERE project_id=?) ORDER BY created_at,id", project)
	}
	s, err := d.GetSession(session)
	if err != nil {
		return nil, err
	}
	if s.ProjectID != project {
		return nil, sql.ErrNoRows
	}
	return d.listTasks("WHERE session_id=? ORDER BY session_seq", session)
}

func conflictOnDuplicate(err error) error {
	var my *mysql.MySQLError
	var lite *sqlite.Error
	if errors.As(err, &my) && my.Number == 1062 || errors.As(err, &lite) && (lite.Code() == 1555 || lite.Code() == 2067) {
		return ErrConflict
	}
	return err
}
func (d *DB) keepExisting() string {
	if d.mysql {
		return " ON DUPLICATE KEY UPDATE id=id"
	}
	return " ON CONFLICT(id) DO NOTHING"
}
func (d *DB) beginAdmission() (*sql.Tx, error) {
	if d.mysql {
		// Each plain read sees what committed while the session-row lock was awaited.
		return d.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	return d.Begin() // _txlock=immediate serializes SQLite admissions across processes.
}
func (d *DB) lockSession(tx *sql.Tx, session string) (string, error) {
	q := "SELECT project_id FROM sessions WHERE id=?"
	if d.mysql {
		q += " FOR UPDATE"
	}
	var project string
	err := tx.QueryRow(q, session).Scan(&project)
	return project, err
}
func (d *DB) defaultSessionTitle(goal string) string {
	return sessionTitle(goal)
}
func sessionTitle(goal string) string {
	title := []rune(goal)
	if len(title) > 100 {
		title = title[:100]
	}
	return string(title)
}
func checkAvailable(tx *sql.Tx, session string) error {
	var busy int
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM tasks WHERE session_id=? AND status NOT IN ('completed','failed','cancelled'))", session).Scan(&busy)
	if err == nil && busy != 0 {
		return ErrSessionBusy
	}
	return err
}

// A failed turn can be retried only while it is the newest turn. Serialize
// its actual reactivation with Submit: checking at Claim alone leaves a gap.
func (d *DB) checkTransition(tx *sql.Tx, s taskstate.State) error {
	if s.Status == "failed" || s.Status == "cancelled" {
		return nil
	}
	var prior string
	q := "SELECT status FROM tasks WHERE id=?"
	if d.mysql && s.Status == "completed" {
		// Serialize the final commit with Cancel, including across processes.
		q += " FOR UPDATE"
	}
	if err := tx.QueryRow(q, s.ID).Scan(&prior); err != nil {
		return err
	}
	if s.Status == "completed" {
		if prior == "cancelled" {
			return ErrCompletionCancelled
		}
		if prior != "completed" {
			if err := checkCancellation(tx, s.ID, ErrCompletionCancelled); err != nil {
				return err
			}
			if d.mysql {
				var pending bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM control_requests WHERE task_id=? AND kind='steer' AND applied=0)", s.ID).Scan(&pending); err != nil {
					return err
				}
				if pending {
					return ErrPendingSteering
				}
			}
			return nil
		}
		return nil
	}
	switch prior {
	case "completed", "cancelled":
		return ErrConflict
	case "failed":
		if _, err := d.lockSession(tx, s.SessionID); err != nil {
			return err
		}
		return newestTurn(tx, s.SessionID, s.ID)
	}
	return nil
}

func newestTurn(tx *sql.Tx, session, id string) error {
	var last string
	if err := tx.QueryRow("SELECT id FROM tasks WHERE session_id=? ORDER BY session_seq DESC LIMIT 1", session).Scan(&last); err != nil {
		return err
	}
	if last != id {
		return ErrSessionBusy
	}
	return nil
}

func (d *DB) insertTask(tx *sql.Tx, s taskstate.State, goalRef string) error {
	var seq int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(session_seq),0)+1 FROM tasks WHERE session_id=?", s.SessionID).Scan(&seq); err != nil {
		return err
	}
	ts := now()
	_, err := tx.Exec("INSERT INTO tasks(id,session_id,session_seq,goal,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?)", s.ID, s.SessionID, seq, goalRef, s.Status, ts, ts)
	return conflictOnDuplicate(err)
}

type submissionQuery interface {
	QueryRow(string, ...any) *sql.Row
}

func lookupSubmission(db submissionQuery, project, session, requestID, goal string) (string, error) {
	var p, s, g, original string
	err := db.QueryRow("SELECT project_id,requested_session,goal,task_id FROM task_submissions WHERE id=?", requestID).Scan(&p, &s, &g, &original)
	if err != nil {
		return "", err
	}
	if p != project || s != session || g != goal {
		return "", ErrConflict
	}
	return original, nil
}

// LookupSubmission lets an offline model server return the durable acknowledgement
// for an earlier accepted request without accepting new work.
func (d *DB) LookupSubmission(project, session, requestID, goal string) (string, error) {
	return lookupSubmission(d, project, session, requestID, d.submissionDigest(goal))
}

// Submit reserves a task and its turn in the same commit. A request ID identifies
// the original caller's intent, including whether the caller asked for a new session.
func (d *DB) Submit(project, session, id, requestID, goal string) (string, bool, error) {
	return d.submit(project, session, id, requestID, goal, false)
}

// SubmitOrSteer admits an ordinary message, binding it to the unfinished
// task in this session. Explicit new-task callers retain Submit semantics.
func (d *DB) SubmitOrSteer(project, session, id, requestID, goal string) (string, bool, error) {
	return d.submit(project, session, id, requestID, goal, d.mysql)
}

func (d *DB) submit(project, session, id, requestID, goal string, steer bool) (string, bool, error) {
	// A retry of an acknowledged submission does not depend on object storage.
	if requestID != "" {
		old, e := d.LookupSubmission(project, session, requestID, goal)
		if e == nil {
			return old, true, nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return "", false, e
		}
	}
	// Keep the object upload outside the session transaction.
	goalRef, err := d.storeGoal(context.Background(), goal)
	if err != nil {
		return "", false, err
	}
	tx, err := d.beginAdmission()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	if requestID != "" {
		_, err = tx.Exec("INSERT INTO task_submissions(id,project_id,requested_session,goal,task_id) VALUES(?,?,?,?,?)", requestID, project, session, d.submissionDigest(goal), id)
		if errors.Is(conflictOnDuplicate(err), ErrConflict) {
			original, err := lookupSubmission(tx, project, session, requestID, d.submissionDigest(goal))
			return original, err == nil, err
		}
		if err != nil {
			return "", false, err
		}
	}
	if session == "" {
		session = "session-" + rand.Text()
		r, err := tx.Exec("INSERT INTO sessions(id,title,project_id,created_at) SELECT ?,?,id,? FROM projects WHERE id=?", session, d.defaultSessionTitle(goal), now(), project)
		if err != nil {
			return "", false, conflictOnDuplicate(err)
		}
		if n, err := r.RowsAffected(); err != nil {
			return "", false, err
		} else if n == 0 {
			return "", false, sql.ErrNoRows
		}
	}
	ownedBy, err := d.lockSession(tx, session)
	if err != nil {
		return "", false, err
	}
	if ownedBy != project {
		return "", false, sql.ErrNoRows
	}
	if steer {
		var active string
		err = tx.QueryRow("SELECT id FROM tasks WHERE session_id=? AND status NOT IN ('completed','failed','cancelled') ORDER BY session_seq LIMIT 1 FOR UPDATE", session).Scan(&active)
		if err == nil {
			key := requestID
			if key == "" {
				key = id
			}
			var body []byte
			if strings.HasPrefix(goalRef, spilledObjectPrefix) {
				body, _ = json.Marshal(map[string]string{"content_ref": goalRef})
			} else {
				body, _ = json.Marshal(map[string]string{"text": goalRef})
			}
			_, err = tx.Exec("INSERT INTO control_requests(id,task_id,kind,binding,payload,created_at) VALUES(?,?,'steer','',?,?)", "steer-"+key, active, string(body), now())
			if err != nil {
				return "", false, err
			}
			if requestID != "" {
				if _, err = tx.Exec("UPDATE task_submissions SET task_id=? WHERE id=?", active, requestID); err != nil {
					return "", false, err
				}
			}
			return active, false, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	} else if err = checkAvailable(tx, session); err != nil {
		return "", false, err
	}
	s := taskstate.State{Version: 3, ID: id, SessionID: session, Goal: goal, Status: "queued"}
	if err = d.insertTask(tx, s, goalRef); err != nil {
		return "", false, err
	}
	if d.mysql {
		if err = d.insertInitialRuntime(tx, s); err != nil {
			return "", false, err
		}
		if err = d.notePendingPredecessor(tx, s.ID); err != nil {
			return "", false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", false, err
	}
	return id, false, nil
}

// Claim runs under the task's execution lock. Legacy CLI callers implicitly
// create default-project sessions. A reserved task carries its original session.
func (d *DB) Claim(s taskstate.State, owner string) error {
	goalRef, err := d.storeGoal(context.Background(), s.Goal)
	if err != nil {
		return err
	}
	tx, err := d.beginAdmission()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	project, err := d.lockSession(tx, s.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err = tx.Exec("INSERT INTO sessions(id,project_id,title,created_at) VALUES(?,?,?,?)"+d.keepExisting(), s.SessionID, DefaultProjectID, d.defaultSessionTitle(s.Goal), now()); err != nil {
			return err
		}
		project, err = d.lockSession(tx, s.SessionID)
	}
	if err != nil {
		return err
	}
	var existing, status string
	var revision int64
	q := "SELECT session_id,status,reported_revision FROM tasks WHERE id=?"
	if d.mysql {
		q += " FOR UPDATE"
	}
	err = tx.QueryRow(q, s.ID).Scan(&existing, &status, &revision)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if project != DefaultProjectID {
			return ErrConflict
		}
		if err = checkAvailable(tx, s.SessionID); err != nil {
			return err
		}
		if err = d.insertTask(tx, s, goalRef); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if existing != s.SessionID || d.mysql && revision != s.Revision {
			return ErrConflict
		}
		if status == "failed" {
			if err = newestTurn(tx, s.SessionID, s.ID); err != nil {
				return err
			}
		}
		if (status == "completed" || status == "cancelled" || status == "failed" && (d.mysql || s.Revision <= revision)) && status != s.Status {
			return ErrConflict
		}
		// Older SQLite stores allowed several unfinished tasks in one session.
		// Drain those in insertion order without losing any of their checkpoints.
		var first string
		err = tx.QueryRow("SELECT id FROM tasks WHERE session_id=? AND status NOT IN ('completed','failed','cancelled') ORDER BY session_seq LIMIT 1", s.SessionID).Scan(&first)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && first != s.ID {
			return ErrSessionBusy
		}
	}
	claim := "UPDATE tasks SET owner=? WHERE id=?"
	if d.mysql {
		// A queue lease supersedes direct/manual Claim, including stale handles.
		claim += " AND lease_epoch=0 AND lease_until IS NULL"
	}
	if err = changed(tx.Exec(claim, owner, s.ID)); err != nil {
		return err
	}
	if d.mysql && s.Revision == 0 {
		if err = d.insertInitialRuntime(tx, s); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClaimForArchive runs with the SQLite task file lock held. An archive reads one
// existing snapshot and may finish after another task in the session has begun.
// It neither creates a task nor grants permission to resume its tool loop.
func (d *DB) ClaimForArchive(s taskstate.State, owner string) error {
	if d.IsMySQL() {
		return errors.New("whole-checkpoint archives are only available for SQLite tasks")
	}
	return changed(d.Exec(`UPDATE tasks SET owner=? WHERE id=? AND session_id=? AND reported_revision<=?
		AND (status=? OR (reported_revision<? AND status NOT IN ('completed','cancelled')))`,
		owner, s.ID, s.SessionID, s.Revision, s.Status, s.Revision))
}

func (d *DB) FailQueued(id, reason string) error { return d.FinishQueued(id, "failed", reason) }
func (d *DB) FinishQueued(id, status, reason string) error {
	if status != "failed" && status != "cancelled" {
		return fmt.Errorf("invalid queued task outcome")
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	finished, err := d.finishIdle(tx, id, status, reason, false)
	if err != nil {
		return err
	}
	if !finished {
		return ErrConflict
	}
	return tx.Commit()
}
func (d *DB) finishIdle(tx *sql.Tx, id, status, reason string, allowPaused bool) (bool, error) {
	eligible := "(status='queued' AND reported_revision=0)"
	if d.mysql {
		eligible = "status='queued'"
	}
	if allowPaused {
		eligible = "(" + eligible + " OR status='paused')"
	}
	fields := "status=?,error=?,updated_at=?"
	if !d.IsMySQL() && status == "cancelled" {
		// The last uploaded file may still say paused. Requeue its replacement
		// and retain the old hash/key in case the local disk is lost first.
		fields += ",archive_status=CASE WHEN reported_revision>0 AND archive_status='archived' THEN 'local' ELSE archive_status END"
	}
	r, err := tx.Exec("UPDATE tasks SET "+fields+" WHERE id=? AND owner='' AND "+eligible, status, reason, now(), id)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if d.mysql {
		if err = updateInitialRuntimeStatus(tx, id, status, reason); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (d *DB) Cancel(task string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Finalization and tool dispatch acquire the same lock. A completed task
	// acknowledges a late cancel without writing a contradictory decision.
	q := "SELECT status FROM tasks WHERE id=?"
	if d.IsMySQL() {
		q += " FOR UPDATE"
	}
	var status string
	if err := tx.QueryRow(q, task).Scan(&status); err != nil {
		return err
	}
	if status == "completed" {
		return tx.Commit()
	}
	id := task + "-cancel"
	_, err = tx.Exec("INSERT INTO control_requests(id,task_id,kind,binding,step_no,payload,created_at) VALUES(?,?,'cancel','',0,'{}',?)"+d.keepExisting(), id, task, now())
	if err != nil {
		return err
	}
	r, err := tx.Exec("UPDATE control_requests SET decision='cancel' WHERE id=? AND task_id=? AND kind='cancel' AND binding=''", id, task)
	if err = changed(r, err); err != nil {
		return err
	}
	if _, err = d.finishIdle(tx, task, "cancelled", "", true); err != nil {
		return err
	}
	return tx.Commit()
}
