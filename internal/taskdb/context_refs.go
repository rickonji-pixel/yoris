// Durable model inputs share immutable entry bytes and small content-addressed
// objects. Checkpoints store the ordered references, including dynamic prefixes.
package taskdb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type messageRef struct {
	Start  int64  `json:"s,omitempty"`
	End    int64  `json:"e,omitempty"`
	Object string `json:"o,omitempty"`
}
type compactCheckpoint struct {
	ReceiptsByEntry bool   `json:"receipts_by_entry,omitempty"`
	ProbeResult     string `json:"probe_result,omitempty"`

	GoalRef       string            `json:"goal_ref,omitempty"`
	TaskMemoryRef string            `json:"task_memory_ref,omitempty"`
	RecoveryRefs  map[string]string `json:"recovery_refs,omitempty"`
	CallRefs      map[string]string `json:"call_refs,omitempty"`
	State         taskstate.State   `json:"state"`
	Refs          []messageRef      `json:"messages,omitempty"`
	Summary       string            `json:"summary,omitempty"`
	Memory        string            `json:"memory,omitempty"`
}

// Keep private reference fragments in a separate hash domain from user-visible artifacts.
func inputObjectID(b []byte) string {
	h := sha256.New()
	h.Write([]byte("model-input\x00"))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}
