package taskdb

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

func (d *DB) LatestSteeringID(task string) (string, error) {
	var id string
	err := d.QueryRow("SELECT id FROM control_requests WHERE task_id=? AND kind='steer' ORDER BY created_at DESC,id DESC LIMIT 1", task).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

type SteeringMessage struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type SteeringPage struct {
	Messages []SteeringMessage `json:"messages"`
	Before   string            `json:"before,omitempty"`
}

const steeringPageSize = 4

// Fetch the bounded previews for a whole transcript page in one round trip.
func (d *DB) SteeringPreviews(tasks []Task) (map[string]SteeringPage, error) {
	out := make(map[string]SteeringPage)
	if len(tasks) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(tasks)+1)
	for _, t := range tasks {
		args = append(args, t.ID)
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := d.Query(`WITH recent AS (
		SELECT id,task_id, ROW_NUMBER() OVER(PARTITION BY task_id ORDER BY created_at DESC,id DESC) AS rn,
		COUNT(*) OVER(PARTITION BY task_id) AS total FROM control_requests WHERE task_id IN (`+marks+`) AND kind='steer'
	) SELECT r.task_id,r.id,c.payload,r.total FROM recent r JOIN control_requests c ON c.id=r.id
	WHERE r.rn<=? ORDER BY r.task_id,r.rn DESC`, append(args, steeringPageSize)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var task string
		var item SteeringMessage
		var payload []byte
		var total int
		if err := rows.Scan(&task, &item.ID, &payload, &total); err != nil {
			return nil, err
		}
		if text, err := d.steeringText(context.Background(), payload); err != nil {
			return nil, err
		} else {
			item.Text = text
		}
		page := out[task]
		if len(page.Messages) == 0 && total > steeringPageSize {
			page.Before = item.ID
		}
		page.Messages = append(page.Messages, item)
		out[task] = page
	}
	return out, rows.Err()
}

// Recent messages are returned in reading order. A cursor belongs to one task.
func (d *DB) SteeringPage(task, before string) (SteeringPage, error) {
	var page SteeringPage
	filter := "task_id=? AND kind='steer'"
	args := []any{task}
	if before != "" {
		var at string
		if err := d.QueryRow("SELECT created_at FROM control_requests WHERE "+filter+" AND id=?", task, before).Scan(&at); err != nil {
			return page, err
		}
		filter += " AND (created_at < ? OR (created_at = ? AND id < ?))"
		args = append(args, at, at, before)
	}
	rows, err := d.Query("SELECT id,payload FROM control_requests WHERE "+filter+" ORDER BY created_at DESC,id DESC LIMIT ?", append(args, steeringPageSize+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Messages) == steeringPageSize {
			page.Before = page.Messages[steeringPageSize-1].ID
			break
		}
		var item SteeringMessage
		var payload []byte
		if err := rows.Scan(&item.ID, &payload); err != nil {
			return page, err
		}
		if text, err := d.steeringText(context.Background(), payload); err != nil {
			return page, err
		} else {
			item.Text = text
		}
		page.Messages = append(page.Messages, item)
	}
	slices.Reverse(page.Messages)
	return page, rows.Err()
}
