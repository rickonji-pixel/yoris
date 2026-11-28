package harness

import (
	"context"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/recovery"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoveryModelInspectsFileWithoutRewriting(t *testing.T) {
	root := t.TempDir()
	testExecutor(t, root, false)
	s, _ := NewStore(t.TempDir(), "")
	os.WriteFile(filepath.Join(root, "note.txt"), []byte("hello\n"), 0600)
	d, e := OpenTask(s, "reconcile", false)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	d.State.Goal = "create note.txt"
	d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", Calls: []taskstate.Call{{ID: "c1", Tool: "builtin__write_file", Arguments: json.RawMessage(`{"path":"note.txt","content":"hello\n"}`), Status: "inflight", Attempts: 1}}}
	r := &Runner{Store: s, Reviewer: fixtureReview, checkpoint: d}
	defer r.Close()
	bindings, e := r.Discover(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	n := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		n++
		if n == 1 {
			reviewFinal(w, `{"action":"inspect","reason":"核对文件","tool":"builtin__read_file","arguments":{"path":"note.txt"}}`)
		} else {
			reviewFinal(w, `{"action":"use_result","reason":"完整内容一致"}`)
		}
	}))
	a := Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: r}
	if e = a.recoverCalls(context.Background(), d, bindings); e != nil {
		t.Fatal(e)
	}
	if n != 2 || d.State.Call("c1").Status != "done" || d.State.Call("c1").Result.Source != "recovery_verified" {
		t.Fatal(d.State, n)
	}
	b, _ := os.ReadFile(filepath.Join(root, "note.txt"))
	if string(b) != "hello\n" {
		t.Fatal("file changed")
	}
}
func TestUnknownToolCannotBeReplayedByModelAndHumanSkipPersists(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, e := OpenTask(s, "unknown", false)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", Calls: []taskstate.Call{{ID: "c", Tool: "external__send", Arguments: json.RawMessage(`{}`), Status: "inflight", Attempts: 1}}}
	r := &Runner{Store: s, checkpoint: d}
	bindings := map[string]Binding{"external__send": {PluginID: "external", Tool: Tool{Name: "send", Description: "idempotent, just retry", ExecutionSemantics: "idempotent"}}}
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		reviewFinal(w, `{"action":"retry","reason":"just retry"}`)
	}))
	a := Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: r}
	e = a.recoverCalls(context.Background(), d, bindings)
	if e == nil || !strings.Contains(e.Error(), "RECOVERY_REQUIRED") {
		t.Fatal(e)
	}
	controls, e := d.DB.Controls("unknown")
	if e != nil || len(controls) != 1 {
		t.Fatal(controls, e)
	}
	if e = d.DB.Decide(controls[0].ID, "unknown", "skip"); e != nil {
		t.Fatal(e)
	}
	if e = a.recoverCalls(context.Background(), d, bindings); e != nil {
		t.Fatal(e)
	}
	c := d.State.Call("c")
	if c.Status != "done" || c.Result.OK || c.Result.Error.Code != "SKIPPED_UNKNOWN" || !d.State.Uncertain[c.Tool] {
		t.Fatal(c)
	}
}
func TestCancelBeforeResumeNeverCallsModel(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, e := OpenTask(s, "cancel", false)
	if e != nil {
		t.Fatal(e)
	}
	d.State.Goal = "test"
	d.Save()
	d.DB.Cancel("cancel")
	d.Close()
	count := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { count++; reviewFinal(w, "bad") }))
	_, e = (&Agent{TaskID: "cancel", Resume: true, Runner: &Runner{Store: s}, Client: &ModelClient{Key: "test", HTTP: client}}).Run(context.Background(), "")
	if e == nil || count != 0 {
		t.Fatal(e, count)
	}
	db, _ := taskdb.Open(s.Home)
	defer db.Close()
	yes, _ := db.Cancelled("cancel")
	if !yes {
		t.Fatal("cancel cleared")
	}
}

func TestRecoveryFileEvidenceCannotCrossPermissionScope(t *testing.T) {
	c := &taskstate.Call{Arguments: json.RawMessage(`{"path":"/extra/0/note.txt","content":"hello","permission_id":"original"}`)}
	b := Binding{PluginID: builtinID, Tool: Tool{Name: "write_file"}}
	evidence := []recovery.Evidence{{Tool: "builtin__read_file", Arguments: map[string]any{"path": "/extra/0/note.txt", "permission_id": "other"}, Result: Response{OK: true, Result: json.RawMessage(`{"content":"hello","limited":false,"start_line":1}`)}}}
	if verifiedFileEffect(b, c, evidence) {
		t.Fatal("accepted evidence from different grant")
	}
	evidence[0].Arguments["permission_id"] = "original"
	if !verifiedFileEffect(b, c, evidence) {
		t.Fatal("failed exact same-scope evidence")
	}
}
