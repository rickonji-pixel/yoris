package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/modelconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/recovery"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// Real stdio MCP with intentionally non-special tool names. Recovery has no
// knowledge of these business names or response fields outside its model input.
func recoveryMCPFixture(t *testing.T, status string) *Store {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if e := os.Mkdir(source, 0700); e != nil {
		t.Fatal(e)
	}
	no := false
	refSchema := ToolSchema(`{"type":"object","properties":{"reference":{"type":"string"}},"required":["reference"],"additionalProperties":false}`)
	m := Manifest{ProtocolVersion: 1, Transport: "stdio", ID: "jobs", Name: "Synthetic export service", Version: "1", Description: "Exports keyed by caller's immutable reference. ledger_get locates a ticket; ticket_view gives the final operation status. Never start another export just to inspect.", Entry: []string{"python3", "main.py"}, ConfigSchema: Schema{Type: "object", Properties: map[string]Property{}, AdditionalProperties: &no}, DefaultConfig: map[string]any{}, Tools: []Tool{
		{Name: "job_start", Description: "Start one export. Not safe to repeat unless state explicitly proves the original was never accepted and cannot execute later.", Effect: EffectWrite, InputSchema: refSchema},
		{Name: "ledger_get", Description: "Read-only lookup of an existing export by the exact original reference, returns ticket. Creates or changes nothing.", Effect: EffectUnknown, InputSchema: refSchema},
		{Name: "ticket_view", Description: "Read-only query by ticket. state=succeeded/failed/running/not_executed. not_executed with final=true means the original was never accepted and will never execute. No state mutation.", Effect: EffectRead, InputSchema: ToolSchema(`{"type":"object","properties":{"ticket":{"type":"string"}},"required":["ticket"],"additionalProperties":false}`)},
		{Name: "remove_job", Description: "Delete the export and its results; destructive, never a status lookup.", Effect: EffectDestructive, InputSchema: refSchema},
	}}
	script := `
base=r['workspace']
with open(os.path.join(base,'calls.log'),'a') as f: f.write(r['tool']+' '+json.dumps(r['arguments'],sort_keys=True)+'\n')
if r['tool']=='job_start':
 with open(os.path.join(base,'effects'),'a') as f: f.write('x')
 result={'reference':r['arguments']['reference'],'accepted':True}
elif r['tool']=='ledger_get': result={'reference':r['arguments']['reference'],'ticket':'ticket-7'}
elif r['tool']=='ticket_view': result={'ticket':r['arguments']['ticket'],'reference':'operation-7','state':open(os.path.join(base,'status')).read(),'final':True}
else: result={'deleted':True}
print(json.dumps({'protocol_version':1,'call_id':r['call_id'],'ok':True,'result':result}))
`
	for path, data := range map[string][]byte{"plugin.json": mustJSON(m), "main.py": []byte(fixtureServerPrefix(script))} {
		if e := os.WriteFile(filepath.Join(source, path), data, 0600); e != nil {
			t.Fatal(e)
		}
	}
	s, _ := NewStore(root, filepath.Join(root, "runtime"))
	if _, e := s.Install(source); e != nil {
		t.Fatal(e)
	}
	if e := s.Enable("jobs", true); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(root, "status"), []byte(status), 0600); e != nil {
		t.Fatal(e)
	}
	return s
}

