package sessionpersist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func takeOverOnEmptyDisk(t *testing.T, db *taskdb.DB, cloud *testCloud, id, prefix string) (*taskdb.DB, *Archiver, taskdb.Lease) {
	t.Helper()
	fresh := t.TempDir()
	next, err := taskdb.Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { next.Close() })
	a := New(next, fresh, prefix, cloud, serviceconfig.SessionArchiveConfig{})
	next.SetArchiveReader(a.files)
	if _, err := db.Exec("UPDATE tasks SET lease_until=TIMESTAMPADD(SECOND,-1,UTC_TIMESTAMP(6)) WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	l, err := next.ClaimNext(context.Background(), "replacement", time.Minute)
	if err != nil || l.TaskID != id {
		t.Fatal(l, err)
	}
	return next, a, l
}

func TestColdTakeoverKeepsAppliedSteeringInOrder(t *testing.T) {
	db, home := isolatedArchiveDB(t)
	ctx := context.Background()
	cloud := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
	const prefix, id = "qa/steering", "steering-recovery"
	a := New(db, home, prefix, cloud, serviceconfig.SessionArchiveConfig{})
	db.SetArchiveReader(a.files)
	s := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "analyze report", Status: "queued"}
	if err := db.Claim(s, "old"); err != nil {
		t.Fatal(err)
	}
	sys := "system"
	s.Status, s.Revision = "running", 1
	s.Messages = []taskstate.Message{{Role: "system", Content: &sys}, {Role: "user", Content: &s.Goal}}
	if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
		t.Fatal(err)
	}
	steer := func(request, text string) {
		t.Helper()
		if _, _, err := db.SubmitOrSteer(taskdb.DefaultProjectID, id, "unused", request, text); err != nil {
			t.Fatal(err)
		}
		pending, err := db.PendingSteering(id)
		if err != nil || len(pending) != 1 {
			t.Fatal(pending, err)
		}
		s.Messages = append(s.Messages, taskstate.Message{Role: "user", Content: &pending[0].Text})
		s.MessageSeqs = append(s.MessageSeqs, 0)
		s.SteeringIDs = []string{pending[0].ID}
		s.Revision++
		if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
			t.Fatal(err)
		}
		s.SteeringIDs = nil
	}
	steer("hint-1", "Only analyze South China")
	if err := a.Flush(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	steer("hint-2", "Calculate net income")
	// Distinct accepted inputs with identical text retain their own coordinates.
	steer("hint-3", "Only analyze South China")
	want := append([]taskstate.Message(nil), s.Messages...)
	call := taskstate.Call{ID: "read", Tool: "builtin__list", Status: "pending", Arguments: []byte("{}"), Semantics: "no_effect"}
	wire := taskstate.ToolCall{ID: call.ID, Type: "function", Function: taskstate.FunctionCall{Name: call.Tool, Arguments: "{}"}}
	s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: len(s.Messages), Calls: []taskstate.Call{call}}
	s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ReasoningContent: "unarchived reasoning", ToolCalls: []taskstate.ToolCall{wire}})
	s.MessageSeqs = append(s.MessageSeqs, 0)
	s.Revision++
	if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
		t.Fatal(err)
	}
	next, b, lease := takeOverOnEmptyDisk(t, db, cloud, id, prefix)
	// Accepted input loss is a storage incident, never an allowed ordinary gap.
	var payloadRaw string
	if err := db.QueryRow("SELECT payload FROM control_requests WHERE id='steer-hint-2'", ).Scan(&payloadRaw); err != nil {
		t.Fatal(err)
	}
	var steerPayload struct {
		ContentRef string `json:"content_ref"`
	}
	if err := json.Unmarshal([]byte(payloadRaw), &steerPayload); err != nil {
		t.Fatal(err)
	}
	hash := strings.TrimPrefix(steerPayload.ContentRef, "sha256:")
	key := prefix + "/objects/" + hash[:2] + "/" + hash
	body := cloud.objects[key]
	delete(cloud.objects, key)
	if _, err := b.RecoverLeased(ctx, lease); !errors.Is(err, taskdb.ErrPublishedContentUnavailable) {
		t.Fatal("lost accepted input was treated as ordinary reasoning loss", err)
	}
	cloud.objects[key] = body
	resumed, err := b.RecoverLeased(ctx, lease)
	if err != nil || !reflect.DeepEqual(resumed.Messages, want) {
		t.Fatalf("accepted inputs lost, reordered or duplicated: got=%+v error=%v", resumed.Messages, err)
	}
	pending, err := next.PendingSteering(id)
	if err != nil || len(pending) != 0 {
		t.Fatal("applied steering was queued again", pending, err)
	}
	resumed.Revision++
	if err := next.SaveRuntime(&resumed, lease.Owner, nil, false); err != nil {
		t.Fatal(err)
	}
	// An ordinary second restore reads the new exact view, without reinjection.
	lease.Revision = resumed.Revision
	again, err := b.RecoverLeased(ctx, lease)
	if err != nil || !reflect.DeepEqual(again.Messages, want) {
		t.Fatal("second restore duplicated inputs", again.Messages, err)
	}
}

