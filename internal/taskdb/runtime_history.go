package taskdb

import "database/sql"

type PriorTurn struct{ ID, Question, Answer string }

// OlderCompleted limits both row count and text fetched from MySQL. SQLite
// keeps its protocol history in local checkpoints, so it supplies only IDs.
func (d *DB) OlderCompleted(task string) ([]PriorTurn, error) {
	const scope = ` FROM tasks self JOIN tasks t ON t.session_id=self.session_id AND t.session_seq<self.session_seq `
	const recent = ` WHERE self.id=? AND t.status='completed' ORDER BY t.session_seq DESC LIMIT 4`
	query := "SELECT t.id,'',''" + scope + recent
	if d.IsMySQL() {
		query = "SELECT t.id,LEFT(t.goal,513),LEFT(e.content,1025)" + scope +
			` JOIN entries e ON e.task_id=t.id AND e.step_no=t.step AND e.position_no=0 AND e.role='assistant' AND e.content IS NOT NULL ` + recent
	}
	rows, err := d.Query(query, task)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var turns []PriorTurn
	for rows.Next() {
		var turn PriorTurn
		if err = rows.Scan(&turn.ID, &turn.Question, &turn.Answer); err != nil {
			return nil, err
		}
		turns = append(turns, turn)
	}
	return turns, rows.Err()
}

func (d *DB) FinalAnswer(id string) (string, error) {
	if !d.IsMySQL() {
		return "", sql.ErrNoRows
	}
	var answer string
	err := d.QueryRow(`SELECT e.content FROM tasks t JOIN entries e ON e.task_id=t.id AND e.step_no=t.step AND e.position_no=0 WHERE t.id=? AND t.status='completed' AND e.role='assistant' AND e.content IS NOT NULL`, id).Scan(&answer)
	return answer, err
}
