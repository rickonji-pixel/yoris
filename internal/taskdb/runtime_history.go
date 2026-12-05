package taskdb

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
)

type PriorTurn struct{ ID, Question, Answer string }

func (d *DB) OlderCompleted(task string) ([]PriorTurn, error) {
	rows, err := d.Query("SELECT t.id FROM tasks self JOIN tasks t ON t.session_id=self.session_id AND t.session_seq<self.session_seq WHERE self.id=? AND t.status='completed' ORDER BY t.session_seq DESC LIMIT 4", task)
	if err != nil {
		return nil, err
	}
	var turns []PriorTurn
	for rows.Next() {
		var x PriorTurn
		if err = rows.Scan(&x.ID); err != nil {
			rows.Close()
			return nil, err
		}
		turns = append(turns, x)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if d.mysql {
		for i := range turns {
			row, e := d.Task(turns[i].ID)
			if e != nil {
				return nil, e
			}
			turns[i].Question = row.Goal
			turns[i].Answer, e = d.FinalAnswer(row.ID)
			if e != nil {
				return nil, e
			}
		}
	}
	return turns, nil
}

// FinalAnswer reads a completed task's final assistant message directly from
// tasks.final_answer (resolving a spilled object only when > 32 KiB), falling
// back to the task's last log record if needed.
func (d *DB) FinalAnswer(id string) (string, error) {
	if !d.mysql {
		return "", sql.ErrNoRows
	}
	var session, stored string
	var lastSeq, committed, archived int64
	if err := d.QueryRow(`SELECT t.session_id,t.final_answer,t.last_seq,s.committed_seq,s.archived_seq
		FROM tasks t JOIN sessions s ON s.id=t.session_id
		WHERE t.id=? AND t.status='completed'`, id).Scan(&session, &stored, &lastSeq, &committed, &archived); err != nil {
		return "", err
	}
	ctx := context.Background()
	if hash, spilled := strings.CutPrefix(stored, spilledObjectPrefix); spilled {
		m, err := readMessage(ctx, d.content, hash)
		if err == nil {
			if m.Content == nil {
				return "", nil
			}
			return *m.Content, nil
		}
		if !errors.Is(err, sessionarchive.ErrContentUnavailable) || lastSeq <= 0 {
			return "", err
		}
	} else if stored != "" {
		return stored, nil
	}
	if lastSeq <= 0 {
		return "", nil
	}
	reader := &sessionLogReader{
		source:       d.reader,
		logs:         d.logs,
		session:      session,
		committedSeq: committed,
		archivedSeq:  archived,
	}
	recs, err := reader.readRange(ctx, d.DB, lastSeq, lastSeq)
	if err != nil {
		return "", err
	}
	if recs[0].Missing || recs[0].Message.Content == nil {
		return "", nil
	}
	return *recs[0].Message.Content, nil
}
