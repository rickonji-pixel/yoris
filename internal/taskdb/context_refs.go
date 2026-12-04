// Checkpoints store compact control state plus ordered session-log sequence
// ranges and discrete content-addressed object references (never raw bodies).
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
	Start  int64  `json:"s,omitempty"`
	End    int64  `json:"e,omitempty"`
	Object string `json:"o,omitempty"`
}

type compactCheckpoint struct {
	StepAssistantSeq int64             `json:"step_assistant_seq,omitempty"`
	CallResultSeqs   map[string]int64  `json:"call_result_seqs,omitempty"`
	ProbeResult      string            `json:"probe_result,omitempty"`
	GoalRef          string            `json:"goal_ref,omitempty"`
	TaskMemoryRef    string            `json:"task_memory_ref,omitempty"`
	RecoveryRefs     map[string]string `json:"recovery_refs,omitempty"`
	CallRefs         map[string]string `json:"call_refs,omitempty"`
	State            taskstate.State   `json:"state"`
	Refs             []messageRef      `json:"messages,omitempty"`
	Summary          string            `json:"summary,omitempty"`
	Memory           string            `json:"memory,omitempty"`
}

// Keep private reference objects in a separate hash domain from user-visible artifacts.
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
// ranges and stores only synthetic messages (seq == 0) as discrete objects.
func (d *DB) encodeRefsFromSeqs(tx *sql.Tx, task string, msgs []taskstate.Message, seqs []int64) ([]messageRef, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	var refs []messageRef
	for i, m := range msgs {
		var seq int64
		if i < len(seqs) {
			seq = seqs[i]
		}
		if seq <= 0 {
			b, err := json.Marshal(m)
			if err != nil {
				return nil, err
			}
			k, err := d.objectBytes(tx, task, b)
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

func (d *DB) decodeRefs(ctx context.Context, tx *sql.Tx, task string, refs []messageRef, logReader *sessionLogReader) ([]taskstate.Message, []int64, error) {
	var msgs []taskstate.Message
	var seqs []int64
	for _, r := range refs {
		if r.Object != "" {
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
			continue
		}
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
	return msgs, seqs, nil
}

func (d *DB) encodeCheckpoint(tx *sql.Tx, s taskstate.State, seqs []int64, stepAsstSeq int64, callResultSeqs map[string]int64, proofs dispatchEvidence) ([]byte, error) {
	refs, err := d.encodeRefsFromSeqs(tx, s.ID, s.Messages, seqs)
	if err != nil {
		return nil, err
	}
	s.Messages = nil
	c := compactCheckpoint{
		StepAssistantSeq: stepAsstSeq,
		CallResultSeqs:   callResultSeqs,
		State:            s,
		Refs:             refs,
	}
	if s.Goal != "" {
		b, e := json.Marshal(taskstate.Message{Role: "user", Content: &s.Goal})
		if e != nil {
			return nil, e
		}
		c.GoalRef, err = d.content.PutContent(context.Background(), b)
		if err != nil {
			return nil, err
		}
		c.State.Goal = ""
	}
	if s.Memory.Notes != "" || len(s.Memory.Artifacts) > 0 {
		b, e := json.Marshal(s.Memory)
		if e != nil {
			return nil, e
		}
		c.TaskMemoryRef, err = d.objectBytes(tx, s.ID, b)
		if err != nil {
			return nil, err
		}
		c.State.Memory = taskstate.Memory{}
		for _, a := range s.Memory.Artifacts {
			c.State.Memory.Artifacts = append(c.State.Memory.Artifacts, taskstate.Artifact{ID: a.ID, Location: a.Location})
		}
	}
	if p := s.CurrentStep; p != nil {
		frozen := *p
		frozen.Calls = append([]taskstate.Call(nil), p.Calls...)
		c.CallRefs = make(map[string]string)
		c.RecoveryRefs = make(map[string]string)
		for i := range frozen.Calls {
			call := &frozen.Calls[i]
			if err = d.freezeCall(tx, s.ID, call, &c, proofs); err != nil {
				return nil, err
			}
			if call.Status == "done" {
				call.Result = nil
			}
		}
		if p.RecoveryProbe != nil {
			probe := *p.RecoveryProbe
			if err = d.freezeCall(tx, s.ID, &probe.Call, &c, proofs); err != nil {
				return nil, err
			}
			if probe.Call.Result != nil {
				b, e := json.Marshal(probe.Call.Result)
				if e != nil {
					return nil, e
				}
				c.ProbeResult, e = d.objectBytes(tx, s.ID, b)
				if e != nil {
					return nil, e
				}
				probe.Call.Result = nil
			}
			frozen.RecoveryProbe = &probe
		}
		c.State.CurrentStep = &frozen
	}
	if s.Context != nil {
		rc := *s.Context
		if rc.SessionSummary != "" {
			c.Summary, err = d.objectBytes(tx, s.ID, []byte(rc.SessionSummary))
			if err != nil {
				return nil, err
			}
			rc.SessionSummary = ""
		}
		if rc.SessionMemory != "" {
			c.Memory, err = d.objectBytes(tx, s.ID, []byte(rc.SessionMemory))
			if err != nil {
				return nil, err
			}
			rc.SessionMemory = ""
		}
		c.State.Context = &rc
	}
	b, err := json.Marshal(c)
	if err == nil && len(b) > taskstate.MaxBytes {
		return nil, fmt.Errorf("checkpoint too large")
	}
	return b, err
}

func (d *DB) readCheckpoint(ctx context.Context, tx *sql.Tx, payload []byte, id string, firstSeq, committedSeq, archivedSeq int64, supplied []taskstate.Message, suppliedSeqs []int64, previous bool) (taskstate.State, error) {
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
	logReader := &sessionLogReader{
		source:       d.reader,
		logs:         d.logs,
		session:      c.State.SessionID,
		committedSeq: committedSeq,
		archivedSeq:  archivedSeq,
	}
	if previous {
		logReader.seed(supplied, suppliedSeqs)
	}
	if err := d.restoreCallInputs(tx, &c, false); err != nil {
		return c.State, err
	}
	if c.GoalRef != "" {
		m, e := readMessage(ctx, d.content, c.GoalRef)
		if e != nil {
			return c.State, publishedError(c.GoalRef, e)
		}
		if m.Content == nil {
			return c.State, fmt.Errorf("missing task goal")
		}
		c.State.Goal = *m.Content
	}
	if c.TaskMemoryRef != "" {
		b, e := refBytes(d.content, tx, id, c.TaskMemoryRef)
		if e != nil {
			return c.State, e
		}
		if e = json.Unmarshal(b, &c.State.Memory); e != nil {
			return c.State, e
		}
	}
	for call, ref := range c.RecoveryRefs {
		v := c.State.Call(call)
		if v == nil {
			return c.State, fmt.Errorf("unknown recovery evidence")
		}
		b, e := refBytes(d.content, tx, id, ref)
		if e != nil {
			return c.State, e
		}
		if e = json.Unmarshal(b, &v.Recovery); e != nil {
			return c.State, e
		}
	}
	var seqs []int64
	if supplied != nil && !previous {
		if err := verifySnapshotMessages(c.Refs, supplied, suppliedSeqs); err != nil {
			return c.State, err
		}
		c.State.Messages = supplied
		seqs = append([]int64(nil), suppliedSeqs...)
	} else {
		msgs, s, err := d.decodeRefs(ctx, tx, id, c.Refs, logReader)
		if err != nil {
			return taskstate.State{}, err
		}
		c.State.Messages = msgs
		seqs = s
	}
	if p := c.State.CurrentStep; p != nil {
		// Build a quick lookup of already-loaded tool messages by seq or call_id.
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
		if c.ProbeResult != "" {
			b, e := refBytes(d.content, tx, id, c.ProbeResult)
			if e != nil {
				return c.State, e
			}
			if p.RecoveryProbe == nil {
				return c.State, fmt.Errorf("missing recovery probe")
			}
			if e = json.Unmarshal(b, &p.RecoveryProbe.Call.Result); e != nil {
				return c.State, e
			}
		}
	}
	if rc := c.State.Context; rc != nil {
		if c.Summary != "" {
			b, e := refBytes(d.content, tx, id, c.Summary)
			if e != nil {
				return taskstate.State{}, e
			}
			rc.SessionSummary = string(b)
		}
		if c.Memory != "" {
			b, e := refBytes(d.content, tx, id, c.Memory)
			if e != nil {
				return taskstate.State{}, e
			}
			rc.SessionMemory = string(b)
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
