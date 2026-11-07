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
)

func reviewCalls(w http.ResponseWriter, calls ...ToolCall) {
	json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
		"finish_reason": "tool_calls", "message": Message{Role: "assistant", ToolCalls: calls},
	}}})
}
func reviewCall(id, arguments string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: "fixture__run", Arguments: arguments}}
}
func reviewFinal(w http.ResponseWriter, text string) {
	json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
		"finish_reason": "stop", "message": textMessage("assistant", text),
	}}})
}
func resultEvents(events []Event) map[string][]Response {
	out := map[string][]Response{}
	for _, e := range events {
		if (e.Type == "tool_result" || e.Type == "tool_rejected") && e.Response != nil {
			out[e.Response.CallID] = append(out[e.Response.CallID], *e.Response)
		}
	}
	return out
}

func TestReviewDeniedHasExactlyOneResult(t *testing.T) {
	s, _ := fixture(t, successfulScript, true)
	requests, approvals := 0, 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			reviewCalls(w, reviewCall("denied-1", `{"text":"x"}`))
			return
		}
		reviewFinal(w, "Denied, nothing saved.")
	}))
	var events []Event
	runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(context.Context, ApprovalRequest) bool { approvals++; return false }, Emit: func(e Event) { events = append(events, e) }}
	_, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: runner}).Run(context.Background(), "write")
	if err != nil || requests != 2 || approvals != 1 {
		t.Fatalf("err=%v requests=%d approvals=%d", err, requests, approvals)
	}
	results := resultEvents(events)["denied-1"]
	if len(results) != 1 {
		t.Fatalf("denial logged %d times instead of once", len(results))
	}
	requireCode(t, results[0], "USER_DENIED")
}

func TestReviewBudgetAcrossBatchStopsWithoutNextModelRequest(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			reviewCalls(w, reviewCall("allowed-1", `{"text":"first"}`), reviewCall("excess-2", `{"text":"second"}`))
			return
		}
		t.Error("budget was exceeded but another model request was sent")
		reviewFinal(w, "incorrect success")
	}))
	var events []Event
	runner := &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) { events = append(events, e) }}
	answer, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: runner, MaxCalls: 1}).Run(context.Background(), "task")
	if err == nil || !strings.Contains(err.Error(), "CALL_BUDGET") || answer != "" || requests != 1 {
		t.Fatalf("answer=%q err=%v requests=%d", answer, err, requests)
	}
	results := resultEvents(events)
	if len(results["allowed-1"]) != 1 || !results["allowed-1"][0].OK || len(results["excess-2"]) != 1 {
		t.Fatalf("missing/duplicate call results: %+v", results)
	}
	requireCode(t, results["excess-2"][0], "CALL_BUDGET")
	starts := 0
	aborted := 0
	for _, e := range events {
		if e.Type == "tool_start" {
			starts++
		}
		if e.Type == "aborted" {
			aborted++
		}
		if e.Type == "final" {
			t.Fatal("success final emitted after excess call")
		}
	}
	if starts != 1 || aborted != 1 {
		t.Fatalf("starts=%d aborted=%d", starts, aborted)
	}
}

func TestReviewExactlyUsedBudgetCanFinish(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			reviewCalls(w, reviewCall("one", `{"text":"x"}`))
			return
		}
		reviewFinal(w, "done")
	}))
	answer, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Reviewer: fixtureReview, Store: s}, MaxCalls: 1}).Run(context.Background(), "task")
	if err != nil || answer != "done" || requests != 2 {
		t.Fatalf("answer=%q err=%v requests=%d", answer, err, requests)
	}
}

func TestReviewApprovalShowsEffectiveRootAndRedactsUnknownConfig(t *testing.T) {
	s, b := fixture(t, `print(json.dumps({'protocol_version':1,'call_id':r['call_id'],'ok':True,'result':{'root':r['config']['root']}}))`, true)
	p, err := s.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	p.Manifest.ConfigSchema.Properties["token"] = Property{Type: "string"}
	manifest, _ := json.Marshal(p.Manifest)
	if err = os.WriteFile(filepath.Join(s.PluginDir("fixture"), "plugin.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.Configure("fixture", "token", "fake-private-marker"); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{"reports-a", filepath.Join(s.Workspace, "reports-b")} {
		if err = s.Configure("fixture", "root", root); err != nil {
			t.Fatal(err)
		}
		var approval *ApprovalContext
		runner := &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) {
			if e.Type == "approval_required" {
				approval = e.Approval
			}
		}, Approve: func(context.Context, ApprovalRequest) bool { return true }}
		resp := runner.Call(context.Background(), b, map[string]any{"text": "x"}, "context")
		if !resp.OK || approval == nil {
			t.Fatalf("resp=%+v approval=%+v", resp, approval)
		}
		if approval.PluginID != "fixture" || approval.Version != "1" || approval.Workspace != s.Workspace || approval.Config["root"] != root || approval.Config["token"] != "[REDACTED]" {
			t.Fatalf("bad approval context: %+v", approval)
		}
		encoded, _ := json.Marshal(approval)
		if strings.Contains(string(encoded), "fake-private-marker") {
			t.Fatal("private config exposed in approval")
		}
		var result map[string]any
		json.Unmarshal(resp.Result, &result)
		if result["root"] != root {
			t.Fatal("executed root differs from displayed root")
		}
	}
}

func TestReviewApprovalChangesPreventProcessStart(t *testing.T) {
	for _, change := range []string{"disabled", "config", "manifest", "cancelled"} {
		t.Run(change, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "executed")
			script := fmt.Sprintf("open(%q,'w').write('executed')\n", marker) + successfulScript
			s, b := fixture(t, script, true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(context.Context, ApprovalRequest) bool {
				switch change {
				case "disabled":
					if err := s.Enable("fixture", false); err != nil {
						t.Fatal(err)
					}
				case "config":
					if err := s.Configure("fixture", "root", "changed"); err != nil {
						t.Fatal(err)
					}
				case "manifest":
					p, err := s.Get("fixture")
					if err != nil {
						t.Fatal(err)
					}
					p.Manifest.Description = "Changed after displayed approval"
					data, _ := json.Marshal(p.Manifest)
					if err = os.WriteFile(filepath.Join(s.PluginDir("fixture"), "plugin.json"), data, 0600); err != nil {
						t.Fatal(err)
					}
				case "cancelled":
					cancel()
				}
				return true
			}}
			resp := runner.Call(ctx, b, map[string]any{"text": "x"}, "changed")
			code := "PLUGIN_CHANGED"
			if change == "disabled" {
				code = "PLUGIN_DISABLED"
			}
			if change == "cancelled" {
				code = "CANCELLED"
			}
			requireCode(t, resp, code)
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("plugin ran after approval snapshot became invalid")
			}
		})
	}
}