func TestColdTakeoverUsesCompleteEffectReceipts(t *testing.T) {
	for _, mode := range []string{"counter_lag", "current_done", "unknown_result"} {
		t.Run(mode, func(t *testing.T) {
			db, home := isolatedArchiveDB(t)
			ctx := context.Background()
			cloud := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
			const prefix, id = "qa/effect", "effect-recovery"
			a := New(db, home, prefix, cloud, serviceconfig.SessionArchiveConfig{})
			db.SetArchiveReader(a.files)
			last := 0
			s := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "write a report then list files", Status: "queued", LastEffectStep: &last}
			if err := db.Claim(s, "old"); err != nil {
				t.Fatal(err)
			}
			sys := "system"
			s.Status, s.Revision = "running", 1
			s.Messages = []taskstate.Message{{Role: "system", Content: &sys}, {Role: "user", Content: &s.Goal}}
			if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
				t.Fatal(err)
			}
			call := taskstate.Call{ID: "write", Tool: "builtin__write", Status: "pending", Arguments: []byte("{}"), Semantics: "idempotent"}
			wire := taskstate.ToolCall{ID: call.ID, Type: "function", Function: taskstate.FunctionCall{Name: call.Tool, Arguments: "{}"}}
			s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ToolCalls: []taskstate.ToolCall{wire}})
			s.MessageSeqs = append(s.MessageSeqs, 0)
			s.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 2, Calls: []taskstate.Call{call}}
			s.Revision++
			if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
				t.Fatal(err)
			}
			s.CurrentStep.Calls[0].Status, last = "inflight", 1
			s.Revision++
			if err := db.SaveRuntime(&s, "old", nil, true); err != nil {
				t.Fatal(err)
			}
			result := &tool.Response{ProtocolVersion: 1, CallID: call.ID, OK: true, Result: json.RawMessage(`{"written":true}`)}
			if mode == "unknown_result" {
				result.OK, result.EffectsUnknown = false, true
				result.Error = &tool.ToolError{Code: "OFFLINE", Message: "execution outcome unknown"}
			}
			s.CurrentStep.Calls[0].Status, s.CurrentStep.Calls[0].Result = "done", result
			body, _ := json.Marshal(result)
			text := string(body)
			s.Messages = append(s.Messages, taskstate.Message{Role: "tool", ToolCallID: call.ID, Content: &text})
			s.MessageSeqs = append(s.MessageSeqs, 0)
			s.Calls, s.Successful = 1, 1
			s.Revision++
			if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
				t.Fatal(err)
			}
			// All effect bytes are archived while CompletedSteps is still zero.
			if err := a.Flush(ctx, id, true); err != nil {
				t.Fatal(err)
			}
			want := append([]taskstate.Message(nil), s.Messages...)
			if mode != "current_done" {
				s.CurrentStep, s.CompletedSteps = nil, 1
				s.Revision++
				if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
					t.Fatal(err)
				}
				read := taskstate.Call{ID: "read", Tool: "builtin__list", Status: "pending", Arguments: []byte("{}"), Semantics: "no_effect"}
				readWire := taskstate.ToolCall{ID: read.ID, Type: "function", Function: taskstate.FunctionCall{Name: read.Tool, Arguments: "{}"}}
				s.CurrentStep = &taskstate.Step{Number: 2, Phase: "tools", AssistantIndex: len(s.Messages), Calls: []taskstate.Call{read}}
				s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ReasoningContent: "unarchived read", ToolCalls: []taskstate.ToolCall{readWire}})
				s.MessageSeqs = append(s.MessageSeqs, 0)
			} else {
				s.Memory.Notes = "not yet archived"
			}
			s.Revision++
			if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
				t.Fatal(err)
			}
			next, b, lease := takeOverOnEmptyDisk(t, db, cloud, id, prefix)
			resumed, err := b.RecoverLeased(ctx, lease)
			if mode == "unknown_result" {
				row, loadErr := next.Task(id)
				if err == nil || loadErr != nil || row.Status != "paused" {
					t.Fatal("unknown effect receipt accepted", err, loadErr, row.Status)
				}
				return
			}
			if err != nil || resumed.CurrentStep != nil || !reflect.DeepEqual(resumed.Messages, want) {
				t.Fatal("complete effect evidence not restored", resumed, err)
			}
		})
	}
}

