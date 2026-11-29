package taskdb

import (
	"context"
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
func (d *DB) ReadProjectHistory(ctx context.Context, caller string, ref Citation, offset int) (HistoryPage, error) {
	p := HistoryPage{Citation: ref}
	if offset < 0 || ref.Step < 0 || ref.Position < 0 {
		return p, fmt.Errorf("negative history offset or location")
	}
	var allowed int
	err := d.QueryRowContext(ctx, `SELECT 1 FROM tasks self JOIN sessions me ON me.id=self.session_id
 JOIN sessions s ON s.project_id=me.project_id JOIN tasks t ON t.session_id=s.id
 JOIN entries e ON e.task_id=t.id
 WHERE self.id=? AND t.id=? AND t.id<>self.id AND t.status='completed' AND e.step_no=? AND e.position_no=? AND
 e.position_no=0 AND ((e.role='user' AND e.step_no=0) OR (e.role='assistant' AND e.step_no=t.step))`,
		caller, ref.TaskID, ref.Step, ref.Position).Scan(&allowed)
	if err != nil {
		return p, err
	}
	m, err := d.ReadEntry(ctx, ref.TaskID, ref.Step, ref.Position)
	if err != nil {
		return p, err
	}
	var text []rune
	if m.Content != nil {
		text = []rune(*m.Content)
	}
	if offset > len(text) {
		return p, fmt.Errorf("offset exceeds entry length")
	}
	p.Next = min(offset+1200, len(text))
	p.More = p.Next < len(text)
	p.Text = string(text[offset:p.Next])
	return p, nil
}
