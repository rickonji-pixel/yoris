package taskdb

import (
	"context"
	"database/sql"
	"fmt"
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

// Search indexing is an independent capability. This storage mode does not
// retain searchable copies of conversation bodies in MySQL.
func (d *DB) SearchProjectHistory(ctx context.Context, caller, query string) ([]HistoryHit, error) {
	var exists int
	if err := d.QueryRowContext(ctx, "SELECT 1 FROM tasks WHERE id=?", caller).Scan(&exists); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("历史全文检索尚未配置；可通过任务和步骤坐标读取已保存的原文")
}

// ReadProjectHistory reads either the initial question (step=0, pos=0) or final
// answer (step=t.step, pos=0) of another completed task in the same project.
func (d *DB) ReadProjectHistory(ctx context.Context, caller string, ref Citation, offset int) (HistoryPage, error) {
	p := HistoryPage{Citation: ref}
	if offset < 0 || ref.Step < 0 || ref.Position < 0 {
		return p, fmt.Errorf("negative history offset or location")
	}
	if ref.Position != 0 {
		return p, sql.ErrNoRows
	}
	var goalRef string
	var finalStep int
	err := d.QueryRowContext(ctx, `SELECT t.goal,t.step FROM tasks self
		JOIN sessions me ON me.id=self.session_id
		JOIN sessions s ON s.project_id=me.project_id
		JOIN tasks t ON t.session_id=s.id
		WHERE self.id=? AND t.id=? AND t.id<>self.id AND t.status='completed'`,
		caller, ref.TaskID).Scan(&goalRef, &finalStep)
	if err != nil {
		return p, err
	}
	var content string
	switch ref.Step {
	case 0:
		content, err = d.resolveGoal(ctx, goalRef)
	case finalStep:
		content, err = d.FinalAnswer(ref.TaskID)
	default:
		return p, sql.ErrNoRows
	}
	if err != nil {
		return p, err
	}
	text := []rune(content)
	if offset > len(text) {
		return p, fmt.Errorf("offset exceeds entry length")
	}
	p.Next = min(offset+1200, len(text))
	p.More = p.Next < len(text)
	p.Text = string(text[offset:p.Next])
	return p, nil
}
