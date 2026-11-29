package taskdb

import (
	"context"
	"database/sql"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"encoding/json"
	"errors"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type SessionView struct {
	Version             int
	CoveredThroughSeq   int64
	Summary, MemoryView string
}
type SessionMessage struct {
	Seq     int64
	Message taskstate.Message
	TaskID  string
}

// A failed or cancelled predecessor contributes its closed protocol groups.
// A steering entry occupies the preceding step's negative position; it belongs
// with the next decision. Omit its trailing goal/steering if no decision closed.
const closedCount = "(src.step - IF(src.phase='',0,1))"

// Sessions with a confirmed lost raw tail can still accept new tasks. Never
// feed a partial historical tool group back to the model. The archived log retains
// explicit gap markers at their original coordinates.
const noInheritedGap = "NOT EXISTS (SELECT 1 FROM entries gap WHERE gap.task_id=src.id AND gap.confirmed_missing=1 AND gap.context_seq>?)"
const inheritedEntry = "(src.status='completed' OR (src.status IN ('failed','cancelled') AND " + closedCount + ">0 AND e.step_no+IF(e.position_no<0,1,0)<=" + closedCount + "))"

// SessionTail reads the current summary and the accepted tail in one snapshot.
func (d *DB) SessionTail(task string) (SessionView, []SessionMessage, error) {
	return d.sessionTail(task, 32<<20, 100000)
}
func (d *DB) sessionTail(task string, maxTailBytes int64, maxItems int) (SessionView, []SessionMessage, error) {
	var v SessionView
	tx, err := d.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return v, nil, err
	}
	defer tx.Rollback()
	var session string
	var ord int64
	if err = tx.QueryRow("SELECT session_id,session_seq FROM tasks WHERE id=?", task).Scan(&session, &ord); err != nil {
		return v, nil, err
	}
	err = tx.QueryRow("SELECT version,covered_through_seq,summary,memory_view FROM context_views WHERE session_id=?", session).Scan(&v.Version, &v.CoveredThroughSeq, &v.Summary, &v.MemoryView)
	if err != nil && err != sql.ErrNoRows {
		return v, nil, err
	}
	var digest string
	for _, field := range []*string{&v.Summary, &v.MemoryView} {
		if *field != "" {
			digest = *field
			b, e := d.content.GetContent(context.Background(), digest)
			if e != nil {
				if errors.Is(e, sessionarchive.ErrContentUnavailable) {
					var published bool
					if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM objects o JOIN tasks t ON t.id=o.task_id WHERE t.session_id=? AND o.body_sha=? AND o.archived=1)", session, digest).Scan(&published); err != nil {
						return v, nil, err
					}
					if published {
						e = publishedError(digest, e)
					}
				}
				return v, nil, e
			}
			*field = string(b)
		}
	}
	// Natural steady-state size is governed by the model's watermark. A newly
	// migrated session can have years of raw entries and no session-wide summary.
	// Bound both the query and allocations even when somebody opens such a session.
	const pageSize = 64
	after := v.CoveredThroughSeq
	var size int64
	var items []SessionMessage
	entries := entryReader{source: d.reader, content: d.content}
	if messages := d.snapshotMessages(context.Background(), tx, session, ord-1, after); len(messages) > 0 {
		if err := entries.seed(messages); err != nil {
			return v, nil, err
		}
	}
	for {
		rows, e := tx.Query(`SELECT e.context_seq,e.task_id,`+archiveColumns+` FROM entries e `+archiveJoin+` JOIN tasks src ON src.id=e.task_id WHERE e.session_id=? AND e.context_seq>? AND src.session_seq<? AND `+inheritedEntry+` AND `+noInheritedGap+` ORDER BY e.context_seq LIMIT ?`, session, after, ord, v.CoveredThroughSeq, pageSize)
		if e != nil {
			return v, nil, e
		}
		count := 0
		for rows.Next() {
			var x SessionMessage
			var row storedEntry
			if e = rows.Scan(row.scan(&x.Seq, &x.TaskID)...); e != nil {
				rows.Close()
				return v, nil, e
			}
			x.Message, e = entries.message(context.Background(), session, x.Seq, row)
			if row.missing && errors.Is(e, sessionarchive.ErrContentUnavailable) {
				// A partial tool group is not a valid model transcript. Omit all
				// inherited messages from that task; its metadata remains exportable.
				rows.Close()
				return v, nil, fmt.Errorf("inherited task %s contains an unavailable protocol entry at %d: %w", x.TaskID, x.Seq, e)
			}
			if e != nil {
				rows.Close()
				return v, nil, e
			}
			wire, e := json.Marshal(x.Message)
			if e != nil {
				rows.Close()
				return v, nil, e
			}
			size += int64(len(wire) + 128)
			if size > maxTailBytes || len(items) >= maxItems {
				rows.Close()
				return v, nil, fmt.Errorf("session %s exceeds the history bootstrap limit (%d bytes or %d entries) at sequence %d; publish a verified prefix summary before retrying (CLOUD_AGENT_CONTEXT.md)", session, maxTailBytes, maxItems, x.Seq)
			}
			items = append(items, x)
			after = x.Seq
			count++
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return v, nil, e
		}
		if count < pageSize {
			break
		}
	}
	return v, items, nil
}
func (d *DB) publishSessionView(tx *sql.Tx, s taskstate.State) error {
	c := s.Context
	if c == nil || c.SessionVersion == 0 {
		return nil
	}
	var latest int
	var cut int64
	err := tx.QueryRow("SELECT version,covered_through_seq FROM context_views WHERE session_id=? FOR UPDATE", s.SessionID).Scan(&latest, &cut)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if latest == c.SessionVersion {
		return nil
	}
	if latest+1 != c.SessionVersion || c.CoveredThroughSeq <= cut || c.SessionSummary == "" {
		return fmt.Errorf("session summary version or boundary conflict")
	}
	var summary, memory string
	for _, v := range []struct {
		text string
		hash *string
	}{{c.SessionSummary, &summary}, {c.SessionMemory, &memory}} {
		if v.text != "" {
			if _, err = d.objectBytes(tx, s.ID, []byte(v.text)); err != nil {
				return err
			}
			*v.hash = taskstate.Hash([]byte(v.text))
		}
	}
	if latest == 0 {
		_, err = tx.Exec("INSERT INTO context_views(session_id,version,covered_through_seq,summary,memory_view) VALUES(?,?,?,?,?)", s.SessionID, c.SessionVersion, c.CoveredThroughSeq, summary, memory)
		return err
	}
	return changed(tx.Exec("UPDATE context_views SET version=?,covered_through_seq=?,summary=?,memory_view=? WHERE session_id=? AND version=?", c.SessionVersion, c.CoveredThroughSeq, summary, memory, s.SessionID, latest))
}
func (d *DB) consumeSteering(tx *sql.Tx, s taskstate.State) error {
	if len(s.SteeringIDs) == 0 {
		return nil
	}
	if len(s.SteeringIDs) > len(s.Messages) {
		return fmt.Errorf("missing steering messages")
	}
	var pos int
	if err := tx.QueryRow("SELECT LEAST(0,COALESCE(MIN(position_no),0)) FROM entries WHERE task_id=? AND step_no=?", s.ID, s.CompletedSteps).Scan(&pos); err != nil {
		return err
	}
	for i, id := range s.SteeringIDs {
		m := s.Messages[len(s.Messages)-len(s.SteeringIDs)+i]
		if m.Role != "user" || m.Content == nil {
			return fmt.Errorf("invalid steering message")
		}
		if err := changed(tx.Exec("UPDATE control_requests SET applied=1 WHERE id=? AND task_id=? AND kind='steer' AND applied=0", id, s.ID)); err != nil {
			return err
		}
		pos--
		if err := d.insertEntry(tx, s.ID, s.CompletedSteps, pos, m); err != nil {
			return err
		}
	}
	return nil
}
