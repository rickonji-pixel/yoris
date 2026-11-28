// Durable model inputs share immutable entry bytes and small content-addressed
// objects. Checkpoints store the ordered references, including dynamic prefixes.
package taskdb

import (
	"bytes"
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

	State   taskstate.State `json:"state"`
	Refs    []messageRef    `json:"messages,omitempty"`
	Summary string          `json:"summary,omitempty"`
	Memory  string          `json:"memory,omitempty"`
}

// Keep private reference fragments in a separate hash domain from user-visible artifacts.
func inputObjectID(b []byte) string {
	h := sha256.New()
	h.Write([]byte("model-input\x00"))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}
func objectBytes(tx *sql.Tx, task string, b []byte) (string, error) {
	h := inputObjectID(b)
	var exists int
	err := tx.QueryRow("SELECT 1 FROM objects WHERE task_id=? AND object_id=?", task, h).Scan(&exists)
	if err == nil {
		return h, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	_, err = tx.Exec("INSERT INTO objects(task_id,object_id,kind,byte_size,storage_key,body) VALUES(?,?,'model_input',?,'',?)", task, h, len(b), b)
	return h, err
}
func refBytes(tx *sql.Tx, task, object string) ([]byte, error) {
	var b []byte
	if err := tx.QueryRow("SELECT body FROM objects WHERE task_id=? AND object_id=? AND kind='model_input'", task, object).Scan(&b); err != nil {
		return nil, err
	}
	if inputObjectID(b) != object {
		return nil, fmt.Errorf("corrupt input object %s", object)
	}
	return b, nil
}
func encodeRefs(tx *sql.Tx, session, task string, msgs []json.RawMessage) ([]messageRef, error) {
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
			k, err := objectBytes(tx, task, msgs[i])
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
func decodeRefs(tx *sql.Tx, session, task string, refs []messageRef) ([]json.RawMessage, error) {
	var msgs []json.RawMessage
	for _, r := range refs {
		if r.Object != "" {
			b, err := refBytes(tx, task, r.Object)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, b)
			continue
		}
		if r.Start <= 0 || r.End < r.Start {
			return nil, fmt.Errorf("invalid entry range")
		}
		rows, err := tx.Query("SELECT context_seq,protocol_json,content FROM entries WHERE session_id=? AND context_seq BETWEEN ? AND ? ORDER BY context_seq", session, r.Start, r.End)
		if err != nil {
			return nil, err
		}
		next := r.Start
		for rows.Next() {
			var n int64
			var b []byte
			var content *string
			if err = rows.Scan(&n, &b, &content); err != nil {
				rows.Close()
				return nil, err
			}
			if n != next {
				rows.Close()
				return nil, fmt.Errorf("missing entry %d", next)
			}
			m, e := entryMessage(b, content)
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
func encodeCheckpoint(tx *sql.Tx, s taskstate.State) ([]byte, error) {
	parts := make([]json.RawMessage, len(s.Messages))
	for i, m := range s.Messages {
		b, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		parts[i] = b
	}
	refs, err := encodeRefs(tx, s.SessionID, s.ID, parts)
	if err != nil {
		return nil, err
	}
	s.Messages = nil
	c := compactCheckpoint{State: s, Refs: refs}
	if p := s.CurrentStep; p != nil {
		frozen := *p
		frozen.Calls = append([]taskstate.Call(nil), p.Calls...)
		for i := range frozen.Calls {
			if frozen.Calls[i].Status == "done" {
				frozen.Calls[i].Result = nil
				c.ReceiptsByEntry = true
			}
		}
		if p.RecoveryProbe != nil && p.RecoveryProbe.Call.Result != nil {
			probe := *p.RecoveryProbe
			b, e := json.Marshal(probe.Call.Result)
			if e != nil {
				return nil, e
			}
			c.ProbeResult, e = objectBytes(tx, s.ID, b)
			if e != nil {
				return nil, e
			}
			probe.Call.Result = nil
			frozen.RecoveryProbe = &probe
		}
		c.State.CurrentStep = &frozen
	}
	if s.Context != nil {
		rc := *s.Context
		if rc.SessionSummary != "" {
			c.Summary, err = objectBytes(tx, s.ID, []byte(rc.SessionSummary))
			if err != nil {
				return nil, err
			}
			rc.SessionSummary = ""
		}
		if rc.SessionMemory != "" {
			c.Memory, err = objectBytes(tx, s.ID, []byte(rc.SessionMemory))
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
func readCheckpoint(tx *sql.Tx, payload []byte, id string) (taskstate.State, error) {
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
	msgs, err := decodeRefs(tx, c.State.SessionID, id, c.Refs)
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
	if p := c.State.CurrentStep; p != nil {
		if c.ReceiptsByEntry {
			for i := range p.Calls {
				call := &p.Calls[i]
				if call.Status != "done" {
					continue
				}
				var b []byte
				if err = tx.QueryRow("SELECT content FROM entries WHERE task_id=? AND step_no=? AND position_no=? AND role='tool'", id, p.Number, i+1).Scan(&b); err != nil {
					return c.State, err
				}
				var r tool.Response
				if err = json.Unmarshal(b, &r); err != nil {
					return c.State, err
				}
				call.Result = &r
			}
		}
		if c.ProbeResult != "" {
			b, e := refBytes(tx, id, c.ProbeResult)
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
			b, e := refBytes(tx, id, c.Summary)
			if e != nil {
				return taskstate.State{}, e
			}
			rc.SessionSummary = string(b)
		}
		if c.Memory != "" {
			b, e := refBytes(tx, id, c.Memory)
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
func encodeRequest(tx *sql.Tx, session, task string, body []byte) ([]byte, error) {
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
		obj, e := objectBytes(tx, task, shape)
		if e != nil {
			return nil, e
		}
		refs, e := encodeRefs(tx, session, task, msgs)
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
	shape, err := refBytes(tx, task, m.Shape)
	if err != nil {
		return nil, err
	}
	msgs, err := decodeRefs(tx, session, task, m.Messages)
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