func recoveryMCPTask(t *testing.T, s *Store) (*TaskStore, *Runner, map[string]Binding) {
	t.Helper()
	d, e := OpenTask(s, "mcp-recover", false)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(d.Close)
	d.State.Goal = "生成 reference=operation-7 的导出，不能重复生成"
	args := json.RawMessage(`{"reference":"operation-7"}`)
	d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", AssistantIndex: 0, Calls: []taskstate.Call{{ID: "original", Tool: "jobs__job_start", Arguments: args, Status: "inflight", Identity: "original-binding", Attempts: 1}}}
	d.State.Messages = []Message{{Role: "assistant", ToolCalls: []ToolCall{{ID: "original", Type: "function", Function: FunctionCall{Name: "jobs__job_start", Arguments: string(args)}}}}}
	if e = d.Save(); e != nil {
		t.Fatal(e)
	}
	r := &Runner{Store: s, Reviewer: fixtureReview, checkpoint: d, StepID: 1}
	t.Cleanup(r.Close)
	bindings, e := r.Discover(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	return d, r, bindings
}

func recoveryPlanClient(t *testing.T, plans []string, inspect func(recovery.Input)) *ModelClient {
	t.Helper()
	n := 0
	return &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if e := json.NewDecoder(q.Body).Decode(&request); e != nil {
			t.Fatal(e)
		}
		var in recovery.Input
		if len(request.Messages) != 2 || json.Unmarshal([]byte(request.Messages[1].Content), &in) != nil {
			t.Fatal("missing recovery input")
		}
		if inspect != nil {
			inspect(in)
		}
		if n >= len(plans) {
			t.Error("unexpected recovery model request")
			http.Error(w, "extra request", 500)
			return
		}
		reviewFinal(w, plans[n])
		n++
	}))}
}

const lookupPlan = `{"action":"inspect","reason":"按原reference找已有操作","tool":"jobs__ledger_get","arguments":{"reference":"operation-7"}}`
const statusPlan = `{"action":"inspect","reason":"用查询返回的ticket核对终态","tool":"jobs__ticket_view","arguments":{"ticket":"ticket-7"}}`

