package harness

import (
	"context"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/modelconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Explicit opt-in. Only this generated temporary workspace is sent to the configured services.
func TestLiveRuntimeRoundTrip(t *testing.T) {
	if os.Getenv("HARNESS_RUNTIME_LIVE") != "1" {
		t.Skip("opt-in synthetic model/COS acceptance")
	}
	cfg, e := modelconfig.Load()
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	testExecutor(t, root, false)
	s, _ := NewStore(t.TempDir(), "")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := &ModelClient{Key: cfg.Key, Model: cfg.Model, BaseURL: cfg.BaseURL}
	review := ReviewerFromEnv()
	if review == nil {
		t.Fatal("review model missing")
	}
	decision := review(ctx, ReviewInput{Goal: "读取本测试工作区的note.txt", Tool: "builtin__read_file", Description: "读取工作区内文本文件", Arguments: map[string]any{"path": "note.txt"}, Effect: EffectRead, Workspace: "synthetic-test-workspace"})
	if decision.Action != Allow || decision.Source != "model" {
		t.Fatal("live review", decision)
	}
	t.Log("live approval: allow")
	id := fmt.Sprintf("live-runtime-%d", time.Now().UnixNano())
	answer, e := (&Agent{TaskID: id, Client: client, Runner: &Runner{Store: s, Reviewer: review}, MaxTurns: 4}).Run(ctx, "这是合成测试。请调用一次 builtin__current_time 获取时间，然后用一句话报告该时间。不要访问其它工具。")
	if e != nil || answer == "" {
		t.Fatal("live main task", e)
	}
	st, e := LoadTaskState(s, id)
	if e != nil || st.Status != "completed" || st.Calls != 1 {
		t.Fatal(st.Status, st.Calls, e)
	}
	t.Log("live main model: stream + tool loop completed")
	// Simulate a completed file effect with the reply lost before Runtime could save it.
	os.WriteFile(filepath.Join(root, "note.txt"), []byte("synthetic recovery evidence\n"), 0600)
	d, e := OpenTask(s, id+"-recover", false)
	if e != nil {
		t.Fatal(e)
	}
	d.State.Goal = "在工作区新建note.txt，完整内容为synthetic recovery evidence加换行。"
	d.State.Status = "paused"
	d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 0, Calls: []taskstate.Call{{ID: "write1", Tool: "builtin__write_file", Arguments: json.RawMessage(`{"path":"note.txt","content":"synthetic recovery evidence\n"}`), Status: "inflight", Attempts: 1}}}
	d.State.Messages = []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "write1", Type: "function", Function: FunctionCall{Name: "builtin__write_file", Arguments: string(d.State.CurrentStep.Calls[0].Arguments)}}}}}
	runner := &Runner{Store: s, Reviewer: review, checkpoint: d}
	bindings, e := runner.Discover(ctx)
	if e != nil {
		t.Fatal(e)
	}
	agent := Agent{Runner: runner, Client: client}
	e = agent.recoverCalls(ctx, d, bindings)
	runner.Close()
	if e != nil {
		d.Close()
		t.Fatal("live recovery", e)
	}
	if d.State.Call("write1").Result.Source != "recovery_verified" {
		t.Fatal("recovery did not verify actual file")
	}
	t.Log("live recovery: inspected file and confirmed exact content")
	if e = d.ArchiveNow(ctx); e != nil {
		t.Fatal(e)
	}
	before, _ := d.DB.Task(d.State.ID)
	d.State.Status = "completed"
	d.State.CurrentStep = nil
	d.State.CompletedSteps = 1
	d.State.Messages = append(d.State.Messages, textMessage("assistant", "Synthetic recovery complete"))
	if e = d.Save(); e != nil {
		t.Fatal(e)
	}
	if e = d.ArchiveNow(ctx); e != nil {
		t.Fatal(e)
	}
	after, _ := d.DB.Task(d.State.ID)
	taskID := d.State.ID
	revision := d.State.Revision
	dir := d.dir
	d.Close()
	if before.Key != after.Key || after.ArchivedRevision <= before.ArchivedRevision {
		t.Fatal("COS did not overwrite the fixed key")
	}
	if e = os.Remove(filepath.Join(dir, "state.json")); e != nil {
		t.Fatal(e)
	}
	restored, e := OpenTask(s, taskID, true)
	if e != nil {
		t.Fatal(e)
	}
	defer restored.Close()
	if restored.State.Revision != revision || restored.State.Status != "completed" {
		t.Fatal("restored wrong snapshot")
	}
	t.Logf("COS PUT/overwrite/GET + SHA-256 + DB revision passed; object=%s", after.Key)
}
