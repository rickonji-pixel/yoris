package taskdb

import (
	"context"
	"encoding/json"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// Resolve the exact last entry of a closed prefix, using the same scope as
// SessionTail plus the current task. Client timestamps are never used as offsets.
func (d *DB) SessionCut(ctx context.Context, task string, lower int64, count int, last taskstate.Message) (int64, bool, error) {
	if count <= 0 {
		return 0, false, fmt.Errorf("empty compression cut")
	}
	var seq, goal int64
	var wire []byte
	var content *string
	err := d.QueryRowContext(ctx, `SELECT e.context_seq,e.protocol_json,e.content,g.context_seq FROM tasks self
 JOIN entries g ON g.task_id=self.id AND g.step_no=0 AND g.position_no=0
 JOIN entries e ON e.session_id=self.session_id AND e.context_seq>?
 JOIN tasks src ON src.id=e.task_id AND (src.id=self.id OR (src.session_seq<self.session_seq AND `+inheritedEntry+`))
 WHERE self.id=? ORDER BY e.context_seq LIMIT 1 OFFSET ?`, lower, task, count-1).Scan(&seq, &wire, &content, &goal)
	if err != nil {
		return 0, false, err
	}
	actual, err := entryMessage(wire, content)
	if err != nil {
		return 0, false, err
	}
	a, _ := json.Marshal(actual)
	b, _ := json.Marshal(last)
	if string(a) != string(b) {
		return 0, false, fmt.Errorf("compression cut does not match persisted protocol")
	}
	return seq, seq >= goal, nil
}

const artifactScope = ` FROM tasks self JOIN tasks src ON src.session_id=self.session_id AND src.session_seq<=self.session_seq JOIN objects o ON o.task_id=src.id WHERE self.id=? AND o.kind='tool_result' AND (src.id=self.id OR src.status='completed' OR EXISTS(SELECT 1 FROM entries e WHERE e.task_id=src.id AND e.role='tool' AND ` + inheritedEntry + ` AND JSON_UNQUOTE(JSON_EXTRACT(e.content,'$.result.object_id'))=o.object_id))`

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
	err := d.QueryRowContext(ctx, "SELECT o.object_id,o.kind,o.byte_size,o.storage_key,o.body"+artifactScope+" AND src.id=? AND o.object_id=?", task, source, id).Scan(&o.ID, &o.Kind, &o.Size, &o.Key, &o.Data)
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