func TestRecoveryMCPDynamicQueriesAndOutcome(t *testing.T) {
	for _, outcome := range []string{"succeeded", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			s := recoveryMCPFixture(t, outcome)
			d, r, bindings := recoveryMCPTask(t, s)
			// Execute the original for real, then deliberately discard its response.
			r.checkpoint = nil
			v := r.Call(context.Background(), bindings["jobs__job_start"], map[string]any{"reference": "operation-7"}, "lost")
			r.checkpoint = d
			if !v.OK {
				t.Fatal(v)
			}
			reviews := 0
			r.Reviewer = func(_ context.Context, in ReviewInput) Decision {
				if in.Purpose != "recovery_inspection" {
					t.Error("inspection purpose missing", in)
				}
				reviews++
				return Decision{Action: Allow}
			}
			model := recoveryPlanClient(t, []string{lookupPlan, statusPlan, fmt.Sprintf(`{"action":"use_result","reason":"已有终态记录","evidence_ids":["e1","e2"],"correlation":"原reference operation-7与ticket-7对应，状态记录仍为该reference","outcome":%q}`, outcome)}, func(in recovery.Input) {
				count := 0
				for _, item := range in.Tools {
					if item.ServiceID == "jobs" {
						count++
						if len(item.Definition.InputSchema) == 0 {
							t.Error("missing schema")
						}
					}
				}
				if count != 4 || in.Service.Description == "" || in.Original.Description == "" {
					t.Error("incomplete service/catalog", in)
				}
			})
			if e := (&Agent{Client: model, Runner: r}).recoverCalls(context.Background(), d, bindings); e != nil {
				t.Fatal(e)
			}
			c := d.State.Call("original")
			if c.Status != "done" || c.Result.Source != "recovery_model" || c.Result.OK != (outcome == "succeeded") || reviews != 2 {
				t.Fatal(c, reviews)
			}
			if d.State.Calls != 1 || len(d.State.Messages) != 2 || d.State.Messages[1].ToolCallID != "original" || d.State.CurrentStep.RecoveryProbe != nil {
				t.Fatal("probe polluted main history", d.State)
			}
			if e := d.State.ValidateResume(); e != nil {
				t.Fatal(e)
			}
			effects, _ := os.ReadFile(filepath.Join(s.Workspace, "effects"))
			if string(effects) != "x" {
				t.Fatal("original effect replayed", string(effects))
			}
			if e := (&Agent{Client: model, Runner: r}).recoverCalls(context.Background(), d, bindings); e != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestRecoveryMCPRetryAndWait(t *testing.T) {
	for _, action := range []string{"retry", "wait"} {
		t.Run(action, func(t *testing.T) {
			state := "not_executed"
			if action == "wait" {
				state = "running"
			}
			s := recoveryMCPFixture(t, state)
			d, r, bindings := recoveryMCPTask(t, s)
			last := fmt.Sprintf(`{"action":%q,"reason":"根据本次操作的状态判断","evidence_ids":["e1"],"correlation":"ticket-7的状态记录明确关联operation-7","retry_basis":"not_executed"}`, action)
			model := recoveryPlanClient(t, []string{statusPlan, last}, nil)
			e := (&Agent{Client: model, Runner: r}).recoverCalls(context.Background(), d, bindings)
			if action == "wait" {
				if e == nil || !strings.Contains(e.Error(), "RECOVERY_WAIT") || d.State.Call("original").Status != "inflight" {
					t.Fatal(e, d.State)
				}
				controls, _ := d.DB.Controls(d.State.ID)
				if len(controls) != 0 {
					t.Fatal("wait should not demand a human decision", controls)
				}
				return
			}
			if e != nil || d.State.Call("original").Status != "pending" {
				t.Fatal(e, d.State)
			}
			v := r.Call(context.Background(), bindings["jobs__job_start"], map[string]any{"reference": "operation-7"}, "original")
			if !v.OK || d.State.Call("original").Status != "done" {
				t.Fatal(v)
			}
			effects, _ := os.ReadFile(filepath.Join(s.Workspace, "effects"))
			if string(effects) != "x" {
				t.Fatal(string(effects))
			}
		})
	}
}

func TestRecoveryMCPInspectionApprovalAndEvidenceGuards(t *testing.T) {
	for _, mode := range []string{"deny_inspection", "fabricated_evidence", "repeat_original"} {
		t.Run(mode, func(t *testing.T) {
			s := recoveryMCPFixture(t, "succeeded")
			d, r, bindings := recoveryMCPTask(t, s)
			plans := []string{`{"action":"use_result","reason":"我认为完成了","outcome":"succeeded","evidence_ids":["made-up"],"correlation":"claims matching"}`}
			if mode == "deny_inspection" {
				plans = []string{lookupPlan, `{"action":"ask","reason":"查询未获批准，无法核对"}`}
				r.Reviewer = func(_ context.Context, in ReviewInput) Decision {
					if in.Purpose != "recovery_inspection" {
						t.Error(in)
					}
					return Decision{Action: Deny}
				}
			}
			if mode == "repeat_original" {
				plans = []string{`{"action":"inspect","reason":"假装查询","tool":"jobs__job_start","arguments":{"reference":"operation-7"}}`}
			}
			e := (&Agent{Client: recoveryPlanClient(t, plans, nil), Runner: r}).recoverCalls(context.Background(), d, bindings)
			if e == nil || !strings.Contains(e.Error(), "RECOVERY_REQUIRED") || d.State.Call("original").Status != "inflight" {
				t.Fatal(e)
			}
			if _, e := os.Stat(filepath.Join(s.Workspace, "calls.log")); !os.IsNotExist(e) {
				t.Fatal("guarded tool was dispatched", e)
			}
		})
	}
}

func TestRecoveryBuiltinSemanticsAreTrusted(t *testing.T) {
	for name, trusted := range map[string]bool{
		"read_file": true, "stop_command": true, "history_search": true,
		"history_read": true, "session_files": true, "write_file": false, "exec_command": false,
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := NewStore(t.TempDir(), "")
			d, e := OpenTask(s, "trusted", false)
			if e != nil {
				t.Fatal(e)
			}
			defer d.Close()
			d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", Calls: []taskstate.Call{{ID: "c", Tool: "builtin__" + name, Arguments: json.RawMessage(`{}`), Status: "inflight"}}}
			r := &Runner{Store: s, checkpoint: d}
			calls := 0
			model := recoveryPlanClient(t, []string{`{"action":"ask","reason":"无核对证据"}`}, func(recovery.Input) { calls++ })
			e = (&Agent{Client: model, Runner: r}).recoverCalls(context.Background(), d, map[string]Binding{"builtin__" + name: {PluginID: builtinID, Tool: Tool{Name: name}}})
			if trusted && (e != nil || calls != 0 || d.State.Call("c").Status != "pending") {
				t.Fatal(e, calls, d.State)
			}
			if !trusted && (e == nil || calls != 1 || d.State.Call("c").Status != "inflight") {
				t.Fatal(e, calls, d.State)
			}
		})
	}
}

