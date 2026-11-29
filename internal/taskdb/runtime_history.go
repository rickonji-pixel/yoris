package taskdb

import (
	"context"
	"database/sql"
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
func (d *DB) FinalAnswer(id string) (string, error) {
	if !d.mysql {
		return "", sql.ErrNoRows
	}
	var step int
	if err := d.QueryRow("SELECT step FROM tasks WHERE id=? AND status='completed'", id).Scan(&step); err != nil {
		return "", err
	}
	m, err := d.ReadEntry(context.Background(), id, step, 0)
	if err != nil {
		return "", err
	}
	if m.Content == nil {
		return "", nil
	}
	return *m.Content, nil
}
