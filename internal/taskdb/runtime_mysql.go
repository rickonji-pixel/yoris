// The checkpoint, normalized history, and task progress share a single commit.
// A checkpoint is the restart image; entries remain addressable after compaction.
package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func installRuntimeSchema(ctx context.Context, conn *sql.Conn) error {
	for _, ddl := range []string{
		`task_checkpoints(task_id VARCHAR(128) PRIMARY KEY,revision BIGINT NOT NULL,payload LONGBLOB NOT NULL)`,
		`entries(session_id VARCHAR(128) NOT NULL,context_seq BIGINT NOT NULL,message_hash CHAR(64) NOT NULL, task_id VARCHAR(128) NOT NULL,step_no INT NOT NULL,position_no INT NOT NULL,role VARCHAR(16) NOT NULL,byte_size BIGINT NOT NULL,artifact_id CHAR(64) NULL,confirmed_missing TINYINT NOT NULL DEFAULT 0,PRIMARY KEY(task_id,step_no,position_no), UNIQUE KEY session_context(session_id,context_seq), KEY session_message(session_id,message_hash))`,
		`model_attempts(id BIGINT PRIMARY KEY AUTO_INCREMENT,task_id VARCHAR(128) NOT NULL,step_no INT NOT NULL,purpose VARCHAR(16) NOT NULL,revision BIGINT NOT NULL,input_refs LONGBLOB NOT NULL,created_at VARCHAR(32) NOT NULL,INDEX(task_id,step_no,id))`,
		`context_views(session_id VARCHAR(128) PRIMARY KEY,version INT NOT NULL,covered_through_seq BIGINT NOT NULL,summary CHAR(64) NOT NULL,memory_view CHAR(64) NOT NULL)`,
		`objects(task_id VARCHAR(128) NOT NULL,object_id CHAR(64) NOT NULL,kind VARCHAR(32) NOT NULL,byte_size BIGINT NOT NULL,storage_key TEXT NOT NULL,body_sha CHAR(64),archived TINYINT NOT NULL DEFAULT 0, KEY pending_body(task_id,archived,body_sha),PRIMARY KEY(task_id,object_id))`,
	} {
		if _, err := conn.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+ddl+" ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) insertInitialRuntime(tx *sql.Tx, s taskstate.State) error {
	payload, err := d.encodeCheckpoint(tx, s, false)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO task_checkpoints(task_id,revision,payload) VALUES(?,0,?) ON DUPLICATE KEY UPDATE task_id=VALUES(task_id)`, s.ID, payload)
	if err != nil {
		return err
	}
	if s.Goal != "" {
		return d.insertEntry(tx, s.ID, 0, 0, taskstate.Message{Role: "user", Content: &s.Goal})
	}
	return nil
}
func updateInitialRuntimeStatus(tx *sql.Tx, taskID, status, reason string) error {
	var payload []byte
	if err := tx.QueryRow(`SELECT payload FROM task_checkpoints WHERE task_id=? FOR UPDATE`, taskID).Scan(&payload); err != nil {
		return err
	}
	var compact compactCheckpoint
	if err := json.Unmarshal(payload, &compact); err != nil {
		return err
	}
	s := compact.State
	var err error
	if s.ID == "" {
		s, err = taskstate.Decode(payload, taskID)
		if err != nil {
			return err
		}
	} else if s.ID != taskID {
		return fmt.Errorf("checkpoint task mismatch")
	}
	prev := s.Revision
	// A task failed before its first execution keeps revision zero so a direct
	// retry can still claim it. Its accepted messages have not changed.
	if prev > 0 {
		s.Revision++
		if err = changed(tx.Exec(`UPDATE tasks SET reported_revision=? WHERE id=? AND reported_revision=?`, s.Revision, taskID, prev)); err != nil {
			return err
		}
	}
	s.Status, s.Error, s.Updated = status, reason, time.Now().UTC()
	if status == "paused" {
		s.PauseReason = "recovery"
	}
	if compact.State.ID != "" {
		compact.State = s
		payload, err = json.Marshal(compact)
	} else {
		payload, err = json.Marshal(s)
	}
	if err != nil {
		return err
	}
	return changed(tx.Exec(`UPDATE task_checkpoints SET payload=?,revision=? WHERE task_id=? AND revision=?`, payload, s.Revision, taskID, prev))
}

func (d *DB) RuntimeCheckpoint(id string) (taskstate.State, error) {
	return d.runtimeCheckpoint(id, -1, nil, false)
}
func (d *DB) RuntimeCheckpointWithMessages(id string, revision int64, messages []taskstate.Message) (taskstate.State, error) {
	if revision < 0 {
		return taskstate.State{}, fmt.Errorf("invalid snapshot revision")
	}
	return d.runtimeCheckpoint(id, revision, messages, false)
}

// A previously published snapshot may be older than the authoritative checkpoint.
// Its messages are a hash-checked read cache, never an execution state to replay.
func (d *DB) RuntimeCheckpointFromPreviousMessages(id string, revision int64, messages []taskstate.Message) (taskstate.State, error) {
	if revision < 0 {
		return taskstate.State{}, fmt.Errorf("invalid snapshot revision")
	}
	return d.runtimeCheckpoint(id, revision, messages, true)
}
func (d *DB) runtimeCheckpoint(id string, expected int64, supplied []taskstate.Message, previous bool) (taskstate.State, error) {
	var payload []byte
	var revision int64
	var session, status string
	tx, err := d.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return taskstate.State{}, err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT c.payload,t.reported_revision,t.session_id,t.status FROM tasks t JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision WHERE t.id=?`, id).Scan(&payload, &revision, &session, &status)
	if err != nil {
		return taskstate.State{}, err
	}
	if expected >= 0 && (expected > revision || !previous && revision != expected) {
		return taskstate.State{}, ErrConflict
	}
	s, err := d.readCheckpoint(context.Background(), tx, payload, id, supplied, previous)
	if err == nil && (s.Revision != revision || s.SessionID != session || s.Status != status && status != "running" && status != "queued") {
		err = fmt.Errorf("task checkpoint metadata differs from task row")
	}
	return s, err
}

