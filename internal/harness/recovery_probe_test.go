package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/recovery"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func TestRecoveryProbeResumeKeepsApprovalAndSavedResult(t *testing.T) {
	for _, stop := range []string{"pending_approval", "approved_before_dispatch", "result_saved"} {
		t.Run(stop, func(t *testing.T) {
			s := recoveryMCPFixture(t, "succeeded")
			d, r, bindings := recoveryMCPTask(t, s)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if stop == "result_saved" {
				r.Emit = func(e Event) {
					if e.Type == "tool_result" {
						cancel()
					}
				}
			} else {
				r.Reviewer = func(context.Context, ReviewInput) Decision { return Decision{Action: Ask} }
				r.Approve = func(_ context.Context, q ApprovalRequest) bool {
					if q.Step != 1 || q.RequestID == "" {
						t.Fatal("probe approval was not persisted", q)
					}
					if stop == "approved_before_dispatch" {
						if e := d.DB.Decide(q.RequestID, d.State.ID, "approve"); e != nil {
							t.Fatal(e)
						}
					}
					cancel()
					return false
				}
			}
			model := recoveryPlanClient(t, []string{statusPlan}, nil)
			if e := (&Agent{Client: model, Runner: r}).recoverCalls(ctx, d, bindings); e == nil {
				t.Fatal("expected interruption")
			}
			probe := d.State.CurrentStep.RecoveryProbe
			if probe == nil || stop == "result_saved" && probe.Call.Status != "done" || stop != "result_saved" && probe.Call.Status != "pending" {
				t.Fatal("wrong probe state", probe)
			}
			r.Close()
			d.Close()
			d2, e := OpenTask(s, "mcp-recover", true)
			if e != nil {
				t.Fatal(e)
			}
			defer d2.Close()
			if e = d2.State.ValidateResume(); e != nil {
				t.Fatal(e)
			}
			controls, e := d2.DB.Controls(d2.State.ID)
			if e != nil {
				t.Fatal(e)
			}
			if stop == "pending_approval" {
				if len(controls) != 1 || controls[0].Decision != "" {
					t.Fatal(controls)
				}
				if e = d2.DB.Decide(controls[0].ID, d2.State.ID, "approve"); e != nil {
					t.Fatal(e)
				}
			}
			r2 := &Runner{Store: s, checkpoint: d2, Reviewer: func(context.Context, ReviewInput) Decision {
				t.Error("replaced durable approval")
				return Decision{Action: Deny}
			}, Approve: func(context.Context, ApprovalRequest) bool { t.Error("asked user twice"); return false }}
			defer r2.Close()
			bindings, e = r2.Discover(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			model = recoveryPlanClient(t, []string{`{"action":"use_result","reason":"查询证实原导出完成","outcome":"succeeded","evidence_ids":["e1"],"correlation":"返回的reference=operation-7和原参数一致"}`}, func(in recovery.Input) {
				if len(in.Evidence) != 1 || !in.Evidence[0].Result.OK {
					t.Error("saved probe result not restored", in.Evidence)
				}
			})
			if e = (&Agent{Client: model, Runner: r2}).recoverCalls(context.Background(), d2, bindings); e != nil {
				t.Fatal(e)
			}
			log, _ := os.ReadFile(filepath.Join(s.Workspace, "calls.log"))
			if strings.Count(string(log), "ticket_view") != 1 {
				t.Fatal("probe repeated or skipped", string(log))
			}
			if d2.State.Calls != 1 || len(d2.State.Messages) != 2 || d2.State.CurrentStep.RecoveryProbe != nil {
				t.Fatal("invalid history", d2.State)
			}
			controls, e = d2.DB.Controls(d2.State.ID)
			if e != nil || len(controls) != 0 {
				t.Fatal("stale approvals", controls, e)
			}
		})
	}
}

func TestRecoveryUnknownExternalProbeDoesNotReplay(t *testing.T) {
	s := recoveryMCPFixture(t, "succeeded")
	d, r, bindings := recoveryMCPTask(t, s)
	d.State.CurrentStep.RecoveryProbe = &taskstate.RecoveryProbe{ParentCallID: "original", Call: taskstate.Call{ID: "interrupted-probe", Tool: "jobs__ticket_view", Arguments: json.RawMessage(`{"ticket":"ticket-7"}`), Status: "inflight", Attempts: 1}}
	if e := d.Save(); e != nil {
		t.Fatal(e)
	}
	model := recoveryPlanClient(t, nil, nil)
	e := (&Agent{Client: model, Runner: r}).recoverCalls(context.Background(), d, bindings)
	if e == nil || !strings.Contains(e.Error(), "RECOVERY_REQUIRED") {
		t.Fatal(e)
	}
	if d.State.CurrentStep.RecoveryProbe != nil || d.State.Call("original").Status != "inflight" {
		t.Fatal(d.State)
	}
	if _, e = os.Stat(filepath.Join(s.Workspace, "calls.log")); !os.IsNotExist(e) {
		t.Fatal("unknown probe replayed", e)
	}
	controls, e := d.DB.Controls(d.State.ID)
	if e != nil || len(controls) != 1 || !strings.Contains(string(controls[0].Payload), "RECOVERY_PROBE_UNKNOWN") {
		t.Fatal(controls, e)
	}
}

