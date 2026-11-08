package harness

import (
	"context"
	"strings"
	"testing"
)

func TestNoReviewerAsksAndModelDenialDoesNotExecute(t *testing.T) {
	for _, tc := range []struct {
		review ReviewFunc
		code   string
	}{
		{nil, "APPROVAL_REQUIRED"},
		{func(context.Context, ReviewInput) Decision {
			return Decision{Action: Deny, Source: "model", Reason: "out of scope"}
		}, "REVIEW_DENIED"},
		{func(context.Context, ReviewInput) Decision { return Decision{Action: "broken"} }, "APPROVAL_REQUIRED"},
	} {
		s, b := fixture(t, `raise Exception('tool must not execute')`, false)
		result := (&Runner{Store: s, Reviewer: tc.review}).Call(context.Background(), b, map[string]any{"text": "test"}, "review")
		requireCode(t, result, tc.code)
		if result.EffectsUnknown {
			t.Fatal("not dispatched")
		}
	}
}
func TestModelCannotChangeFrozenArguments(t *testing.T) {
	s, b := fixture(t, successfulScript, false)
	runner := &Runner{Store: s, Reviewer: func(_ context.Context, in ReviewInput) Decision {
		in.Arguments["text"] = "mutated"
		return Decision{Action: Allow, Source: "model", Reason: "ok"}
	}}
	r := runner.Call(context.Background(), b, map[string]any{"text": "original"}, "frozen")
	if !r.OK || !strings.Contains(string(r.Result), "original") || strings.Contains(string(r.Result), "mutated") {
		t.Fatal(r)
	}
}
