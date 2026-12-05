package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// Verifies main-loop inflight recovery:
//  1. Trusted built-in no_effect/idempotent inflight calls reset to pending and execute.
//  2. Side-effectful / external inflight calls close with EFFECTS_UNKNOWN, mark the tool
//     uncertain (preventing blind retry), and return directly to the main model loop so the
//     model can inspect external state via read-only tools or report to the user.
func TestMainLoopInflightRecovery(t *testing.T) {
	t.Run("builtin_no_effect_retries_automatically", func(t *testing.T) {
		t.Setenv("HARNESS_MYSQL_DSN", "")
		s, err := NewStore(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		d, err := OpenTask(s, "recover-read", false, "recover-read", "check time")
		if err != nil {
			t.Fatal(err)
		}
		call := ToolCall{ID: "c1", Type: "function", Function: FunctionCall{Name: "builtin__current_time", Arguments: "{}"}}
		d.State.Status = "running"
		d.State.Messages = []Message{
			textMessage("system", "system"),
			textMessage("user", "check time"),
			{Role: "assistant", ToolCalls: []ToolCall{call}},
		}
		d.State.CurrentStep = &taskstate.Step{
			Number:         1,
			Phase:          "tools",
			AssistantIndex: 2,
			Calls:          []taskstate.Call{{ID: "c1", Tool: "builtin__current_time", Arguments: json.RawMessage(`{}`), Status: "inflight", Attempts: 1}},
		}
		if err := d.Save(); err != nil {
			t.Fatal(err)
		}
		d.Close()

		var gotToolResult string
		client := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in struct{ Messages []Message }
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Fatal(err)
			}
			for _, m := range in.Messages {
				if m.Role == "tool" && m.ToolCallID == "c1" && m.Content != nil {
					gotToolResult = *m.Content
				}
			}
			reviewFinal(w, "time checked")
		}))}
		a := Agent{TaskID: "recover-read", Resume: true, Recover: true, Runner: &Runner{Store: s}, Client: client}
		out, err := a.Run(context.Background(), "")
		if err != nil || out != "time checked" || !strings.Contains(gotToolResult, `"ok":true`) {
			t.Fatalf("no_effect inflight recovery failed: out=%q tool=%q err=%v", out, gotToolResult, err)
		}
	})

	t.Run("side_effect_closes_as_effects_unknown_and_blocks_blind_retry", func(t *testing.T) {
		t.Setenv("HARNESS_MYSQL_DSN", "")
		s, err := NewStore(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		d, err := OpenTask(s, "recover-write", false, "recover-write", "issue refund")
		if err != nil {
			t.Fatal(err)
		}
		call := ToolCall{ID: "c1", Type: "function", Function: FunctionCall{Name: "builtin__refund", Arguments: "{}"}}
		d.State.Status = "running"
		d.State.Messages = []Message{
			textMessage("system", "system"),
			textMessage("user", "issue refund"),
			{Role: "assistant", ToolCalls: []ToolCall{call}},
		}
		d.State.CurrentStep = &taskstate.Step{
			Number:         1,
			Phase:          "tools",
			AssistantIndex: 2,
			Calls:          []taskstate.Call{{ID: "c1", Tool: "builtin__refund", Arguments: json.RawMessage(`{}`), Status: "inflight", Attempts: 1}},
		}
		if err := d.Save(); err != nil {
			t.Fatal(err)
		}
		d.Close()

		refundCalls, inspectCalls, turn := 0, 0, 0
		var sawEffectsUnknown, sawRetryUnsafe bool
		client := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in struct{ Messages []Message }
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Fatal(err)
			}
			for _, m := range in.Messages {
				if m.Role == "tool" && m.Content != nil {
					if strings.Contains(*m.Content, "EFFECTS_UNKNOWN") {
						sawEffectsUnknown = true
					}
					if strings.Contains(*m.Content, "RETRY_UNSAFE") {
						sawRetryUnsafe = true
					}
				}
			}
			turn++
			switch turn {
			case 1:
				// Model inspects external state via an ordinary read-only tool in the main loop,
				// AND also attempts a blind retry of the uncertain tool (which host must block).
				reviewCalls(w,
					ToolCall{ID: "inspect1", Type: "function", Function: FunctionCall{Name: "builtin__check_order", Arguments: "{}"}},
					ToolCall{ID: "retry1", Type: "function", Function: FunctionCall{Name: "builtin__refund", Arguments: "{}"}},
				)
			default:
				reviewFinal(w, "inspected order and avoided duplicate refund")
			}
		}))}
		runner := &Runner{Store: s, builtins: map[string]builtinTool{
			"refund": {
				Approval: ApprovalAuto,
				Tool:     Tool{Name: "refund", Effect: EffectWrite, InputSchema: ToolSchema(`{"type":"object","properties":{},"additionalProperties":false}`)},
				Execute: func(_ context.Context, in Invocation) Response {
					refundCalls++
					return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Result: json.RawMessage(`{"refunded":true}`), Source: "builtin"}
				},
			},
			"check_order": {
				Approval: ApprovalAuto,
				Tool:     Tool{Name: "check_order", Effect: EffectRead, ExecutionSemantics: "no_effect", InputSchema: ToolSchema(`{"type":"object","properties":{},"additionalProperties":false}`)},
				Execute: func(_ context.Context, in Invocation) Response {
					inspectCalls++
					return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Result: json.RawMessage(`{"status":"already_refunded"}`), Source: "builtin"}
				},
			},
		}}
		a := Agent{TaskID: "recover-write", Resume: true, Recover: true, Runner: runner, Client: client}
		out, err := a.Run(context.Background(), "")
		if err != nil || out != "inspected order and avoided duplicate refund" {
			t.Fatalf("main-loop recovery failed: out=%q err=%v", out, err)
		}
		if !sawEffectsUnknown || !sawRetryUnsafe || inspectCalls != 1 || refundCalls != 0 {
			t.Fatalf("expected EFFECTS_UNKNOWN=%v RETRY_UNSAFE=%v inspect=%d refund=%d", sawEffectsUnknown, sawRetryUnsafe, inspectCalls, refundCalls)
		}
	})
}

// Keep tool import check quiet if needed.
var _ = tool.Response{}
