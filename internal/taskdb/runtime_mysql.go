// The checkpoint, session WAL advance, and task progress share a single commit.
// Conversation bodies live in local active.jsonl/sealed segments and COS; SQL
// stores only control metadata, watermarks, segment addresses and discrete refs.
package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// insertInitialRuntime stores only the queued revision-0 checkpoint skeleton.
// HTTP admission never writes to the worker's local active.jsonl or advances
// sessions.committed_seq; the worker appends the task goal when execution starts.
func (d *DB) insertInitialRuntime(tx *sql.Tx, s taskstate.State) error {
	payload, err := d.encodeCheckpoint(tx, s, nil, 0, nil, nil)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO task_checkpoints(task_id,revision,payload) VALUES(?,0,?) ON DUPLICATE KEY UPDATE task_id=VALUES(task_id)`, s.ID, payload)
	return err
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
	return d.runtimeCheckpoint(id, -1, nil, nil, false)
}

func (d *DB) RuntimeCheckpointWithMessages(id string, revision int64, messages []taskstate.Message, seqs []int64) (taskstate.State, error) {
	if revision < 0 {
		return taskstate.State{}, fmt.Errorf("invalid snapshot revision")
	}
	return d.runtimeCheckpoint(id, revision, messages, seqs, false)
}

func (d *DB) RuntimeCheckpointFromPreviousMessages(id string, revision int64, messages []taskstate.Message, seqs []int64) (taskstate.State, error) {
	if revision < 0 {
		return taskstate.State{}, fmt.Errorf("invalid snapshot revision")
	}
	return d.runtimeCheckpoint(id, revision, messages, seqs, true)
}

func (d *DB) runtimeCheckpoint(id string, expected int64, supplied []taskstate.Message, suppliedSeqs []int64, previous bool) (taskstate.State, error) {
	var payload []byte
	var revision, firstSeq, committedSeq, archivedSeq int64
	var session, status string
	tx, err := d.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return taskstate.State{}, err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT c.payload,t.reported_revision,t.session_id,t.status,t.first_seq,s.committed_seq,s.archived_seq
		FROM tasks t
		JOIN sessions s ON s.id=t.session_id
		JOIN task_checkpoints c ON c.task_id=t.id AND c.revision=t.reported_revision
		WHERE t.id=?`, id).Scan(&payload, &revision, &session, &status, &firstSeq, &committedSeq, &archivedSeq)
	if err != nil {
		return taskstate.State{}, err
	}
	if expected >= 0 && (expected > revision || !previous && revision != expected) {
		return taskstate.State{}, ErrConflict
	}
	s, err := d.readCheckpoint(context.Background(), tx, payload, id, firstSeq, committedSeq, archivedSeq, supplied, suppliedSeqs, previous)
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
	Step int
	Data []byte
}

func (d *DB) RuntimeObject(task, id string) (RuntimeObject, error) {
	var o RuntimeObject
	var sha string
	err := d.QueryRow(`SELECT object_id,kind,step_no,byte_size,body_sha FROM objects WHERE task_id=? AND object_id=?`, task, id).Scan(&o.ID, &o.Kind, &o.Step, &o.Size, &sha)
	if err == nil {
		o.Data, err = d.content.GetContent(context.Background(), sha)
	}
	return o, err
}

var diagnosticLog = slog.New(slog.NewJSONHandler(os.Stderr, nil))