// The connection-scoped lock also covers two processes with different runtime directories.
// MySQL releases it on disconnect. Fenced state writes still compare the durable owner and revision.
func (d *DB) LockRuntime(id string) (func(), error) {
	ctx := context.Background()
	conn, err := d.Conn(ctx)
	if err != nil {
		return nil, err
	}
	const key = `SHA2(CONCAT('harness.worker:',DATABASE(),':',?),256)`
	var n int
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK("+key+",0)", id).Scan(&n); err != nil || n != 1 {
		conn.Close()
		if err == nil {
			err = fmt.Errorf("task is already running: %w", ErrSessionBusy)
		}
		return nil, err
	}
	return func() { conn.ExecContext(ctx, "SELECT RELEASE_LOCK("+key+")", id); conn.Close() }, nil
}

type RuntimeObject struct {
	taskstate.Object
	Key  string
	Data []byte
}

func (d *DB) RuntimeObject(task, id string) (RuntimeObject, error) {
	var o RuntimeObject
	var sha *string
	err := d.QueryRow(`SELECT object_id,kind,byte_size,storage_key,body_sha FROM objects WHERE task_id=? AND object_id=?`, task, id).Scan(&o.ID, &o.Kind, &o.Size, &o.Key, &sha)
	if err == nil && sha != nil {
		o.Data, err = d.content.GetContent(context.Background(), *sha)
	}
	return o, err
}

func (d *DB) RecordAttempt(ctx context.Context, task, owner string, rev int64, step int, purpose string, body []byte) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var session string
	err = tx.QueryRowContext(ctx, `SELECT session_id FROM tasks WHERE id=? AND owner=? AND reported_revision=? AND (lease_until IS NULL OR lease_until>UTC_TIMESTAMP(6)) FOR UPDATE`, task, owner, rev).Scan(&session)
	if err != nil {
		return err
	}
	if err = checkCancellation(tx, task, ErrDispatchCancelled); err != nil {
		return err
	}
	refs, err := d.encodeRequest(tx, session, task, body)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO model_attempts(task_id,step_no,purpose,revision,input_refs,created_at) VALUES(?,?,?,?,?,?)`, task, step, purpose, rev, refs, now()); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) insertEntry(tx *sql.Tx, id string, step, pos int, m taskstate.Message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	var session string
	if err = tx.QueryRow("SELECT session_id FROM tasks WHERE id=?", id).Scan(&session); err != nil {
		return err
	}
	var prior string
	h := taskstate.Hash(b)
	err = tx.QueryRow("SELECT message_hash FROM entries WHERE task_id=? AND step_no=? AND position_no=?", id, step, pos).Scan(&prior)
	if err == nil {
		if prior != h {
			return fmt.Errorf("immutable entry changed at %s/%d/%d", id, step, pos)
		}
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}
	var seq int64
	if err = tx.QueryRow("SELECT COALESCE(MAX(context_seq),0)+1 FROM entries WHERE session_id=?", session).Scan(&seq); err != nil {
		return err
	}
	sha, err := d.content.PutContent(context.Background(), b)
	if err != nil {
		return err
	}
	if sha != h {
		return fmt.Errorf("external content store returned an incorrect hash")
	}
	var artifact any
	if m.Role == "tool" && m.Content != nil {
		var ref struct {
			Result struct {
				ID string `json:"object_id"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(*m.Content), &ref) == nil && taskstate.ObjectID.MatchString(ref.Result.ID) {
			artifact = ref.Result.ID
		}
	}
	_, err = tx.Exec(`INSERT INTO entries(session_id,context_seq,message_hash,task_id,step_no,position_no,role,byte_size,artifact_id) VALUES(?,?,?,?,?,?,?,?,?)`, session, seq, h, id, step, pos, m.Role, len(b), artifact)
	return err
}

