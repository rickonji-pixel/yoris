package taskstate

import (
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
	"os"
	"path/filepath"
	"testing"
)

func TestAtomicSnapshotAndProtocol(t *testing.T) {
	p := filepath.Join(t.TempDir(), "task", "state.json")
	s := State{Version: 2, ID: "task", SessionID: "session", Status: "running", Messages: []Message{}, CurrentStep: &Step{Number: 1, Phase: "tools", Calls: []Call{{ID: "c", Status: "inflight"}}}}
	if e := Save(p, &s); e != nil {
		t.Fatal(e)
	}
	b, e := Read(p)
	if e != nil {
		t.Fatal(e)
	}
	r, e := Decode(b, "task")
	if e != nil || !r.Blocked() {
		t.Fatal(e)
	}
	s.CurrentStep.Calls[0].Status = "done"
	s.CurrentStep.Calls[0].Result = &tool.Response{OK: true}
	if e = Save(p, &s); e != nil {
		t.Fatal(e)
	}
	b, _ = Read(p)
	r, e = Decode(b, "task")
	if e != nil || r.Blocked() || r.Revision != 2 {
		t.Fatal(r, e)
	}
	if _, e = Decode(b, "wrong"); e == nil {
		t.Fatal("wrong task accepted")
	}
	os.WriteFile(p, []byte(`{"schema_version":1}`), 0600)
	b, _ = Read(p)
	if _, e = Decode(b, "task"); e == nil {
		t.Fatal("old format silently accepted")
	}
}

func TestResumeRejectsBrokenProtocolReference(t *testing.T) {
	s := State{CurrentStep: &Step{Phase: "tools", AssistantIndex: 5}}
	if s.ValidateResume() == nil {
		t.Fatal("accepted out-of-range assistant")
	}
	s.Messages = []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "c", Function: FunctionCall{Name: "read", Arguments: `{"path":"one"}`}}}}}
	s.CurrentStep.AssistantIndex = 0
	s.CurrentStep.Calls = []Call{{ID: "c", Tool: "read", Arguments: []byte(`{"path":"two"}`), Status: "pending"}}
	if s.ValidateResume() == nil {
		t.Fatal("accepted mismatched arguments")
	}
	s.CurrentStep.Calls[0].Arguments = []byte(`{"path":"one"}`)
	if e := s.ValidateResume(); e != nil {
		t.Fatal(e)
	}
}

func TestResumePreservesIntegerArguments(t *testing.T) {
	s := State{
		Messages:    []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "c", Function: FunctionCall{Name: "read", Arguments: `{ "id": 9007199254740993, "tag": "<ok>" }`}}}}},
		CurrentStep: &Step{Phase: "tools", Calls: []Call{{ID: "c", Tool: "read", Arguments: []byte(`{"id":9007199254740993,"tag":"\u003cok\u003e"}`), Status: "pending"}}},
	}
	if err := s.ValidateResume(); err != nil {
		t.Fatal(err)
	}
	s.CurrentStep.Calls[0].Arguments = []byte(`{"id":9007199254740992,"tag":"<ok>"}`)
	if err := s.ValidateResume(); err == nil {
		t.Fatal("accepted the adjacent integer on resume")
	}
}

func TestMalformedModelJSONRemainsRecoverable(t *testing.T) {
	wire := `{"id":7,"id":8}`
	s := State{Version: 3, ID: "task", SessionID: "s", Status: "paused",
		Messages:    []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "c", Function: FunctionCall{Name: "read", Arguments: wire}}}}},
		CurrentStep: &Step{Number: 1, Phase: "tools", Calls: []Call{{ID: "c", Tool: "read", Arguments: JournalArguments(wire), Status: "pending"}}},
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := Save(path, &s); err != nil {
		t.Fatal(err)
	}
	b, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := Decode(b, "task")
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.ValidateResume(); err != nil || string(restored.Call("c").Arguments) != "null" || restored.Messages[0].ToolCalls[0].Function.Arguments != wire {
		t.Fatal(err)
	}
}
