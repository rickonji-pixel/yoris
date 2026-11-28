package taskdb

import (
	"context"
	"database/sql"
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
	// Natural steady-state size is governed by the model's watermark. A newly
	// migrated session can have years of raw entries and no session-wide summary.
	// Bound both the query and allocations even when somebody opens such a session.
	const pageSize = 64
	after := v.CoveredThroughSeq
	var size int64
	var items []SessionMessage
	for {
		rows, e := tx.Query(`SELECT e.context_seq,e.protocol_json,e.content,e.task_id FROM entries e JOIN tasks src ON src.id=e.task_id WHERE e.session_id=? AND e.context_seq>? AND src.session_seq<? AND `+inheritedEntry+` ORDER BY e.context_seq LIMIT ?`, session, after, ord, pageSize)
		if e != nil {
			return v, nil, e
		}
		count := 0
		for rows.Next() {
			var x SessionMessage
			var wire []byte
			var content *string
			if e = rows.Scan(&x.Seq, &wire, &content, &x.TaskID); e != nil {
				rows.Close()
				return v, nil, e
			}
			size += int64(len(wire) + 128)
			if content != nil {
				size += int64(len(*content))
			}
			if size > maxTailBytes || len(items) >= maxItems {
				rows.Close()
				return v, nil, fmt.Errorf("session %s exceeds the history bootstrap limit (%d bytes or %d entries) at sequence %d; publish a verified prefix summary before retrying (CLOUD_AGENT_CONTEXT.md)", session, maxTailBytes, maxItems, x.Seq)
			}
			x.Message, e = entryMessage(wire, content)
			if e != nil {
				rows.Close()
				return v, nil, e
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
func publishSessionView(tx *sql.Tx, s taskstate.State) error {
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
	if latest == 0 {
		_, err = tx.Exec("INSERT INTO context_views(session_id,version,covered_through_seq,summary,memory_view) VALUES(?,?,?,?,?)", s.SessionID, c.SessionVersion, c.CoveredThroughSeq, c.SessionSummary, c.SessionMemory)
		return err
	}
	return changed(tx.Exec("UPDATE context_views SET version=?,covered_through_seq=?,summary=?,memory_view=? WHERE session_id=? AND version=?", c.SessionVersion, c.CoveredThroughSeq, c.SessionSummary, c.SessionMemory, s.SessionID, latest))
}
func consumeSteering(tx *sql.Tx, s taskstate.State) error {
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
		if err := insertEntry(tx, s.ID, s.CompletedSteps, pos, m); err != nil {
			return err
		}
	}
	return nil
}
