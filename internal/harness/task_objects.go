package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/archive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func (t *TaskStore) writeObject(kind string, data []byte) (taskstate.Object, error) {
	o := taskstate.Object{ID: taskstate.Hash(data), Kind: kind, Size: len(data)}
	if t.DB != nil && t.DB.IsMySQL() {
		if len(data) == 0 || len(data) > taskstate.MaxBytes {
			return o, fmt.Errorf("invalid object size")
		}
		step := t.State.CompletedSteps
		if t.State.CurrentStep != nil {
			step = t.State.CurrentStep.Number
		}
		// Write locally via SaveRuntime (objects/<sha[:2]>/<sha>, archived=0);
		// background session archiver uploads asynchronously so COS outages never
		// stall CompleteCall and leave a finished tool stuck in inflight.
		if t.pendingObjects == nil {
			t.pendingObjects = map[string]taskdb.RuntimeObject{}
		}
		t.pendingObjects[o.ID] = taskdb.RuntimeObject{Object: o, Step: step, Data: data}
		return o, nil
	}
	if e := taskstate.AtomicWrite(filepath.Join(t.dir, "objects", o.ID+".json"), data); e != nil {
		return o, e
	}
	return o, nil
}
func (t *TaskStore) objectKey(id string) (string, error) {
	key := archive.Key(t.prefix, t.home, t.State.ID)
	if t.DB != nil {
		row, e := t.DB.Task(t.State.ID)
		if e != nil {
			return "", e
		}
		if row.Key != "" {
			key = row.Key
		}
	}
	return path.Join(path.Dir(key), "objects", id+".json"), nil
}
func (t *TaskStore) readObject(ctx context.Context, id string) ([]byte, error) {
	o, exists := t.State.FindObject(id)
	if !exists || !taskstate.ObjectID.MatchString(id) {
		return nil, fmt.Errorf("object is not registered in this task")
	}
	if t.DB != nil && t.DB.IsMySQL() {
		obj, err := t.DB.RuntimeObject(t.State.ID, id)
		if err != nil {
			return nil, err
		}
		if obj.Size != o.Size {
			return nil, fmt.Errorf("task object size mismatch")
		}
		return t.fetchRuntimeObject(ctx, obj)
	}
	filename := filepath.Join(t.dir, "objects", id+".json")
	b, e := taskstate.Read(filename)
	downloaded := false
	if os.IsNotExist(e) && t.Archive != nil {
		key, err := t.objectKey(id)
		if err != nil {
			return nil, err
		}
		b, e = t.Archive.Get(ctx, key)
		downloaded = e == nil
	}
	if e != nil {
		return nil, e
	}
	if len(b) != o.Size || taskstate.Hash(b) != id {
		return nil, fmt.Errorf("task object digest mismatch")
	}
	if downloaded {
		if e = taskstate.AtomicWrite(filename, b); e != nil {
			return nil, e
		}
	}
	return b, nil
}

