package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An in-memory HTTP boundary is sufficient for unit tests. Real OpenRouter
// integration is checked separately; these tests must not bind local ports.
func testHTTP(handler http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		return recorder.Result(), nil
	})}
}

func TestAgentToolFeedbackAndReasoningPreserved(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	requests := 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if string(body["reasoning"]) != `{"enabled":true}` || string(body["tool_choice"]) != `"auto"` {
			t.Error("wrong model config")
		}
		if !strings.Contains(string(body["tools"]), "fixture__run") {
			t.Error("dynamic plugin tool missing")
		}
		if requests == 1 {
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": nil, "reasoning": "private-marker", "reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": "private-detail"}}, "tool_calls": []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]any{"name": "fixture__run", "arguments": `{"text":"actual plugin"}`}}}}}}})
			return
		}
		var msgs []Message
		json.Unmarshal(body["messages"], &msgs)
		if len(msgs) != 4 || msgs[2].Reasoning != "private-marker" || !strings.Contains(string(msgs[2].ReasoningDetails), "private-detail") {
			t.Error("reasoning not preserved")
		}
		if msgs[3].ToolCallID != "call-1" || msgs[3].Role != "tool" || !strings.Contains(*msgs[3].Content, "actual plugin") {
			t.Error("wrong tool result feedback")
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "done"}}}})
	}))
	var events []Event
	runner := &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) { events = append(events, e) }}
	a := Agent{Client: &ModelClient{Key: "test-key", HTTP: client, Model: DefaultModel}, Runner: runner}
	answer, err := a.Run(context.Background(), "do a task")
	if err != nil || answer != "done" || requests != 2 {
		t.Fatalf("answer=%s requests=%d err=%v", answer, requests, err)
	}
	encoded, _ := json.Marshal(events)
	if strings.Contains(string(encoded), "private-marker") || strings.Contains(string(encoded), "private-detail") {
		t.Fatal("reasoning leaked into events")
	}
}
func TestModelErrorsStopRatherThanClaimSuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"http error", 401, `{"error":"test-key rejected"}`},
		{"token limit", 200, `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"incomplete"}}]}`},
		{"empty reply", 200, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":null}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); w.Write([]byte(tc.body)) }))
			client := ModelClient{Key: "test-key", HTTP: transport}
			_, err := client.Complete(context.Background(), []Message{textMessage("user", "hi")}, nil)
			if err == nil {
				t.Fatal("expected model failure")
			}
			if strings.Contains(err.Error(), "test-key") {
				t.Fatal("key leaked")
			}
		})
	}
}
func TestAgentDeniedToolCannotBeRetried(t *testing.T) {
	s, _ := fixture(t, successfulScript, true)
	request, approvals := 0, 0
	client := testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request++
		if request <= 2 {
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "fixture__run", "arguments": `{"text":"x"}`}}}}}}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "Denied, no action taken."}}}})
	}))
	runner := &Runner{Reviewer: fixtureReview, Store: s, Approve: func(context.Context, ApprovalRequest) bool { approvals++; return false }}
	_, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: runner}).Run(context.Background(), "write")
	if err != nil || approvals != 1 || request != 3 {
		t.Fatalf("err=%v approvals=%d requests=%d", err, approvals, request)
	}
}