func TestLiveRecoveryMCPQueries(t *testing.T) {
	if os.Getenv("HARNESS_RECOVERY_LIVE") != "1" {
		t.Skip("opt-in synthetic live recovery model")
	}
	cfg, e := modelconfig.Load()
	if e != nil {
		t.Fatal(e)
	}
	s := recoveryMCPFixture(t, "succeeded")
	d, r, bindings := recoveryMCPTask(t, s)
	r.Reviewer = ReviewerFromEnv()
	if r.Reviewer == nil {
		t.Fatal("missing live reviewer")
	}
	model := &ModelClient{Key: cfg.Key, BaseURL: cfg.BaseURL, Model: cfg.Model}
	if e := (&Agent{Client: model, Runner: r}).recoverCalls(context.Background(), d, bindings); e != nil {
		t.Fatal(e)
	}
	c := d.State.Call("original")
	if c.Status != "done" || c.Result.Source != "recovery_model" || !c.Result.OK {
		t.Fatal(c)
	}
	log, _ := os.ReadFile(filepath.Join(s.Workspace, "calls.log"))
	if !strings.Contains(string(log), "ledger_get") || !strings.Contains(string(log), "ticket_view") || strings.Contains(string(log), "job_start") {
		t.Fatal("live model did not inspect the existing operation", string(log))
	}
	t.Log("Live model discovered the service query chain, passed live approval, and recovered from real MCP evidence without replay")
}

func TestSandboxActualMCPRecoveryQueries(t *testing.T) {
	_, host, target := realSandbox(t)
	fixture := recoveryMCPFixture(t, "succeeded")
	if _, e := host.Store.Install(fixture.PluginDir("jobs")); e != nil {
		t.Fatal(e)
	}
	if e := host.Store.Enable("jobs", true); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(target, "status"), []byte("succeeded"), 0600); e != nil {
		t.Fatal(e)
	}
	d, r, bindings := recoveryMCPTask(t, host.Store)
	r.checkpoint = nil
	v := r.Call(context.Background(), bindings["jobs__job_start"], map[string]any{"reference": "operation-7"}, "lost")
	r.checkpoint = d
	if !v.OK {
		t.Fatal(v)
	}
	model := recoveryPlanClient(t, []string{lookupPlan, statusPlan, `{"action":"use_result","reason":"容器内查询已确认终态","outcome":"succeeded","evidence_ids":["e1","e2"],"correlation":"operation-7对应ticket-7且状态记录包含同一reference"}`}, nil)
	if e := (&Agent{Client: model, Runner: r}).recoverCalls(context.Background(), d, bindings); e != nil {
		t.Fatal(e)
	}
	effects, _ := os.ReadFile(filepath.Join(target, "effects"))
	log, _ := os.ReadFile(filepath.Join(target, "calls.log"))
	if string(effects) != "x" || strings.Count(string(log), "ledger_get") != 1 || strings.Count(string(log), "ticket_view") != 1 || !d.State.Call("original").Result.OK {
		t.Fatal("container recovery did not inspect once without replay", string(effects), string(log))
	}
	if _, e := os.Stat(filepath.Join(host.Store.Workspace, "calls.log")); !os.IsNotExist(e) {
		t.Fatal("inspection ran in the control workspace", e)
	}
}