func TestRecoveryMCPRejectsEvidenceFromEarlierAttempt(t *testing.T) {
	s := recoveryMCPFixture(t, "not_executed")
	d, r, bindings := recoveryMCPTask(t, s)
	retry := `{"action":"retry","reason":"旧查询表示未执行","retry_basis":"not_executed","evidence_ids":["e1"],"correlation":"记录对应operation-7"}`
	a := &Agent{Client: recoveryPlanClient(t, []string{statusPlan, retry}, nil), Runner: r}
	if e := a.recoverCalls(context.Background(), d, bindings); e != nil {
		t.Fatal(e)
	}
	// A later dispatch has another uncertain outcome. The query before that
	// dispatch cannot prove that this new attempt also did not execute.
	c := d.State.Call("original")
	c.Status, c.Attempts = "inflight", c.Attempts+1
	if e := d.Save(); e != nil {
		t.Fatal(e)
	}
	a.Client = recoveryPlanClient(t, []string{retry}, func(in recovery.Input) {
		if len(in.Evidence) != 0 {
			t.Fatal("old evidence reused across dispatch attempts", in.Evidence)
		}
	})
	if e := a.recoverCalls(context.Background(), d, bindings); e == nil || !strings.Contains(e.Error(), "RECOVERY_REQUIRED") || c.Status != "inflight" {
		t.Fatal(e, c)
	}
}

func TestRecoveryMCPWaitRefreshesStatus(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprint(refresh), func(t *testing.T) {
			s := recoveryMCPFixture(t, "running")
			d, r, bindings := recoveryMCPTask(t, s)
			wait := `{"action":"wait","reason":"原调用仍在运行","evidence_ids":["e1"],"correlation":"查询记录为operation-7"}`
			a := &Agent{Client: recoveryPlanClient(t, []string{statusPlan, wait}, nil), Runner: r}
			if e := a.recoverCalls(context.Background(), d, bindings); e == nil || !strings.Contains(e.Error(), "RECOVERY_WAIT") {
				t.Fatal(e)
			}
			r.Close()
			d.Close()
			d2, e := OpenTask(s, "mcp-recover", true)
			if e != nil {
				t.Fatal(e)
			}
			defer d2.Close()
			r2 := &Runner{Store: s, Reviewer: fixtureReview, checkpoint: d2}
			defer r2.Close()
			bindings, e = r2.Discover(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			plans := []string{wait}
			if refresh {
				if e := os.WriteFile(filepath.Join(s.Workspace, "status"), []byte("succeeded"), 0600); e != nil {
					t.Fatal(e)
				}
				plans = []string{statusPlan, `{"action":"use_result","reason":"新的查询已完成","outcome":"succeeded","evidence_ids":["e2"],"correlation":"当前状态记录对应operation-7"}`}
			}
			first := true
			a = &Agent{Runner: r2, Client: recoveryPlanClient(t, plans, func(in recovery.Input) {
				if first && in.PreviousAction != "wait" {
					t.Fatal("waiting state not given to model", in.PreviousAction)
				}
				first = false
			})}
			e = a.recoverCalls(context.Background(), d2, bindings)
			if refresh && (e != nil || d2.State.Call("original").Status != "done") {
				t.Fatal(e)
			}
			if !refresh && (e == nil || !strings.Contains(e.Error(), "RECOVERY_REQUIRED")) {
				t.Fatal("reused stale waiting state", e)
			}
		})
	}
}

func TestRecoveryInputRetainsEvidenceLookupID(t *testing.T) {
	call := taskstate.Call{
		ID: "c", Tool: "builtin__write_file", Arguments: json.RawMessage(`{}`), Attempts: 1,
		Recovery: []json.RawMessage{json.RawMessage(`{"id":"e1","original_attempt":1,"tool":"lookup","arguments":{"id":9007199254740993},"result":{"ok":true}}`)},
	}
	a := Agent{Runner: &Runner{}}
	in := a.recoveryInput(&TaskStore{}, &call, Binding{PluginID: builtinID, Tool: Tool{Name: "write_file"}}, nil)
	if len(in.Evidence) != 1 || in.Evidence[0].Arguments["id"] != json.Number("9007199254740993") {
		t.Fatal(in.Evidence)
	}
}
