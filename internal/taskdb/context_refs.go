// Checkpoints store slim control state (inlining task_memory and small
// synthetic/call payloads) plus ordered session-log sequence ranges.
// Only oversized payloads (> 32 KiB) spill to objects/<sha[:2]>/<sha>.
package taskdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type messageRef struct {
	Start   int64              `json:"s,omitempty"`
	End     int64              `json:"e,omitempty"`
	Summary bool               `json:"sum,omitempty"` // hydrate from sessions.summary (single source of truth)
	Goal    bool               `json:"goal,omitempty"`
	Message *taskstate.Message `json:"m,omitempty"` // inline synthetic message (<= 32 KiB)
	Object  string             `json:"o,omitempty"` // spilled synthetic message (> 32 KiB)
}

type compactCheckpoint struct {
	StepAssistantSeq int64             `json:"step_assistant_seq,omitempty"`
	CallResultSeqs   map[string]int64  `json:"call_result_seqs,omitempty"`
	CallRefs         map[string]string `json:"call_refs,omitempty"`
	State            taskstate.State   `json:"state"`
	Refs             []messageRef      `json:"messages,omitempty"`
}

// Keep private spilled objects in a separate hash domain from user-visible artifacts.
func inputObjectID(b []byte) string {
	h := sha256.New()
	h.Write([]byte("model-input\x00"))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func (d *DB) objectBytes(tx *sql.Tx, task string, b []byte) (string, error) {
	return d.storeTaskObject(tx, task, "model_input", 0, inputObjectID(b), b)
}

func (d *DB) storeTaskObject(tx *sql.Tx, task, kind string, step int, objectID string, b []byte) (string, error) {
	var archived int
	err := tx.QueryRow("SELECT archived FROM objects WHERE task_id=? AND object_id=?", task, objectID).Scan(&archived)
	if err == nil {
		if archived == 2 {
			if _, err = d.content.PutContent(context.Background(), b); err != nil {
				return "", err
			}
			_, err = tx.Exec("UPDATE objects SET archived=0 WHERE task_id=? AND object_id=? AND archived=2", task, objectID)
			if err != nil {
				return "", err
			}
		}
		return objectID, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	sha, err := d.content.PutContent(context.Background(), b)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec("INSERT INTO objects(task_id,object_id,kind,step_no,byte_size,body_sha) VALUES(?,?,?,?,?,?)", task, objectID, kind, step, len(b), sha)
	return objectID, err
}

func refBytes(content ContentStore, tx *sql.Tx, task, object string) ([]byte, error) {
	var sha string
	var archived int
	if err := tx.QueryRow("SELECT body_sha,archived FROM objects WHERE task_id=? AND object_id=?", task, object).Scan(&sha, &archived); err != nil {
		return nil, err
	}
	b, err := content.GetContent(context.Background(), sha)
	if archived == 1 {
		err = publishedError(sha, err)
	}
	if err != nil {
		return nil, err
	}
	if inputObjectID(b) != object && taskstate.Hash(b) != object {
		return nil, fmt.Errorf("corrupt input object %s", object)
	}
	return b, nil
}

// encodeRefsFromSeqs collapses contiguous session log sequences into compact
// ranges, points summary/pinned-goal slots at sessions.summary / tasks.goal,
// inlines small synthetic messages, and spills only messages > 32 KiB.
func (d *DB) encodeRefsFromSeqs(tx *sql.Tx, s taskstate.State, seqs []int64) ([]messageRef, error) {
	if len(s.Messages) == 0 {
		return nil, nil
	}
	hasSummary := s.Context != nil && s.Context.SessionManaged && s.Context.SessionVersion > 0
	var refs []messageRef
	for i, m := range s.Messages {
		var seq int64
		if i < len(seqs) {
			seq = seqs[i]
		}
		if seq <= 0 {
			if hasSummary && i == 1 && m.Role == "user" && m.Content != nil && *m.Content == s.Context.SessionSummary {
				refs = append(refs, messageRef{Summary: true})
				continue
			}
			if hasSummary && s.Context.PinnedGoal && i == 2 && m.Role == "user" && m.Content != nil && *m.Content == s.Goal {
				refs = append(refs, messageRef{Goal: true})
				continue
			}
			b, err := json.Marshal(m)
			if err != nil {
				return nil, err
			}
			if len(b) <= InlineBodyLimit {
				msgCopy := m
				refs = append(refs, messageRef{Message: &msgCopy})
				continue
			}
			k, err := d.objectBytes(tx, s.ID, b)
			if err != nil {
				return nil, err
			}
			refs = append(refs, messageRef{Object: k})
			continue
		}
		if l := len(refs); l > 0 && refs[l-1].Start > 0 && refs[l-1].End == seq-1 {
			refs[l-1].End = seq
		} else {
			refs = append(refs, messageRef{Start: seq, End: seq})
		}
	}
	return refs, nil
}

func (d *DB) decodeRefs(ctx context.Context, tx *sql.Tx, task, goal, summary string, refs []messageRef, logReader *sessionLogReader) ([]taskstate.Message, []int64, error) {
	var msgs []taskstate.Message
	var seqs []int64
	for _, r := range refs {
		switch {
		case r.Summary:
			text := summary
			msgs = append(msgs, taskstate.Message{Role: "user", Content: &text})
			seqs = append(seqs, 0)
		case r.Goal:
			text := goal
			msgs = append(msgs, taskstate.Message{Role: "user", Content: &text})
			seqs = append(seqs, 0)
		case r.Message != nil:
			msgs = append(msgs, *r.Message)
			seqs = append(seqs, 0)
		case r.Object != "":
			b, err := refBytes(d.content, tx, task, r.Object)
			if err != nil {
				return nil, nil, err
			}
			var m taskstate.Message
			if err = json.Unmarshal(b, &m); err != nil {
				return nil, nil, err
			}
			msgs = append(msgs, m)
			seqs = append(seqs, 0)
		default:
			records, err := logReader.readRange(ctx, tx, r.Start, r.End)
			if err != nil {
				return nil, nil, err
			}
			for _, rec := range records {
				if rec.Missing {
					return nil, nil, fmt.Errorf("%w: session log seq %d confirmed missing", sessionarchive.ErrContentUnavailable, rec.Seq)
				}
				msgs = append(msgs, rec.Message)
				seqs = append(seqs, rec.Seq)
			}
		}
	}
	return msgs, seqs, nil
}

func (d *DB) encodeCheckpoint(tx *sql.Tx, s taskstate.State, seqs []int64, stepAsstSeq int64, callResultSeqs map[string]int64, proofs dispatchEvidence) ([]byte, error) {
	refs, err := d.encodeRefsFromSeqs(tx, s, seqs)
	if err != nil {
		return nil, err
	}
	s.Messages = nil
	// Goal lives in tasks.goal and SessionSummary lives in sessions.summary;
	// do not duplicate them inside task_checkpoints.
	s.Goal = ""
	c := compactCheckpoint{
		StepAssistantSeq: stepAsstSeq,
		CallResultSeqs:   callResultSeqs,
		State:            s,
		Refs:             refs,
	}
	if p := s.CurrentStep; p != nil {
		frozen := *p
		frozen.Calls = append([]taskstate.Call(nil), p.Calls...)
		for i := range frozen.Calls {
			call := &frozen.Calls[i]
			if err = d.freezeCall(tx, s.ID, call, &c, proofs); err != nil {
				return nil, err
			}
			if call.Status == "done" {
				call.Result = nil
			}
		}
		c.State.CurrentStep = &frozen
	}
	if s.Context != nil {
		rc := *s.Context
		rc.SessionSummary = ""
		c.State.Context = &rc
	}
	b, err := json.Marshal(c)
	if err == nil && len(b) > taskstate.MaxBytes {
		return nil, fmt.Errorf("checkpoint too large")
	}
	return b, err
}

func (d *DB) readCheckpoint(ctx context.Context, tx *sql.Tx, payload []byte, id, goalStored, sessionSummary string, firstSeq, committedSeq, archivedSeq int64) (taskstate.State, error) {
	var c compactCheckpoint
	if err := json.Unmarshal(payload, &c); err != nil {
		return c.State, err
	}
	if c.State.ID == "" {
		return taskstate.Decode(payload, id)
	}
	if id != c.State.ID {
		return taskstate.State{}, fmt.Errorf("checkpoint task mismatch")
	}
	goal, err := d.resolveGoal(ctx, goalStored)
	if err != nil {
		return c.State, err
	}
	c.State.Goal = goal
	if c.State.Context != nil && c.State.Context.SessionManaged && c.State.Context.SessionVersion > 0 {
		c.State.Context.SessionSummary = sessionSummary
	}
	if err := d.restoreCallInputs(tx, &c, false); err != nil {
		return c.State, err
	}
	logReader := &sessionLogReader{
		source:       d.reader,
		logs:         d.logs,
		session:      c.State.SessionID,
		committedSeq: committedSeq,
		archivedSeq:  archivedSeq,
	}
	msgs, seqs, err := d.decodeRefs(ctx, tx, id, goal, sessionSummary, c.Refs, logReader)
	if err != nil {
		return taskstate.State{}, err
	}
	c.State.Messages = msgs
	if p := c.State.CurrentStep; p != nil {
		bySeq := make(map[int64]taskstate.Message, len(seqs))
		for i, seq := range seqs {
			if seq > 0 {
				bySeq[seq] = c.State.Messages[i]
			}
		}
		for i := range p.Calls {
			call := &p.Calls[i]
			if call.Status != "done" {
				continue
			}
			seq := c.CallResultSeqs[call.ID]
			if seq <= 0 {
				return c.State, fmt.Errorf("missing tool receipt sequence for call %s", call.ID)
			}
			m, ok := bySeq[seq]
			if !ok {
				recs, err := logReader.readRange(ctx, tx, seq, seq)
				if err != nil {
					return c.State, err
				}
				if recs[0].Missing {
					return c.State, fmt.Errorf("%w: tool receipt at %d", sessionarchive.ErrContentUnavailable, seq)
				}
				m = recs[0].Message
			}
			if m.Content == nil {
				return c.State, fmt.Errorf("missing tool receipt content at %d", seq)
			}
			var r tool.Response
			if err := json.Unmarshal([]byte(*m.Content), &r); err != nil {
				return c.State, err
			}
			call.Result = &r
		}
	}
	b, err := json.Marshal(c.State)
	if err != nil {
		return c.State, err
	}
	decoded, err := taskstate.Decode(b, id)
	if err != nil {
		return decoded, err
	}
	decoded.MessageSeqs = seqs
	decoded.FirstSeq = firstSeq
	return decoded, nil
}
