package taskdb

import (
	"context"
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

// Read every text/JSON/binary SQL column after running the public admission,
// steering, model-attempt, checkpoint/receipt and compaction persistence paths.
func TestMySQLMetadataContainsNoContextBodies(t *testing.T) {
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
	marker := "NEVER_IN_SQL_" + fmt.Sprint(time.Now().UnixNano())
	goal := marker + " question"
	ctx := context.Background()
	_, _, e = db.Submit(DefaultProjectID, "", id, id, goal)
	if e != nil {
		t.Fatal(e)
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
	prompt, summary, memory := marker+" system", marker+" summary", marker+" memory view"
	result, _ := json.Marshal(map[string]string{"value": marker + " tool"})
	resp := tool.Response{ProtocolVersion: 1, CallID: "c", OK: true, Result: result}
	reply, _ := json.Marshal(resp)
	receipt := string(reply)
	large := strings.Repeat(marker+" source code\n", 1200)
	args, err := json.Marshal(map[string]string{"code": large})
	if err != nil {
		t.Fatal(err)
	}
	s.Messages = []taskstate.Message{{Role: "system", Content: &prompt}, {Role: "user", Content: &memory}, {Role: "user", Content: &summary}, {Role: "assistant", Reasoning: marker + " private reasoning", ToolCalls: []taskstate.ToolCall{{ID: "c", Type: "function", Function: taskstate.FunctionCall{Name: "write_file", Arguments: string(args)}}}}, {Role: "tool", ToolCallID: "c", Content: &receipt}}
	s.Status = "running"
	s.Revision++
	s.Context = &taskstate.Context{SessionManaged: true, SessionVersion: 1, CoveredThroughSeq: 1, SessionMemory: memory, SessionSummary: summary}
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 3, Calls: []taskstate.Call{{ID: "c", Tool: "write_file", Arguments: args, Invocation: &tool.Invocation{Tool: "write_file", Arguments: map[string]any{"code": large}}, Status: "done", Result: &resp}}}
	s.Memory.Notes = marker + " notes"
	obj := []byte(marker + " content bytes")
	oid := taskstate.Hash(obj)
	file := taskstate.Object{ID: oid, Kind: "tool_result", Size: len(obj)}
	s.Objects = []taskstate.Object{file}
	// Dispatch first, then record completion using the same immutable invocation.
	s.CurrentStep.Calls[0].Status = "inflight"
	s.CurrentStep.Calls[0].Result = nil
	s.Messages = s.Messages[:4]
	if e = db.SaveRuntime(s, "owner", nil, true); e != nil {
		t.Fatal(e)
	}
	s.CurrentStep.Calls[0].Status = "done"
	s.CurrentStep.Calls[0].Result = &resp
	s.Messages = append(s.Messages, taskstate.Message{Role: "tool", ToolCallID: "c", Content: &receipt})
	s.Revision++
	if e = db.SaveRuntime(s, "owner", map[string]RuntimeObject{oid: {Object: file, Data: obj}}, false); e != nil {
		t.Fatal(e)
	}
	input, e := json.Marshal(map[string]any{"model": "fixture", "messages": s.Messages, "tools": []any{map[string]string{"description": marker + " definition"}}})
	if e != nil {
		t.Fatal(e)
	}
	if e = db.RecordAttempt(ctx, id, "owner", s.Revision, 1, "main", input); e != nil {
		t.Fatal(e)
	}
	approvalPayload, e := json.Marshal(map[string]any{"call_id": "c", "arguments": json.RawMessage(args), "reason": marker + " review detail"})
	if e != nil {
		t.Fatal(e)
	}
	if e = db.RequestOwned("owner", Control{ID: id + "-approval", TaskID: id, Step: 1, Kind: "approval", Payload: approvalPayload}); e != nil {
		t.Fatal(e)
	}
	approval, e := db.Control(id + "-approval")
	if e != nil || string(approval.Payload) != string(approvalPayload) {
		t.Fatalf("approval body did not round trip: %v", e)
	}
	rows, e := db.Query("SELECT table_name,column_name FROM information_schema.columns WHERE table_schema=DATABASE() AND data_type IN ('json','varchar','char','longtext','mediumtext','text','tinytext','blob','longblob','mediumblob','tinyblob','binary','varbinary')")
	if e != nil {
		t.Fatal(e)
	}
	cols := map[string][]string{}
	for rows.Next() {
		var tbl, col string
		if e = rows.Scan(&tbl, &col); e != nil {
			t.Fatal(e)
		}
		cols[tbl] = append(cols[tbl], col)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		t.Fatal(e)
	}
	for tbl, fields := range cols {
		var terms []string
		var args []any
		for _, col := range fields {
			terms = append(terms, "LOCATE(?,CAST(`"+col+"` AS CHAR CHARACTER SET utf8mb4))>0")
			args = append(args, marker)
		}
		var n int
		if e = db.QueryRow("SELECT COUNT(*) FROM `"+tbl+"` WHERE "+strings.Join(terms, " OR "), args...).Scan(&n); e != nil || n != 0 {
			t.Fatalf("context marker found in %s: %d, err=%v", tbl, n, e)
		}
	}
	restored, e := db.RuntimeCheckpoint(id)
	if e != nil || restored.Memory.Notes != s.Memory.Notes || restored.Context.SessionSummary != summary || restored.CurrentStep.Calls[0].Result == nil || string(restored.CurrentStep.Calls[0].Result.Result) != string(result) {
		t.Fatalf("externalized context did not round trip: %v", e)
	}
	db.SetArchiveReader(&sessionarchive.Files{Root: t.TempDir(), Prefix: files.Prefix, Store: cloud})
	control, e := db.RecoveryControl(id)
	if e != nil || control.CurrentStep.Calls[0].Status != "done" || string(control.CurrentStep.Calls[0].Arguments) != string(args) || control.CurrentStep.Calls[0].Invocation.Arguments["code"] != large || control.CurrentStep.Calls[0].Result != nil || len(control.Messages) != 0 {
		t.Fatal("control fact", e)
	}
}
