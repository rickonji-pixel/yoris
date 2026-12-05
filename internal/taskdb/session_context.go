package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type SessionView struct {
	Version           int
	CoveredThroughSeq int64
	Summary           string
}

type SessionMessage struct {
	Seq     int64
	Message taskstate.Message
	TaskID  string
}

// SessionTail reads the session's single authoritative summary from MySQL and
// the accepted prior-task log tail sequentially from sealed segments + active.jsonl.
func (d *DB) SessionTail(task string) (SessionView, []SessionMessage, error) {
	return d.sessionTail(task, 32<<20, 100000, nil)
}

func (d *DB) SessionTailAfter(task string, afterSeq int64) (SessionView, []SessionMessage, error) {
	return d.sessionTail(task, 32<<20, 100000, &afterSeq)
}

func (d *DB) sessionTail(task string, maxTailBytes int64, maxItems int, overrideCut *int64) (SessionView, []SessionMessage, error) {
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
	var committedSeq, archivedSeq int64
	if err = tx.QueryRow("SELECT committed_seq,archived_seq,summary_version,summary_covered_seq,summary FROM sessions WHERE id=?", session).Scan(
		&committedSeq, &archivedSeq, &v.Version, &v.CoveredThroughSeq, &v.Summary); err != nil {
		return v, nil, err
	}
	cut := v.CoveredThroughSeq
	if overrideCut != nil {
		cut = *overrideCut
	}

	type priorTask struct {
		status     string
		closedStep int
		gapMaxSeq  int64
		firstSeq   int64
		lastSeq    int64
	}
	rows, err := tx.Query(`SELECT id,status,IF(phase='',step,GREATEST(step-1,0)),gap_max_seq,first_seq,last_seq
		FROM tasks WHERE session_id=? AND session_seq<? AND last_seq>? ORDER BY session_seq`,
		session, ord, cut)
	if err != nil {
		return v, nil, err
	}
	eligible := map[string]priorTask{}
	var minSeq, maxSeq int64
	for rows.Next() {
		var id string
		var pt priorTask
		if err = rows.Scan(&id, &pt.status, &pt.closedStep, &pt.gapMaxSeq, &pt.firstSeq, &pt.lastSeq); err != nil {
			rows.Close()
			return v, nil, err
		}
		if pt.gapMaxSeq > cut {
			// A prior task with a confirmed lost tail after the summary boundary
			// cannot contribute a potentially partial tool group to new tasks.
			continue
		}
		if pt.status != "completed" && !((pt.status == "failed" || pt.status == "cancelled") && pt.closedStep > 0) {
			continue
		}
		eligible[id] = pt
		start := max(pt.firstSeq, cut+1)
		if minSeq == 0 || start < minSeq {
			minSeq = start
		}
		if pt.lastSeq > maxSeq {
			maxSeq = pt.lastSeq
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return v, nil, err
	}
	if len(eligible) == 0 || minSeq == 0 || maxSeq < minSeq {
		return v, nil, nil
	}

	logReader := &sessionLogReader{
		source:       d.reader,
		logs:         d.logs,
		session:      session,
		committedSeq: committedSeq,
		archivedSeq:  archivedSeq,
	}
	records, err := logReader.readRange(context.Background(), tx, minSeq, maxSeq)
	if err != nil {
		return v, nil, err
	}
	var items []SessionMessage
	var size int64
	for _, rec := range records {
		pt, ok := eligible[rec.TaskID]
		if !ok {
			continue
		}
		if pt.status != "completed" {
			effectiveStep := rec.Step
			if rec.Position < 0 {
				effectiveStep++
			}
			if effectiveStep > pt.closedStep {
				continue
			}
		}
		if rec.Missing {
			return v, nil, fmt.Errorf("inherited task %s contains an unavailable protocol record at %d: %w", rec.TaskID, rec.Seq, sessionarchive.ErrContentUnavailable)
		}
		wire, e := json.Marshal(rec.Message)
		if e != nil {
			return v, nil, e
		}
		size += int64(len(wire) + 128)
		if size > maxTailBytes || len(items) >= maxItems {
			return v, nil, fmt.Errorf("session %s exceeds the history bootstrap limit (%d bytes or %d entries) at sequence %d; publish a verified prefix summary before retrying", session, maxTailBytes, maxItems, rec.Seq)
		}
		items = append(items, SessionMessage{Seq: rec.Seq, Message: rec.Message, TaskID: rec.TaskID})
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
	if err := tx.QueryRow("SELECT summary_version,summary_covered_seq FROM sessions WHERE id=?", s.SessionID).Scan(&latest, &cut); err != nil {
		return err
	}
	if latest == c.SessionVersion {
		return nil
	}
	if latest+1 != c.SessionVersion || c.CoveredThroughSeq <= cut || c.SessionSummary == "" {
		return fmt.Errorf("session summary version or boundary conflict")
	}
	return changed(tx.Exec("UPDATE sessions SET summary_version=?,summary_covered_seq=?,summary=? WHERE id=? AND summary_version=?",
		c.SessionVersion, c.CoveredThroughSeq, c.SessionSummary, s.SessionID, latest))
}