func TestClosedEffectEvidenceRejectsAnEarlierGap(t *testing.T) {
	db, home := isolatedArchiveDB(t)
	ctx := context.Background()
	cloud := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
	const prefix, id = "qa/effect-gap", "effect-gap"
	a := New(db, home, prefix, cloud, serviceconfig.SessionArchiveConfig{})
	db.SetArchiveReader(a.files)
	s := taskstate.State{Version: 3, ID: id, SessionID: id, Goal: "write two reports", Status: "queued"}
	if err := db.Claim(s, "old"); err != nil {
		t.Fatal(err)
	}
	sys := "system"
	s.Status, s.Revision = "running", 1
	s.Messages = []taskstate.Message{{Role: "system", Content: &sys}, {Role: "user", Content: &s.Goal}}
	if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
		t.Fatal(err)
	}
	for step := 1; step <= 2; step++ {
		callID := fmt.Sprintf("write-%d", step)
		result := &tool.Response{ProtocolVersion: 1, CallID: callID, OK: true, Result: json.RawMessage(`{"written":true}`)}
		wire := taskstate.ToolCall{ID: callID, Type: "function", Function: taskstate.FunctionCall{Name: "builtin__write", Arguments: "{}"}}
		body, _ := json.Marshal(result)
		text := string(body)
		s.CurrentStep = &taskstate.Step{Number: step, Phase: "tools", AssistantIndex: len(s.Messages), Calls: []taskstate.Call{{ID: callID, Tool: wire.Function.Name, Arguments: []byte("{}"), Status: "done", Semantics: "idempotent", Result: result}}}
		s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ToolCalls: []taskstate.ToolCall{wire}}, taskstate.Message{Role: "tool", ToolCallID: callID, Content: &text})
		s.MessageSeqs = append(s.MessageSeqs, 0, 0)
		s.Revision++
		if err := db.SaveRuntime(&s, "old", nil, false); err != nil {
			t.Fatal(err)
		}
	}
	// Seal a segment where step 1 is marked missing and only step 2 has receipts.
	active, err := a.files.ReadActive(id, 5)
	if err != nil || len(active) != 5 {
		t.Fatal(len(active), err)
	}
	withGap := []sessionarchive.Record{
		active[0],
		{Seq: 2, TaskID: id, Missing: true},
		{Seq: 3, TaskID: id, Missing: true},
		active[3],
		active[4],
	}
	obj, _, err := a.files.PutSegment(ctx, id, withGap)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.PublishSegment(ctx, id, obj); err != nil {
		t.Fatal(err)
	}
	fresh := t.TempDir()
	next, err := taskdb.Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	b := New(next, fresh, prefix, cloud, serviceconfig.SessionArchiveConfig{})
	next.SetArchiveReader(b.files)
	if ok, err := next.HasClosedStepEvidence(ctx, id, id, 1, 2, 1); err != nil || !ok {
		t.Fatal("latest operation should be independently verifiable", ok, err)
	}
	if ok, err := next.HasClosedStepEvidence(ctx, id, id, 0, 2, 1); err != nil || ok {
		t.Fatal("latest receipt hid an earlier evidence gap", ok, err)
	}
}