func (d *DB) SaveRuntime(s *taskstate.State, owner string, objects map[string]RuntimeObject, dispatch bool) error {
	if s == nil {
		return fmt.Errorf("nil task state")
	}
	if err := s.ValidateContext(); err != nil {
		return err
	}
	if d.logs == nil {
		return fmt.Errorf("session log store is not configured")
	}
	var proofs dispatchEvidence
	if dispatch {
		var err error
		proofs, err = d.prepareDispatch(context.Background(), *s)
		if err != nil {
			return err
		}
	}
	tx, err := d.beginAdmission()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = d.lockSession(tx, s.SessionID); err != nil {
		return err
	}
	if err = d.checkTransition(tx, *s); err != nil {
		return err
	}
	var prevCommitted int64
	if err = tx.QueryRow(`SELECT committed_seq FROM sessions WHERE id=?`, s.SessionID).Scan(&prevCommitted); err != nil {
		return err
	}
	var firstSeq, lastSeq int64
	var finalAnswerRef string
	if err = tx.QueryRow(`SELECT first_seq,last_seq,final_answer_ref FROM tasks WHERE id=?`, s.ID).Scan(&firstSeq, &lastSeq, &finalAnswerRef); err != nil {
		return err
	}

	// Read previous checkpoint metadata (step assistant seq + done call seqs) so
	// repeated saves within one step never duplicate log records.
	var prevStepAsstSeq int64
	var prevCallResultSeqs map[string]int64
	var prevStepNum int
	var prevPayload []byte
	if err = tx.QueryRow(`SELECT payload FROM task_checkpoints WHERE task_id=? AND revision=?`, s.ID, s.Revision-1).Scan(&prevPayload); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(prevPayload) > 0 {
		var prev compactCheckpoint
		if json.Unmarshal(prevPayload, &prev) == nil && prev.State.CurrentStep != nil {
			prevStepNum = prev.State.CurrentStep.Number
			prevStepAsstSeq = prev.StepAssistantSeq
			prevCallResultSeqs = prev.CallResultSeqs
		}
	}

	step, phase := s.CompletedSteps, ""
	if s.CurrentStep != nil {
		step, phase = s.CurrentStep.Number, s.CurrentStep.Phase
	}
	if err = changed(tx.Exec(`UPDATE tasks SET status=?,pause_reason=?,step=?,phase=?,reported_revision=?,closed_step=?,error=?,updated_at=? WHERE id=? AND owner=? AND (lease_until IS NULL OR lease_until>UTC_TIMESTAMP(6)) AND reported_revision=? AND session_id=?`,
		s.Status, s.PauseReason, step, phase, s.Revision, s.CompletedSteps, s.Error, now(), s.ID, owner, s.Revision-1, s.SessionID)); err != nil {
		return err
	}
	if dispatch {
		if err = checkCancellation(tx, s.ID, ErrDispatchCancelled); err != nil {
			return err
		}
	}
	for _, o := range objects {
		if o.Data == nil {
			return fmt.Errorf("runtime object %s missing body bytes", o.ID)
		}
		if taskstate.Hash(o.Data) != o.ID {
			return fmt.Errorf("object digest mismatch")
		}
		objStep := o.Step
		if objStep == 0 {
			objStep = step
		}
		if _, err = d.storeTaskObject(tx, s.ID, o.Kind, objStep, o.ID, o.Data); err != nil {
			return err
		}
	}

	// Prepare parallel sequence slice for s.Messages without mutating caller on rollback.
	seqs := make([]int64, len(s.Messages))
	copy(seqs, s.MessageSeqs)
	committed := prevCommitted
	var pendingRecords []sessionarchive.Record
	appendLog := func(stepNo, posNo int, m taskstate.Message) int64 {
		committed++
		pendingRecords = append(pendingRecords, sessionarchive.Record{
			Seq:      committed,
			TaskID:   s.ID,
			Step:     stepNo,
			Position: posNo,
			Message:  m,
		})
		if firstSeq == 0 {
			firstSeq = committed
		}
		lastSeq = committed
		return committed
	}

	// 1. Log task goal on the task's first committed runtime write.
	if s.Goal != "" && firstSeq == 0 {
		goalSeq := appendLog(0, 0, taskstate.Message{Role: "user", Content: &s.Goal})
		for i := len(s.Messages) - 1; i >= 0; i-- {
			if seqs[i] == 0 && s.Messages[i].Role == "user" && s.Messages[i].Content != nil && *s.Messages[i].Content == s.Goal {
				seqs[i] = goalSeq
				break
			}
		}
	} else if s.Goal != "" && firstSeq > 0 && s.CompletedSteps == 0 && s.CurrentStep == nil && len(s.SteeringIDs) == 0 {
		// Rebind the initial goal message in s.Messages if agent just built messages after revision 1.
		hasFirst := false
		for _, sq := range seqs {
			if sq == firstSeq {
				hasFirst = true
				break
			}
		}
		if !hasFirst {
			for i := len(s.Messages) - 1; i >= 0; i-- {
				if seqs[i] == 0 && s.Messages[i].Role == "user" && s.Messages[i].Content != nil && *s.Messages[i].Content == s.Goal {
					seqs[i] = firstSeq
					break
				}
			}
		}
	}

	// 2. Log newly consumed steering messages and record their applied_seq in control_requests.
	if len(s.SteeringIDs) > 0 {
		if len(s.SteeringIDs) > len(s.Messages) {
			return fmt.Errorf("missing steering messages")
		}
		var priorSteer int
		if err = tx.QueryRow(`SELECT COUNT(*) FROM control_requests WHERE task_id=? AND kind='steer' AND applied=1`, s.ID).Scan(&priorSteer); err != nil {
			return err
		}
		base := len(s.Messages) - len(s.SteeringIDs)
		for i, id := range s.SteeringIDs {
			m := s.Messages[base+i]
			if m.Role != "user" || m.Content == nil {
				return fmt.Errorf("invalid steering message")
			}
			seq := appendLog(s.CompletedSteps, -(priorSteer + i + 1), m)
			if err = changed(tx.Exec(`UPDATE control_requests SET applied=1,applied_seq=? WHERE id=? AND task_id=? AND kind='steer' AND applied=0`, seq, id, s.ID)); err != nil {
				return err
			}
			seqs[base+i] = seq
		}
	}

	// 3. Log assistant decision and completed tool call receipts for the current tool step.
	var stepAsstSeq int64
	var callResultSeqs map[string]int64
	if p := s.CurrentStep; p != nil && p.Phase == "tools" {
		if prevStepNum == p.Number {
			stepAsstSeq = prevStepAsstSeq
			if len(prevCallResultSeqs) > 0 {
				callResultSeqs = make(map[string]int64, len(prevCallResultSeqs))
				for k, v := range prevCallResultSeqs {
					callResultSeqs[k] = v
				}
			}
		}
		if p.AssistantIndex >= 0 && p.AssistantIndex < len(s.Messages) && s.Messages[p.AssistantIndex].Role == "assistant" {
			if seqs[p.AssistantIndex] > 0 {
				stepAsstSeq = seqs[p.AssistantIndex]
			} else if stepAsstSeq > 0 {
				seqs[p.AssistantIndex] = stepAsstSeq
			} else {
				stepAsstSeq = appendLog(p.Number, 0, s.Messages[p.AssistantIndex])
				seqs[p.AssistantIndex] = stepAsstSeq
			}
		}
		for i := range p.Calls {
			c := &p.Calls[i]
			if c.Status != "done" {
				continue
			}
			if _, err = tx.Exec(`UPDATE control_requests SET applied=1 WHERE task_id=? AND step_no=? AND kind='approval' AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.call_id'))=?`, s.ID, p.Number, c.ID); err != nil {
				return err
			}
			if c.Result != nil && c.Result.Source == "user_verified" {
				if _, err = tx.Exec(`UPDATE control_requests SET applied=1 WHERE task_id=? AND step_no=? AND kind='recovery' AND binding=? AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.call_id'))=?`, s.ID, p.Number, c.Identity, c.ID); err != nil {
					return err
				}
			}
			if callResultSeqs == nil {
				callResultSeqs = map[string]int64{}
			}
			seq := callResultSeqs[c.ID]
			if seq == 0 {
				b, e := json.Marshal(c.Result)
				if e != nil {
					return e
				}
				content := string(b)
				seq = appendLog(p.Number, i+1, taskstate.Message{Role: "tool", ToolCallID: c.ID, Content: &content})
				callResultSeqs[c.ID] = seq
			}
			startIdx := 0
			if p.AssistantIndex >= 0 && p.AssistantIndex < len(s.Messages) {
				startIdx = p.AssistantIndex + 1
			}
			for j := startIdx; j < len(s.Messages); j++ {
				if s.Messages[j].Role == "tool" && s.Messages[j].ToolCallID == c.ID {
					seqs[j] = seq
					break
				}
			}
		}
		if p.RecoveryProbe != nil && p.RecoveryProbe.Call.Status == "done" {
			pc := &p.RecoveryProbe.Call
			if _, err = tx.Exec(`UPDATE control_requests SET applied=1 WHERE task_id=? AND step_no=? AND kind='approval' AND JSON_UNQUOTE(JSON_EXTRACT(payload,'$.call_id'))=?`, s.ID, p.Number, pc.ID); err != nil {
				return err
			}
		}
	}

	// 4. On task completion, ensure final assistant message is logged and store final_answer_ref.
	if s.Status == "completed" && len(s.Messages) > 0 {
		lastIdx := len(s.Messages) - 1
		lastMsg := s.Messages[lastIdx]
		if lastMsg.Role == "assistant" {
			if seqs[lastIdx] == 0 {
				seqs[lastIdx] = appendLog(s.CompletedSteps, 0, lastMsg)
			}
			b, e := json.Marshal(lastMsg)
			if e != nil {
				return e
			}
			sha := taskstate.Hash(b)
			if _, err = d.storeTaskObject(tx, s.ID, "final_answer", s.CompletedSteps, sha, b); err != nil {
				return err
			}
			finalAnswerRef = contentReferencePrefix + sha
		}
	}

	if s.AppliedRecoveryID != "" {
		if err = changed(tx.Exec("UPDATE control_requests SET applied=1 WHERE task_id=? AND id=? AND kind='recovery' AND decision IN ('skip','retry') AND applied=0", s.ID, s.AppliedRecoveryID)); err != nil {
			return err
		}
	}

	// 5. Append & fsync local active.jsonl BEFORE updating sessions.committed_seq.
	if len(pendingRecords) > 0 {
		if err = d.logs.AppendCommitted(s.SessionID, prevCommitted, pendingRecords); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE sessions SET committed_seq=? WHERE id=?`, committed, s.SessionID); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`UPDATE tasks SET first_seq=?,last_seq=?,final_answer_ref=? WHERE id=?`, firstSeq, lastSeq, finalAnswerRef, s.ID); err != nil {
		return err
	}

	if err = d.publishSessionView(tx, *s); err != nil {
		return err
	}
	payload, err := d.encodeCheckpoint(tx, *s, seqs, stepAsstSeq, callResultSeqs, proofs)
	if err != nil {
		return err
	}
	if err = changed(tx.Exec(`UPDATE task_checkpoints SET revision=?,payload=? WHERE task_id=? AND revision=?`, s.Revision, payload, s.ID, s.Revision-1)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.MessageSeqs = seqs
	s.FirstSeq = firstSeq
	return nil
}
