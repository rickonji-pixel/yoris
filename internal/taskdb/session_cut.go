package taskdb

import (
	"context"
	"fmt"
)

// artifactScope scopes session_files objects to the current task and eligible
// prior turns (completed tasks, or closed steps of failed/cancelled tasks).
const artifactScope = ` FROM tasks self JOIN tasks src ON src.session_id=self.session_id AND src.session_seq<=self.session_seq JOIN objects o ON o.task_id=src.id WHERE self.id=? AND o.kind='tool_result' AND (src.id=self.id OR src.status='completed' OR (src.status IN ('failed','cancelled') AND IF(src.phase='',src.step,GREATEST(src.step-1,0))>0 AND o.step_no<=IF(src.phase='',src.step,GREATEST(src.step-1,0))))`

type FileRef struct {
	Task string `json:"task_id"`
	ID   string `json:"object_id"`
	Size int64  `json:"bytes"`
}

type FilePage struct {
	Items []FileRef `json:"items"`
	Next  int       `json:"next_offset"`
	More  bool      `json:"has_more"`
}

func (d *DB) SessionArtifacts(ctx context.Context, task, source string, offset int) (FilePage, error) {
	var p FilePage
	if offset < 0 {
		return p, fmt.Errorf("negative offset")
	}
	q := "SELECT o.task_id,o.object_id,o.byte_size" + artifactScope
	args := []any{task}
	if source != "" {
		q += " AND src.id=?"
		args = append(args, source)
	}
	args = append(args, offset)
	rows, err := d.QueryContext(ctx, q+" ORDER BY src.session_seq DESC,o.object_id LIMIT 33 OFFSET ?", args...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref FileRef
		if err := rows.Scan(&ref.Task, &ref.ID, &ref.Size); err != nil {
			return p, err
		}
		p.Items = append(p.Items, ref)
	}
	if len(p.Items) > 32 {
		p.More = true
		p.Items = p.Items[:32]
	}
	p.Next = offset + len(p.Items)
	return p, rows.Err()
}

func (d *DB) SessionArtifact(ctx context.Context, task, source, id string) (RuntimeObject, error) {
	var o RuntimeObject
	err := d.QueryRowContext(ctx, "SELECT o.object_id,o.kind,o.step_no,o.byte_size"+artifactScope+" AND src.id=? AND o.object_id=?", task, source, id).Scan(&o.ID, &o.Kind, &o.Step, &o.Size)
	if err == nil {
		o.Data, err = d.content.GetContent(ctx, o.ID)
	}
	return o, err
}

type RegisteredFile struct {
	Task     string `json:"task_id"`
	ID       string `json:"id"`
	Location string `json:"location"`
}

type RegisteredPage struct {
	Items []RegisteredFile `json:"items"`
	Next  int              `json:"next_offset"`
	More  bool             `json:"has_more"`
}

// Read only the registry in the checkpoint. An arbitrary URL stays a reference;
// discovering it grants no extra network or filesystem permissions.
func (d *DB) SessionRegisteredFiles(ctx context.Context, task, source string, offset int) (RegisteredPage, error) {
	var p RegisteredPage
	if offset < 0 {
		return p, fmt.Errorf("negative offset")
	}
	q := `SELECT src.id,a.file_id,a.location FROM tasks self JOIN tasks src ON src.session_id=self.session_id AND src.session_seq<=self.session_seq
	JOIN task_checkpoints c ON c.task_id=src.id JOIN JSON_TABLE(COALESCE(JSON_EXTRACT(CAST(c.payload AS CHAR CHARACTER SET utf8mb4),'$.state.task_memory.artifacts'),JSON_EXTRACT(CAST(c.payload AS CHAR CHARACTER SET utf8mb4),'$.task_memory.artifacts'),JSON_ARRAY()), '$[*]' COLUMNS(ord FOR ORDINALITY,file_id VARCHAR(80) PATH '$.id',location TEXT PATH '$.location')) a ON TRUE
	WHERE self.id=? AND (src.id=self.id OR src.status='completed')`
	args := []any{task}
	if source != "" {
		q += " AND src.id=?"
		args = append(args, source)
	}
	rows, err := d.QueryContext(ctx, q+" ORDER BY src.session_seq DESC,a.ord LIMIT 17 OFFSET ?", append(args, offset)...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		var x RegisteredFile
		if err = rows.Scan(&x.Task, &x.ID, &x.Location); err != nil {
			return p, err
		}
		bytes := len(x.Location) + len(x.Task) + len(x.ID)
		if len(p.Items) >= 16 || len(p.Items) > 0 && size+bytes > 6000 {
			p.More = true
			break
		}
		p.Items = append(p.Items, x)
		size += bytes
	}
	p.Next = offset + len(p.Items)
	return p, rows.Err()
}
