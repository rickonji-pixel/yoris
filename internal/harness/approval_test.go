package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/approval"
)

// 只修改临时测试安装副本，不修改真实插件配置。
func setFixtureEffect(t *testing.T, s *Store, effect Effect) {
	t.Helper()
	p, err := s.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	p.Manifest.Tools[0].Effect = effect
	data, err := json.Marshal(p.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(s.PluginDir("fixture"), "plugin.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReadAndWriteExecuteWithoutApprover(t *testing.T) {
	for _, effect := range []Effect{EffectRead, EffectWrite} {
		s, b := fixture(t, successfulScript, false)
		setFixtureEffect(t, s, effect)
		runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(context.Context, ApprovalRequest) bool { t.Fatal("unexpected approval"); return false }}
		if r := runner.Call(context.Background(), b, map[string]any{"text": "auto"}, "auto"); !r.OK {
			t.Fatal(r)
		}
	}
}

func TestToolEffectLegacyCompatibilityAndFailClosedDefault(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want Effect
	}{
		{`{"name":"read","requires_confirmation":false}`, EffectRead},
		{`{"name":"save","requires_confirmation":true}`, EffectUnknown},
		{`{"name":"unknown"}`, EffectUnknown},
		{`{"name":"save","effect":"write"}`, EffectWrite},
		{`{"name":"delete","effect":"destructive"}`, EffectDestructive},
	} {
		var tool Tool
		if err := DecodeStrict([]byte(tc.raw), &tool); err != nil || tool.Effect != tc.want {
			t.Fatal(tool, err)
		}
		data, _ := json.Marshal(tool)
		if strings.Contains(string(data), "requires_confirmation") {
			t.Fatal("legacy field retained")
		}
	}
	for _, raw := range []string{`{"effect":"write","requires_confirmation":false}`, `{"effect":null,"requires_confirmation":false}`, `{"effect":"read","requires_confirmation":null}`, `{"effect":"anything"}`, `{"effect":"read","typo":true}`} {
		var tool Tool
		if DecodeStrict([]byte(raw), &tool) == nil {
			t.Fatal("accepted ambiguous/invalid tool", raw)
		}
	}
}

func TestArgumentIdentityPreservesTypesButIgnoresJSONFormatting(t *testing.T) {
	var a, b, c map[string]any
	DecodeStrict([]byte(`{"n":1,"text":"x"}`), &a)
	DecodeStrict([]byte(`{ "text" : "x", "n":1.0 }`), &b)
	DecodeStrict([]byte(`{"n":"1","text":"x"}`), &c)
	if approval.InvocationKey("p__t", a) != approval.InvocationKey("p__t", b) {
		t.Fatal("format changed identity")
	}
	if approval.InvocationKey("p__t", a) == approval.InvocationKey("p__t", c) {
		t.Fatal("different types share identity")
	}
}

func TestDeniedExactArgumentsButRevisedArgumentsCanBeApproved(t *testing.T) {
	s, _ := fixture(t, successfulScript, true)
	requests, approvals := 0, 0
	var events []Event
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1:
			reviewCalls(w, reviewCall("first", `{"text":"x"}`))
		case 2:
			reviewCalls(w, reviewCall("repeat", `{ "text" : "x" }`))
		case 3:
			reviewCalls(w, reviewCall("revised", `{"text":"y"}`))
		default:
			reviewFinal(w, "完成")
		}
	}))
	runner := &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) { events = append(events, e) }, Approve: func(ctx context.Context, req ApprovalRequest) bool {
		approvals++
		if req.Context == nil || req.Context.Workspace != s.Workspace || req.Reason == "" {
			t.Error("missing approval context")
		}
		return req.Arguments["text"] == "y"
	}}
	agent := &Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: runner}
	if _, err := agent.Run(context.Background(), "write"); err != nil {
		t.Fatal(err)
	}
	if approvals != 2 || requests != 4 {
		t.Fatal("wrong review count", approvals, requests)
	}
	results := resultEvents(events)
	requireCode(t, results["first"][0], "USER_DENIED")
	requireCode(t, results["repeat"][0], "USER_DENIED")
	if !results["revised"][0].OK {
		t.Fatal(results["revised"])
	}
	// 同一个 Runner 开始新 task 不沿用旧拒绝。
	requests = 0
	approvals = 0
	if _, err := agent.Run(context.Background(), "new task"); err != nil || approvals != 2 {
		t.Fatal(err, approvals)
	}
}

func TestUserDenialOutranksAutomaticAllow(t *testing.T) {
	s, b := fixture(t, successfulScript, true)
	runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(context.Context, ApprovalRequest) bool { return false }}
	args := map[string]any{"text": "x"}
	requireCode(t, runner.Call(context.Background(), b, args, "first"), "USER_DENIED")
	setFixtureEffect(t, s, EffectWrite)
	requireCode(t, runner.Call(context.Background(), b, args, "again"), "USER_DENIED")
	if r := runner.Call(context.Background(), b, map[string]any{"text": "changed"}, "changed"); !r.OK {
		t.Fatal(r)
	}
}

func TestAutomaticAllowDoesNotMakeWritesSafeToRetry(t *testing.T) {
	s, b := fixture(t, "print('broken stdout')", true)
	setFixtureEffect(t, s, EffectWrite)
	runner := &Runner{Reviewer: fixtureReview, Store: s}
	r := runner.Call(context.Background(), b, map[string]any{"text": "x"}, "auto")
	if !r.EffectsUnknown || !r.UnsafeToRetry {
		t.Fatalf("write failure lost retry protection: %+v", r)
	}
}

func TestApprovalCannotChangeFrozenInvocation(t *testing.T) {
	s, b := fixture(t, successfulScript, true)
	runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(ctx context.Context, req ApprovalRequest) bool { req.Arguments["text"] = "changed"; return true }}
	r := runner.Call(context.Background(), b, map[string]any{"text": "original"}, "frozen")
	if !r.OK || !strings.Contains(string(r.Result), "original") || strings.Contains(string(r.Result), "changed") {
		t.Fatalf("approval changed execution: %+v", r)
	}
}
