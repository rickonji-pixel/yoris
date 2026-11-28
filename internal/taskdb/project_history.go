package taskdb

import (
	"context"
	"fmt"
	"strings"
	"unicode"
)

// A citation is stable even if its task's active model context was compacted.
type Citation struct {
	TaskID   string `json:"task_id"`
	Step     int    `json:"step"`
	Position int    `json:"position"`
}
type HistoryHit struct {
	Citation
	SessionID string `json:"session_id"`
	Role      string `json:"role"`
	Excerpt   string `json:"excerpt"`
	Offset    int    `json:"offset"`
}
type HistoryPage struct {
	Citation
	Text string `json:"text"`
	Next int    `json:"next_offset"`
	More bool   `json:"has_more"`
}

// Both listing and dereferencing use the *caller's* persisted project. Restrict
// the readable corpus to completed user Q/A, including when given a guessed ID.
const historyFrom = ` FROM tasks self
 JOIN sessions me ON me.id=self.session_id
 JOIN sessions s ON s.project_id=me.project_id
 JOIN tasks t ON t.session_id=s.id AND t.id<>self.id AND t.status='completed'
 JOIN entries e ON e.task_id=t.id AND e.position_no=0
 WHERE self.id=? AND e.content IS NOT NULL AND
 ((e.role='user' AND e.step_no=0) OR (e.role='assistant' AND e.step_no=t.step)) `

func (d *DB) SearchProjectHistory(ctx context.Context, caller, query string) ([]HistoryHit, error) {
	terms := strings.FieldsFunc(query, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(terms) == 0 || len(terms) > 8 || len([]rune(query)) > 128 {
		return nil, fmt.Errorf("use 1–8 search terms, at most 128 characters")
	}
	phrases := make([]string, 0, len(terms))
	for _, term := range terms {
		if len([]rune(term)) < 2 {
			return nil, fmt.Errorf("use keywords of two or more characters")
		}
		phrases = append(phrases, `+"`+term+`"`)
	}
	q := strings.Join(phrases, " ")
	const match = `MATCH(e.content) AGAINST(? IN BOOLEAN MODE)`
	rows, err := d.QueryContext(ctx, `WITH hits AS (SELECT t.id,t.session_id,e.step_no,e.position_no,e.role,`+
		match+` AS score,GREATEST(CAST(LOCATE(?,e.content) AS SIGNED)-41,0) AS start_pos `+
		historyFrom+` AND `+match+`), ranked AS (SELECT hits.*,ROW_NUMBER() OVER
		(PARTITION BY id ORDER BY score DESC,step_no DESC) AS rn FROM hits)
		SELECT r.id,r.step_no,r.position_no,r.session_id,r.role,SUBSTRING(e.content,r.start_pos+1,160),r.start_pos
		FROM ranked r JOIN entries e ON e.task_id=r.id AND e.step_no=r.step_no AND e.position_no=r.position_no
		WHERE r.rn=1 ORDER BY r.score DESC,r.id LIMIT 5`, q, terms[0], caller, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := []HistoryHit{}
	for rows.Next() {
		var h HistoryHit
		if err := rows.Scan(&h.TaskID, &h.Step, &h.Position, &h.SessionID, &h.Role, &h.Excerpt, &h.Offset); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}
func (d *DB) ReadProjectHistory(ctx context.Context, caller string, ref Citation, offset int) (HistoryPage, error) {
	p := HistoryPage{Citation: ref}
	if offset < 0 || ref.Step < 0 || ref.Position < 0 {
		return p, fmt.Errorf("negative history offset or location")
	}
	var total int
	err := d.QueryRowContext(ctx, `SELECT SUBSTRING(e.content,?+1,1200),CHAR_LENGTH(e.content)`+
		historyFrom+` AND t.id=? AND e.step_no=? AND e.position_no=?`, offset, caller, ref.TaskID, ref.Step, ref.Position).Scan(&p.Text, &total)
	if err != nil {
		return p, err
	}
	if offset > total {
		return p, fmt.Errorf("offset exceeds entry length")
	}
	p.Next = offset + len([]rune(p.Text))
	p.More = p.Next < total
	return p, nil
}
