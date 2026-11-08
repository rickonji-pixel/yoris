package taskstate

import (
	"localharness/internal/tool"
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