func (d *DB) objectBytes(tx *sql.Tx, task string, b []byte) (string, error) {
	h := inputObjectID(b)
	var archived int
	err := tx.QueryRow("SELECT archived FROM objects WHERE task_id=? AND object_id=?", task, h).Scan(&archived)
	if err == nil {
		if archived == 2 {
			if _, err = d.content.PutContent(context.Background(), b); err != nil {
				return "", err
			}
			_, err = tx.Exec("UPDATE objects SET archived=0 WHERE task_id=? AND object_id=? AND archived=2", task, h)
			if err != nil {
				return "", err
			}
		}
		return h, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	sha, err := d.content.PutContent(context.Background(), b)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec("INSERT INTO objects(task_id,object_id,kind,byte_size,storage_key,body_sha) VALUES(?,?,'model_input',?,'',?)", task, h, len(b), sha)
	return h, err
}
func refBytes(content ContentStore, tx *sql.Tx, task, object string) ([]byte, error) {
	var sha string
	var archived int
	if err := tx.QueryRow("SELECT body_sha,archived FROM objects WHERE task_id=? AND object_id=? AND kind='model_input'", task, object).Scan(&sha, &archived); err != nil {
		return nil, err
	}
	b, err := content.GetContent(context.Background(), sha)
	if archived == 1 {
		err = publishedError(sha, err)
	}
	if err != nil {
		return nil, err
	}
	if inputObjectID(b) != object {
		return nil, fmt.Errorf("corrupt input object %s", object)
	}
	return b, nil
}
func (d *DB) encodeRefs(tx *sql.Tx, session, task string, msgs []json.RawMessage) ([]messageRef, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	// Use indexed lookups only for the active messages, never scan session history.
	seqs := map[string]int64{}
	hashes := make([]string, len(msgs))
	var unique []string
	for i, b := range msgs {
		h := taskstate.Hash(b)
		hashes[i] = h
		if _, ok := seqs[h]; !ok {
			seqs[h] = 0
			unique = append(unique, h)
		}
	}
	for start := 0; start < len(unique); start += 256 {
		hs := unique[start:min(len(unique), start+256)]
		args := []any{session}
		for _, h := range hs {
			args = append(args, h)
		}
		q := "SELECT message_hash,IF(COUNT(*)=1,MIN(context_seq),0) FROM entries WHERE session_id=? AND message_hash IN (" + strings.TrimSuffix(strings.Repeat("?,", len(hs)), ",") + ") GROUP BY message_hash"
		rows, err := tx.Query(q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var h string
			var n int64
			if err = rows.Scan(&h, &n); err != nil {
				rows.Close()
				return nil, err
			}
			seqs[h] = n
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	var refs []messageRef
	for i, h := range hashes {
		// Identical input can occur at different coordinates. When a unique
		// original cannot be inferred, freeze its bytes without attributing it to a guessed row.
		n := seqs[h]
		if n == 0 {
			k, err := d.objectBytes(tx, task, msgs[i])
			if err != nil {
				return nil, err
			}
			refs = append(refs, messageRef{Object: k})
			continue
		}
		if l := len(refs); l > 0 && refs[l-1].End == n-1 && refs[l-1].Start > 0 {
			refs[l-1].End = n
		} else {
			refs = append(refs, messageRef{Start: n, End: n})
		}
	}
	return refs, nil
}
func (entries *entryReader) decodeRefs(ctx context.Context, tx *sql.Tx, session, task string, refs []messageRef) ([]json.RawMessage, error) {
	var msgs []json.RawMessage
	for _, r := range refs {
		if r.Object != "" {
			if b, ok := entries.objects[r.Object]; ok {
				msgs = append(msgs, b)
				continue
			}
			b, err := refBytes(entries.content, tx, task, r.Object)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, b)
			continue
		}
		if r.Start <= 0 || r.End < r.Start {
			return nil, fmt.Errorf("invalid entry range")
		}
		rows, err := tx.QueryContext(ctx, "SELECT e.context_seq,"+archiveColumns+" FROM entries e "+archiveJoin+" WHERE e.session_id=? AND e.context_seq BETWEEN ? AND ? ORDER BY e.context_seq", session, r.Start, r.End)
		if err != nil {
			return nil, err
		}
		next := r.Start
		for rows.Next() {
			var n int64
			var row storedEntry
			if err = rows.Scan(row.scan(&n)...); err != nil {
				rows.Close()
				return nil, err
			}
			if n != next {
				rows.Close()
				return nil, fmt.Errorf("missing entry %d", next)
			}
			m, e := entries.message(ctx, session, n, row)
			if e != nil {
				rows.Close()
				return nil, e
			}
			wire, e := json.Marshal(m)
			if e != nil {
				rows.Close()
				return nil, e
			}
			msgs = append(msgs, wire)
			next++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if next != r.End+1 {
			return nil, fmt.Errorf("missing entry %d", next)
		}
	}
	return msgs, nil
}
func (d *DB) encodeCheckpoint(tx *sql.Tx, s taskstate.State, dispatch bool) ([]byte, error) {
	parts := make([]json.RawMessage, len(s.Messages))
	for i, m := range s.Messages {
		b, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		parts[i] = b
	}
	refs, err := d.encodeRefs(tx, s.SessionID, s.ID, parts)
	if err != nil {
		return nil, err
	}
	s.Messages = nil
	c := compactCheckpoint{State: s, Refs: refs}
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
			if err = d.freezeCall(tx, s.ID, call, &c, dispatch); err != nil {
				return nil, err
			}
			if call.Status == "done" {
				call.Result = nil
				c.ReceiptsByEntry = true
			}
		}
		if p.RecoveryProbe != nil {
			probe := *p.RecoveryProbe
			if err = d.freezeCall(tx, s.ID, &probe.Call, &c, dispatch); err != nil {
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
func (d *DB) readCheckpoint(ctx context.Context, tx *sql.Tx, payload []byte, id string, supplied []taskstate.Message, previous bool) (taskstate.State, error) {
	var c compactCheckpoint
	if err := json.Unmarshal(payload, &c); err != nil {
		return c.State, err
	}
	if c.State.ID == "" {
		return taskstate.Decode(payload, id)
	} // v1/v2 checkpoint or initial submission
	if id != c.State.ID {
		return taskstate.State{}, fmt.Errorf("checkpoint task mismatch")
	}
	entries := entryReader{source: d.reader, content: d.content}
	if previous {
		if err := entries.seed(supplied); err != nil {
			return c.State, err
		}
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
	if supplied != nil && !previous {
		if err := verifyMessages(ctx, tx, c.State.SessionID, c.Refs, supplied); err != nil {
			return c.State, err
		}
		c.State.Messages = supplied
	} else {
		msgs, err := entries.decodeRefs(ctx, tx, c.State.SessionID, id, c.Refs)
		if err != nil {
			return taskstate.State{}, err
		}
		for _, b := range msgs {
			var m taskstate.Message
			if err = json.Unmarshal(b, &m); err != nil {
				return taskstate.State{}, err
			}
			c.State.Messages = append(c.State.Messages, m)
		}
	}
	var err error
	if p := c.State.CurrentStep; p != nil {
		if c.ReceiptsByEntry {
			for i := range p.Calls {
				call := &p.Calls[i]
				if call.Status != "done" {
					continue
				}
				var seq int64
				var row storedEntry
				if err = tx.QueryRowContext(ctx, "SELECT e.context_seq,"+archiveColumns+" FROM entries e "+archiveJoin+" WHERE e.task_id=? AND e.step_no=? AND e.position_no=? AND e.role='tool'", id, p.Number, i+1).Scan(row.scan(&seq)...); err != nil {
					return c.State, err
				}
				m, err := entries.message(ctx, c.State.SessionID, seq, row)
				if err != nil {
					return c.State, err
				}
				if m.Content == nil {
					return c.State, fmt.Errorf("missing tool receipt at %d", seq)
				}
				var r tool.Response
				if err = json.Unmarshal([]byte(*m.Content), &r); err != nil {
					return c.State, err
				}
				call.Result = &r
			}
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
	return taskstate.Decode(b, id)
}

type requestManifest struct {
	Shape    string       `json:"shape"`
	Offset   int          `json:"offset"`
	Messages []messageRef `json:"messages"`
	Digest   string       `json:"sha256"`
}

// The recorder receives compact json.Marshal output. Keep the exact envelope
// bytes around the messages array, including tool definitions and model options.
func (d *DB) encodeRequest(tx *sql.Tx, session, task string, body []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	for dec.More() {
		key, e := dec.Token()
		if e != nil {
			return nil, e
		}
		var value json.RawMessage
		if e = dec.Decode(&value); e != nil {
			return nil, e
		}
		if key != "messages" {
			continue
		}
		var msgs []json.RawMessage
		if e = json.Unmarshal(value, &msgs); e != nil {
			return nil, e
		}
		stop := int(dec.InputOffset())
		start := stop - len(value)
		shape := append(bytes.Clone(body[:start]), body[stop:]...)
		obj, e := d.objectBytes(tx, task, shape)
		if e != nil {
			return nil, e
		}
		refs, e := d.encodeRefs(tx, session, task, msgs)
		if e != nil {
			return nil, e
		}
		return json.Marshal(requestManifest{Shape: obj, Offset: start, Messages: refs, Digest: taskstate.Hash(body)})
	}
	return nil, fmt.Errorf("model request missing messages")
}
func (d *DB) AttemptBody(id int64) ([]byte, error) {
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var task, session string
	var raw []byte
	err = tx.QueryRow("SELECT a.task_id,t.session_id,a.input_refs FROM model_attempts a JOIN tasks t ON t.id=a.task_id WHERE a.id=?", id).Scan(&task, &session, &raw)
	if err != nil {
		return nil, err
	}
	var m requestManifest
	if err = json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	shape, err := refBytes(d.content, tx, task, m.Shape)
	if err != nil {
		return nil, err
	}
	entries := entryReader{source: d.reader, content: d.content}
	msgs, err := entries.decodeRefs(context.Background(), tx, session, task, m.Messages)
	if err != nil {
		return nil, err
	}
	if m.Offset < 0 || m.Offset > len(shape) {
		return nil, fmt.Errorf("invalid request shape")
	}
	b := bytes.NewBuffer(nil)
	b.Write(shape[:m.Offset])
	b.WriteByte('[')
	for i, part := range msgs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(part)
	}
	b.WriteByte(']')
	b.Write(shape[m.Offset:])
	if taskstate.Hash(b.Bytes()) != m.Digest {
		return nil, fmt.Errorf("replayed input digest mismatch")
	}
	return b.Bytes(), nil
}
