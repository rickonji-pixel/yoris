package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/approval"
)

func TestBuiltinAutomaticRouteAndHardChecks(t *testing.T) {
	store, _ := NewStore(t.TempDir(), "")
	var events []Event
	runner := &Runner{Store: store,
		Reviewer: func(context.Context, ReviewInput) Decision { t.Fatal("auto called model"); return Decision{} },
		Approve:  func(context.Context, ApprovalRequest) bool { t.Fatal("auto called human"); return false },
		Emit:     func(e Event) { events = append(events, e) },
	}
	defer runner.Close()
	tools, err := runner.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, ok := tools["builtin__current_time"]
	if !ok {
		t.Fatal("builtin missing from model tools")
	}
	result := runner.Call(context.Background(), b, map[string]any{}, "time")
	if !result.OK || !strings.Contains(string(result.Result), "utc_time") {
		t.Fatal(result)
	}
	if len(events) != 3 || events[1].Type != "approval_decision" || events[1].Decision.Source != "program" {
		t.Fatal(events)
	}
	requireCode(t, runner.Call(context.Background(), b, map[string]any{"command": "rm"}, "invalid"), "INVALID_ARGUMENTS")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	requireCode(t, runner.Call(ctx, b, map[string]any{}, "cancel"), "CANCELLED")
	runner.denied = map[string]bool{approval.InvocationKey("builtin__current_time", map[string]any{}): true}
	requireCode(t, runner.Call(context.Background(), b, map[string]any{}, "denied"), "USER_DENIED")
}

func TestBuiltinReviewDefaultAndFrozenArguments(t *testing.T) {
	for _, mode := range []ApprovalMode{ApprovalReview, ApprovalAuto} {
		store, _ := NewStore(t.TempDir(), "")
		reviews, humans, executions := 0, 0, 0
		runner := &Runner{Store: store, builtins: map[string]builtinTool{
			"probe": {Tool: Tool{Name: "probe", Effect: EffectWrite, InputSchema: ToolSchema(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`)}, Approval: mode,
				Execute: func(_ context.Context, in Invocation) Response {
					executions++
					if in.Arguments["text"] != "original" {
						t.Error("mutated execution", in.Arguments)
					}
					return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Source: "builtin"}
				},
			},
		}}
		runner.Reviewer = func(_ context.Context, in ReviewInput) Decision {
			reviews++
			in.Arguments["text"] = "model mutation"
			return Decision{Action: Ask, Source: "model", Reason: "请确认"}
		}
		runner.Approve = func(_ context.Context, in ApprovalRequest) bool {
			humans++
			in.Arguments["text"] = "human mutation"
			return true
		}
		// Caller-supplied metadata cannot replace the registered tool's schema or policy.
		b := Binding{PluginID: builtinID, Tool: Tool{Name: "probe", Effect: EffectRead}}
		result := runner.Call(context.Background(), b, map[string]any{"text": "original"}, "probe")
		want := 1
		if mode == ApprovalAuto {
			want = 0
		}
		if !result.OK || executions != 1 || reviews != want || humans != want {
			t.Fatal(result, executions, reviews, humans)
		}
	}
}

func TestMCPReviewRoutingIncludingDestructive(t *testing.T) {
	for _, tc := range []struct {
		name       string
		effect     Effect
		action     Action
		human      bool
		want       string
		humanCalls int
	}{
		{"readonly_still_reviewed", EffectRead, Allow, false, "", 0},
		{"write_still_reviewed", EffectWrite, Allow, false, "", 0},
		{"destructive_model_allow", EffectDestructive, Allow, false, "", 0},
		{"destructive_model_deny", EffectDestructive, Deny, true, "REVIEW_DENIED", 0},
		{"destructive_model_ask_yes", EffectDestructive, Ask, true, "", 1},
		{"destructive_model_ask_no", EffectDestructive, Ask, false, "USER_DENIED", 1},
		{"invalid_model_result", EffectRead, Action("broken"), false, "USER_DENIED", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := successfulScript
			if tc.want != "" {
				script = "raise Exception('must not run')"
			}
			store, b := fixture(t, script, false)
			setFixtureEffect(t, store, tc.effect)
			reviews, humans := 0, 0
			runner := &Runner{Store: store, Goal: "清理用户指定的测试文件", Reviewer: func(_ context.Context, in ReviewInput) Decision {
				reviews++
				if in.Effect != tc.effect || in.Goal == "" {
					t.Error(in)
				}
				return Decision{Action: tc.action, Source: "model", Reason: "test decision"}
			}, Approve: func(context.Context, ApprovalRequest) bool { humans++; return tc.human }}
			// MCP identity/approval cannot be changed by a forged model-side snapshot.
			b.Tool.Effect = EffectRead
			result := runner.Call(context.Background(), b, map[string]any{"text": "original"}, "routed")
			if tc.want == "" {
				if !result.OK {
					t.Fatal(result)
				}
			} else {
				requireCode(t, result, tc.want)
				if result.EffectsUnknown {
					t.Fatal("dispatched rejected call")
				}
			}
			if reviews != 1 || humans != tc.humanCalls {
				t.Fatal(reviews, humans)
			}
		})
	}
}

func TestMCPMayNotRegisterBuiltinNamespace(t *testing.T) {
	store, _ := fixture(t, successfulScript, false)
	p, err := store.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	p.Manifest.ID = builtinID
	data, _ := json.Marshal(p.Manifest)
	path := filepath.Join(store.PluginDir("fixture"), "plugin.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Install(store.PluginDir("fixture")); err == nil {
		t.Fatal("MCP spoofed builtin namespace")
	}
}
