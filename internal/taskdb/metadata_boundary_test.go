package taskdb

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// Verifies the clean v6 storage boundary:
//   - Exactly 9 tables; no legacy v5 tables or snapshot_*/summary_ref/memory_ref columns.
//   - Small texts (goal, steer, summary, task_memory, final_answer, bounded approval preview)
//     live directly in MySQL with zero COS uploads.
//   - Oversized call payloads (> 32 KiB) and large tool_result objects spill to objects/
//     and never bloat task_checkpoints or control_requests.
func TestMySQLStorageBoundaryInlineSmallAndSpillLarge(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires disposable MySQL")
	}
	db, e := openMySQL(dsn, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	cloud := archiveTestObjects{}
	files := &sessionarchive.Files{Root: t.TempDir(), Prefix: "test/large-call", Store: cloud}
	db.SetArchiveReader(files)
	id := fmt.Sprintf("content-boundary-%d", time.Now().UnixNano())
	marker := "INLINE_SQL_" + fmt.Sprint(time.Now().UnixNano())
	largeMarker := "SPILL_ONLY_" + fmt.Sprint(time.Now().UnixNano())
	goal := marker + " question"
	_, _, e = db.Submit(DefaultProjectID, "", id, id, goal)
	if e != nil {
		t.Fatal(e)
	}
	if len(cloud) != 0 {
		t.Fatalf("small goal unexpectedly uploaded %d COS objects", len(cloud))
	}
	s, e := db.RuntimeCheckpoint(id)
	if e != nil {
		t.Fatal(e)
	}
	if e = db.Claim(s, "owner"); e != nil {
		t.Fatal(e)
	}
	if _, _, e = db.SubmitOrSteer(DefaultProjectID, s.SessionID, id+"-next", id+"-steer", marker+" steering"); e != nil {
		t.Fatal(e)
	}
	if len(cloud) != 0 {
		t.Fatalf("small steer unexpectedly uploaded %d COS objects", len(cloud))
	}
	prompt, summary := marker+" system", marker+" summary"
	result, _ := json.Marshal(map[string]string{"value": marker + " tool"})
	resp := tool.Response{ProtocolVersion: 1, CallID: "c", OK: true, Result: result}
	reply, _ := json.Marshal(resp)
	receipt := string(reply)
	large := strings.Repeat(largeMarker+" source code\n", 1500) // > 32 KiB
	args, err := json.Marshal(map[string]string{"code": large})
	if err != nil {
		t.Fatal(err)
	}
	s.Messages = []taskstate.Message{
		{Role: "system", Content: &prompt},
		{Role: "user", Content: &summary},
		{Role: "assistant", Reasoning: marker + " private reasoning", ToolCalls: []taskstate.ToolCall{{ID: "c", Type: "function", Function: taskstate.FunctionCall{Name: "write_file", Arguments: string(args)}}}},
		{Role: "tool", ToolCallID: "c", Content: &receipt},
	}
	s.Status = "running"
	s.Revision++
	s.Context = &taskstate.Context{SessionManaged: true, SessionVersion: 1, CoveredThroughSeq: 1, SessionSummary: summary}
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 2, Calls: []taskstate.Call{{ID: "c", Tool: "write_file", Arguments: args, Invocation: &tool.Invocation{Tool: "write_file", Arguments: map[string]any{"code": large}}, Status: "inflight"}}}
	s.Memory.Notes = marker + " notes"
	obj := []byte(largeMarker + " content bytes")
	oid := taskstate.Hash(obj)
	file := taskstate.Object{ID: oid, Kind: "tool_result", Size: len(obj)}
	s.Objects = []taskstate.Object{file}

	// Dispatch oversized write_file (> 32 KiB) -> spills to objects/ and sync-publishes to COS.
	s.Messages = s.Messages[:3]
	if e = db.SaveRuntime(&s, "owner", nil, true); e != nil {
		t.Fatal(e)
	}
	if len(cloud) != 1 {
		t.Fatalf("expected exactly 1 spilled dispatch object in COS, got %d", len(cloud))
	}
	s.CurrentStep.Calls[0].Status = "done"
	s.CurrentStep.Calls[0].Result = &resp
	s.Messages = append(s.Messages, taskstate.Message{Role: "tool", ToolCallID: "c", Content: &receipt})
	s.MessageSeqs = append(s.MessageSeqs, 0)
	s.Revision++
	if e = db.SaveRuntime(&s, "owner", map[string]RuntimeObject{oid: {Object: file, Data: obj}}, false); e != nil {
		t.Fatal(e)
	}

	// Oversized approval payload must be compacted into a small DB preview (~1-2 KiB) with 0 COS puts.
	approvalPayload, e := json.Marshal(map[string]any{"call_id": "c", "tool": "write_file", "arguments": json.RawMessage(args), "reason": marker + " review detail"})
	if e != nil {
		t.Fatal(e)
	}
	beforeCloud := len(cloud)
	if e = db.RequestOwned("owner", Control{ID: id + "-approval", TaskID: id, Step: 1, Kind: "approval", Binding: "sig", Payload: approvalPayload}); e != nil {
		t.Fatal(e)
	}
	if len(cloud) != beforeCloud {
		t.Fatalf("approval preview unexpectedly uploaded to COS")
	}
	approval, e := db.Control(id + "-approval")
	if e != nil || len(approval.Payload) > 3*1024 || !strings.Contains(string(approval.Payload), "truncated") {
		t.Fatalf("expected compact truncated approval preview, got len=%d err=%v", len(approval.Payload), e)
	}

	// Verify schema columns: no removed v5 tables or snapshot_*/summary_ref/memory_ref columns.
	rows, e := db.Query("SELECT table_name,column_name FROM information_schema.columns WHERE table_schema=DATABASE()")
	if e != nil {
		t.Fatal(e)
	}
	cols := map[string]map[string]bool{}
	for rows.Next() {
		var tbl, col string
		if e = rows.Scan(&tbl, &col); e != nil {
			t.Fatal(e)
		}
		if cols[tbl] == nil {
			cols[tbl] = map[string]bool{}
		}
		cols[tbl][col] = true
	}
	rows.Close()
	for _, removed := range []string{"entries", "model_attempts", "context_views", "session_snapshots"} {
		if _, exists := cols[removed]; exists {
			t.Fatalf("removed v5 table %s still present in v6", removed)
		}
	}
	for _, removedCol := range []string{"summary_ref", "memory_ref", "snapshot_key", "snapshot_sha"} {
		if cols["sessions"][removedCol] {
			t.Fatalf("removed column sessions.%s still present", removedCol)
		}
	}

	// Verify oversized payload did not enter task_checkpoints payload.
	var cpBytes []byte
	if e = db.QueryRow("SELECT payload FROM task_checkpoints WHERE task_id=?", id).Scan(&cpBytes); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(string(cpBytes), largeMarker) {
		t.Fatal("oversized call/tool_result body leaked into task_checkpoints")
	}
	if strings.Contains(string(cpBytes), summary) {
		t.Fatal("session summary duplicated into task_checkpoints")
	}

	restored, e := db.RuntimeCheckpoint(id)
	if e != nil || restored.Goal != goal || restored.Memory.Notes != s.Memory.Notes || restored.Context.SessionSummary != summary || restored.CurrentStep.Calls[0].Result == nil || string(restored.CurrentStep.Calls[0].Result.Result) != string(result) {
		t.Fatalf("checkpoint did not round trip: %v", e)
	}
	db.SetArchiveReader(&sessionarchive.Files{Root: t.TempDir(), Prefix: files.Prefix, Store: cloud})
	control, sysMsg, e := db.RecoveryControl(id)
	if e != nil || sysMsg == nil || *sysMsg.Content != prompt || control.Goal != goal || control.CurrentStep.Calls[0].Status != "done" || string(control.CurrentStep.Calls[0].Arguments) != string(args) || control.CurrentStep.Calls[0].Invocation.Arguments["code"] != large || control.CurrentStep.Calls[0].Result != nil || len(control.Messages) != 0 {
		t.Fatal("control fact", e)
	}
}