// Tool contracts may explicitly publish artifacts. Free prose is never regex-scraped.
func (t *TaskStore) registerResult(c *taskstate.Call, r Response) error {
	if !r.OK || c == nil {
		return nil
	}
	var value struct {
		Artifacts []struct {
			Location    string `json:"location"`
			Description string `json:"description"`
		} `json:"artifacts"`
	}
	if json.Unmarshal(r.Result, &value) != nil {
		value.Artifacts = nil
	}
	// MCP may wrap a structured value alongside non-text content.
	if len(value.Artifacts) == 0 {
		var wrapped struct {
			Structured json.RawMessage `json:"structuredContent"`
		}
		if json.Unmarshal(r.Result, &wrapped) == nil && len(wrapped.Structured) > 0 {
			if json.Unmarshal(wrapped.Structured, &value) != nil {
				value.Artifacts = nil
			}
		}
	}
	var firstErr error
	register := func(location, description string) {
		if _, err := t.State.Memory.Register(location, description, c.ID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, a := range value.Artifacts {
		if strings.TrimSpace(a.Location) == "" {
			continue
		} // unrelated MCP artifacts schemas are not our registration contract
		register(a.Location, a.Description)
	}
	if c.Tool == "builtin__write_file" || c.Tool == "builtin__edit_file" {
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(c.Arguments, &args) == nil && args.Path != "" {
			location := "workspace:" + args.Path
			register(location, "工作区文件；使用原执行器及路径权限读取")
		}
	}
	return firstErr
}

func isSelfBoundedBuiltin(name string) bool {
	switch name {
	case "read_file", "list", "find", "grep":
		return true
	}
	return isTaskTool(name)
}

func headTailPreview(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes < 64 {
		return toolspec.Preview(s, maxBytes)
	}
	headBudget := maxBytes * 38 / 100
	tailBudget := maxBytes - headBudget - 48
	if tailBudget < 32 {
		return toolspec.Preview(s, maxBytes)
	}
	headEnd := headBudget
	for headEnd > 0 && headEnd < len(s) && (s[headEnd]&0xC0) == 0x80 {
		headEnd--
	}
	tailStart := len(s) - tailBudget
	if tailStart < headEnd {
		return s
	}
	for tailStart < len(s) && (s[tailStart]&0xC0) == 0x80 {
		tailStart++
	}
	omitted := tailStart - headEnd
	return fmt.Sprintf("%s\n...[omitted %d bytes]...\n%s", s[:headEnd], omitted, s[tailStart:])
}

func (t *TaskStore) contextResult(c *taskstate.Call, r Response) (Response, error) {
	// Self-bounded workspace readers (read_file/list/find/grep) and task history
	// tools bound their own page size; copying workspace files into objects/ adds
	// redundant blobs and hides pagination fields.
	if c != nil && strings.HasPrefix(c.Tool, "builtin__") && isSelfBoundedBuiltin(strings.TrimPrefix(c.Tool, "builtin__")) {
		return r, nil
	}
	if e := t.registerResult(c, r); e != nil {
		// The tool has already returned. Optional search metadata must never turn
		// a known outcome into an inflight call that recovery might dispatch again.
		toolLog.Warn("tool_artifact_registration", "task_id", t.State.ID, "call_id", r.CallID, "error", e.Error())
	}
	b, e := json.Marshal(r)
	if e != nil {
		return r, e
	}
	cfg, e := t.contextConfig.Defaults()
	if e != nil {
		return r, e
	}
	if len(b) <= cfg.ToolResultBytes {
		return r, nil
	}
	o, e := t.writeObject("tool_result", b)
	if e != nil {
		return r, e
	}
	t.State.AddObject(o)
	view := r
	previewBudget := cfg.ToolResultBytes / 3
	if previewBudget < 512 {
		previewBudget = 512
	}
	if previewBudget > 4096 {
		previewBudget = 4096
	}
	ref := map[string]any{"externalized": true, "object_id": o.ID, "bytes": len(b), "preview": headTailPreview(string(r.Result), previewBudget), "task_id": t.State.ID, "read_with": "builtin__task_history_read"}
	if a, err := t.State.Memory.Register("task-object:"+o.ID, "完整工具结果，可使用builtin__task_history_read按object_id分页读取", r.CallID); err == nil {
		ref["artifact_id"] = a.ID
	} else {
		toolLog.Warn("tool_artifact_registration", "task_id", t.State.ID, "call_id", r.CallID, "object_id", o.ID, "error", err.Error())
	}
	view.Result, _ = json.Marshal(ref)
	if r.Error != nil {
		copy := *r.Error
		copy.Message = toolspec.Preview(copy.Message, 512)
		view.Error = &copy
	}
	return view, nil
}

func (t *TaskStore) fetchRuntimeObject(ctx context.Context, obj taskdb.RuntimeObject) ([]byte, error) {
	b := obj.Data
	if len(b) != obj.Size || taskstate.Hash(b) != obj.ID {
		return nil, fmt.Errorf("task object digest mismatch")
	}
	return b, nil
}