// Regression: queueing a follow-up task T2 (revision=0) and running Flush must
// NEVER replace T1's snapshot with an empty revision-0 snapshot or wipe T1's
// archived compaction summary on cold takeover of T2.
func TestQueuedFollowupDoesNotOverwriteSummaryOnColdTakeover(t *testing.T) {
	db, home := isolatedArchiveDB(t)
	ctx := context.Background()
	cloud := &testCloud{objects: map[string][]byte{}, reads: map[string]int{}}
	const prefix, session = "qa/summary-preserve", "sess-preserve"
	a := New(db, home, prefix, cloud, serviceconfig.SessionArchiveConfig{})
	db.SetArchiveReader(a.files)

	// 1. T1 runs, compacts (version 1), and completes.
	if err := db.CreateSession(taskdb.DefaultProjectID, session, "preserve"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.Submit(taskdb.DefaultProjectID, session, "t1", "req-t1", "first goal"); err != nil {
		t.Fatal(err)
	}
	l1, err := db.ClaimNext(ctx, "w1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := db.RuntimeCheckpoint("t1")
	if err != nil {
		t.Fatal(err)
	}
	sys, mem, sum, ans := "system", "session memory v1", "session summary v1", "t1 answer"
	s1.Status, s1.Revision, s1.CompletedSteps = "completed", 1, 1
	s1.Messages = []taskstate.Message{{Role: "system", Content: &sys}, {Role: "user", Content: &mem}, {Role: "user", Content: &sum}, {Role: "assistant", Content: &ans}}
	s1.Context = &taskstate.Context{SessionManaged: true, SessionVersion: 1, CoveredThroughSeq: 1, SessionMemory: mem, SessionSummary: sum}
	if err := db.SaveRuntime(&s1, l1.Owner, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Release("t1", l1.Owner); err != nil {
		t.Fatal(err)
	}

	// 2. T2 is submitted (queued, revision=0) BEFORE T1's Flush runs!
	if _, _, err := db.Submit(taskdb.DefaultProjectID, session, "t2", "req-t2", "second goal"); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(ctx, session, true); err != nil {
		t.Fatal(err)
	}
	snap, err := db.ArchiveSnapshot(ctx, session)
	if err != nil || snap.TaskID != "t1" || snap.Revision != 1 {
		t.Fatalf("queued t2 hijacked session snapshot: %+v, err=%v", snap, err)
	}

	// 3. T2 is claimed, starts running (unarchived step 1), then crashes with disk loss.
	l2, err := db.ClaimNext(ctx, "w1", time.Minute)
	if err != nil || l2.TaskID != "t2" {
		t.Fatal(l2, err)
	}
	s2, err := db.RuntimeCheckpoint("t2")
	if err != nil {
		t.Fatal(err)
	}
	s2.Status, s2.Revision = "running", 1
	readCall := taskstate.Call{ID: "r1", Tool: "builtin__list", Status: "pending", Arguments: []byte("{}"), Semantics: "no_effect"}
	wire := taskstate.ToolCall{ID: "r1", Type: "function", Function: taskstate.FunctionCall{Name: "builtin__list", Arguments: "{}"}}
	s2.Messages = []taskstate.Message{{Role: "system", Content: &sys}, {Role: "user", Content: &s2.Goal}, {Role: "assistant", ToolCalls: []taskstate.ToolCall{wire}}}
	s2.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 2, Calls: []taskstate.Call{readCall}}
	if err := db.SaveRuntime(&s2, l2.Owner, nil, false); err != nil {
		t.Fatal(err)
	}

	// 4. Cold worker takes over T2 on empty disk. T1's summary MUST survive!
	next, b, l2Cold := takeOverOnEmptyDisk(t, db, cloud, "t2", prefix)
	if _, err := b.RecoverLeased(ctx, l2Cold); err != nil {
		t.Fatal(err)
	}
	view, _, err := next.SessionTail("t2")
	if err != nil || view.Version != 1 || view.Summary != sum || view.MemoryView != mem {
		t.Fatalf("cold takeover wiped archived session summary: %+v, err=%v", view, err)
	}
}