var diagnosticLog = slog.New(slog.NewJSONHandler(os.Stderr, nil))

func (d *DB) saveCall(tx *sql.Tx, id string, step, pos int, c *taskstate.Call) error {
	if c.Status != "done" {
		return nil
	}
	var err error
	if _, err = tx.Exec(`UPDATE control_requests SET applied=1 WHERE task_id=? AND step_no=? AND kind='approval' AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.call_id'))=?`, id, step, c.ID); err != nil {
		return err
	}
	// A verified manual receipt also closes any outstanding retry/skip
	// question for this exact invocation.
	if c.Result != nil && c.Result.Source == "user_verified" {
		if _, err = tx.Exec(`UPDATE control_requests SET applied=1 WHERE task_id=? AND step_no=? AND kind='recovery' AND binding=? AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.call_id'))=?`, id, step, c.Identity, c.ID); err != nil {
			return err
		}
	}
	// Recovery probes are evidence, not main-model tool replies.
	if pos < 0 {
		return nil
	}
	b, err := json.Marshal(c.Result)
	if err != nil {
		return err
	}
	content := string(b)
	return d.insertEntry(tx, id, step, pos, taskstate.Message{Role: "tool", ToolCallID: c.ID, Content: &content})
}

func (d *DB) SaveRuntime(s taskstate.State, owner string, objects map[string]RuntimeObject, dispatch bool) error {
	if err := s.ValidateContext(); err != nil {
		return err
	}
	tx, err := d.beginAdmission()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = d.lockSession(tx, s.SessionID); err != nil {
		return err
	}
	if err = d.checkTransition(tx, s); err != nil {
		return err
	}
	step, phase := s.CompletedSteps, ""
	if s.CurrentStep != nil {
		step, phase = s.CurrentStep.Number, s.CurrentStep.Phase
	}
	if err = changed(tx.Exec(`UPDATE tasks SET status=?,pause_reason=?,step=?,phase=?,reported_revision=?,error=?,updated_at=? WHERE id=? AND owner=? AND (lease_until IS NULL OR lease_until>UTC_TIMESTAMP(6)) AND reported_revision=? AND session_id=?`, s.Status, s.PauseReason, step, phase, s.Revision, s.Error, now(), s.ID, owner, s.Revision-1, s.SessionID)); err != nil {
		return err
	}
	if dispatch {
		if err = checkCancellation(tx, s.ID, ErrDispatchCancelled); err != nil {
			return err
		}
	}
	for _, o := range objects {
		var sha any
		if o.Data != nil {
			k, e := d.content.PutContent(context.Background(), o.Data)
			if e != nil {
				return e
			}
			if k != o.ID {
				return fmt.Errorf("object digest mismatch")
			}
			sha = k
		}
		if _, err = tx.Exec(`INSERT INTO objects(task_id,object_id,kind,byte_size,storage_key,body_sha) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE object_id=VALUES(object_id)`, s.ID, o.ID, o.Kind, o.Size, o.Key, sha); err != nil {
			return err
		}
	}
	if s.Goal != "" && s.Revision == 1 {
		if err = d.insertEntry(tx, s.ID, 0, 0, taskstate.Message{Role: "user", Content: &s.Goal}); err != nil {
			return err
		}
	}
	if p := s.CurrentStep; p != nil && p.Phase == "tools" {
		if p.AssistantIndex >= 0 && p.AssistantIndex < len(s.Messages) && s.Messages[p.AssistantIndex].Role == "assistant" {
			if err = d.insertEntry(tx, s.ID, step, 0, s.Messages[p.AssistantIndex]); err != nil {
				return err
			}
		}
		for i := range p.Calls {
			if err = d.saveCall(tx, s.ID, step, i+1, &p.Calls[i]); err != nil {
				return err
			}
		}
		if p.RecoveryProbe != nil {
			if err = d.saveCall(tx, s.ID, step, -1, &p.RecoveryProbe.Call); err != nil {
				return err
			}
		}
	}
	if s.AppliedRecoveryID != "" {
		if err = changed(tx.Exec("UPDATE control_requests SET applied=1 WHERE task_id=? AND id=? AND kind='recovery' AND decision IN ('skip','retry') AND applied=0", s.ID, s.AppliedRecoveryID)); err != nil {
			return err
		}
	}
	if err = d.consumeSteering(tx, s); err != nil {
		return err
	}
	if err = d.publishSessionView(tx, s); err != nil {
		return err
	}
	payload, err := d.encodeCheckpoint(tx, s, dispatch)
	if err != nil {
		return err
	}
	if err = changed(tx.Exec(`UPDATE task_checkpoints SET revision=?,payload=? WHERE task_id=? AND revision=?`, s.Revision, payload, s.ID, s.Revision-1)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return nil
}
