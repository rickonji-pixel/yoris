package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func streamFrame(delta any, finish any) string {
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
	return "data: " + string(b) + "\n\n"
}

func streamHTTP(body string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func TestStreamDisplaysTextBeforeCompletion(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	client := ModelClient{Key: "test", HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] != true {
			t.Error("stream request flag missing")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
	})}}
	seen := make(chan string, 2)
	type outcome struct {
		message Message
		err     error
	}
	finished := make(chan outcome, 1)
	go func() {
		m, err := client.CompleteStream(context.Background(), nil, nil, func(s string) { seen <- s })
		finished <- outcome{m, err}
	}()
	fmt.Fprint(writer, ": heartbeat\r\n\r\n"+streamFrame(map[string]any{"role": "assistant", "content": "你好"}, nil))
	select {
	case s := <-seen:
		if s != "你好" {
			t.Fatal(s)
		}
	case <-time.After(time.Second):
		t.Fatal("first text was buffered until completion")
	}
	select {
	case <-finished:
		t.Fatal("returned before stream completion")
	default:
	}
	fmt.Fprint(writer, streamFrame(map[string]any{"content": "世界"}, "stop"))
	// OpenRouter repeats finish_reason in its final usage frame; accept that and empty choices.
	fmt.Fprint(writer, streamFrame(map[string]any{"role": "assistant", "content": ""}, "stop")+"data: {\"choices\":[],\"usage\":{\"total_tokens\":10}}\n\ndata: [DONE]\n\n")
	select {
	case got := <-finished:
		if got.err != nil || got.message.Content == nil || *got.message.Content != "你好世界" {
			t.Fatalf("%+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("stream did not finish")
	}
}

func TestStreamToolFragmentsAndPrivateReasoningReachNextStep(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	requests := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		var request struct {
			Messages []Message `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&request)
		body := ""
		if requests == 1 {
			body = streamFrame(map[string]any{"role": "assistant", "content": "正在处理", "reasoning": "private-", "reasoning_content": "private-compatible-", "reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": "private-detail", "index": 0}}}, nil)
			body += streamFrame(map[string]any{"reasoning": "marker", "reasoning_content": "marker", "tool_calls": []any{map[string]any{"index": 0, "id": "call-1", "type": "function", "function": map[string]any{"name": "fixture__run", "arguments": "{\"text\":"}}}}, nil)
			body += streamFrame(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": "\"actual plugin\"}"}}}}, "tool_calls")
		} else {
			m := request.Messages
			if len(m) != 4 || m[2].Reasoning != "private-marker" || m[2].ReasoningContent != "private-compatible-marker" || !strings.Contains(string(m[2].ReasoningDetails), "private-detail") {
				t.Errorf("reasoning not preserved")
			}
			if len(m) != 4 || m[3].ToolCallID != "call-1" || m[3].Content == nil || !strings.Contains(*m[3].Content, "actual plugin") {
				t.Errorf("tool result not preserved")
			}
			body = streamFrame(map[string]any{"role": "assistant", "content": "完成"}, "stop")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body + "data: [DONE]\n\n"))}, nil
	})}
	var events []Event
	answer, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: client}, Runner: &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) { events = append(events, e) }}}).Run(context.Background(), "test")
	if err != nil || answer != "完成" || requests != 2 {
		t.Fatalf("%q %v requests=%d", answer, err, requests)
	}
	encoded, _ := json.Marshal(events)
	if strings.Contains(string(encoded), "private-") {
		t.Fatal("reasoning leaked to display events")
	}
	deltas, results := 0, 0
	for _, e := range events {
		if e.StepID < 1 {
			t.Fatal("missing step ID")
		}
		if e.Type == "assistant_delta" {
			deltas++
			if e.MessageID == "" {
				t.Fatal("missing message ID")
			}
		}
		if e.Type == "tool_result" {
			results++
		}
	}
	if deltas != 2 || results != 1 {
		t.Fatalf("deltas=%d results=%d", deltas, results)
	}
}

func TestBrokenStreamNeverExecutesTool(t *testing.T) {
	s, _ := fixture(t, successfulScript, false)
	body := streamFrame(map[string]any{"role": "assistant", "content": "准备操作", "tool_calls": []any{map[string]any{"index": 0, "id": "call", "type": "function", "function": map[string]any{"name": "fixture__run", "arguments": "{\"text\":\"x\"}"}}}}, "tool_calls")
	var events []Event
	_, err := (&Agent{Client: &ModelClient{Key: "test", HTTP: streamHTTP(body)}, Runner: &Runner{Reviewer: fixtureReview, Store: s, Emit: func(e Event) { events = append(events, e) }}}).Run(context.Background(), "test")
	if err == nil {
		t.Fatal("accepted stream without DONE")
	}
	incomplete := false
	for _, e := range events {
		if e.Type == "tool_start" || e.Type == "tool_result" || e.Type == "final" {
			t.Fatalf("unsafe event: %+v", e)
		}
		if e.Type == "assistant_incomplete" {
			incomplete = true
		}
	}
	if !incomplete {
		t.Fatal("partial message was not marked incomplete")
	}
}

func TestStreamCancellationClosesWaitingBody(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	started := make(chan struct{})
	client := ModelClient{Key: "test", HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
	})}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, err := client.Complete(ctx, nil, nil); finished <- err }()
	<-started
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not unblock stream read")
	}
}

func TestStreamProtocolFailuresAndMultilineData(t *testing.T) {
	start := streamFrame(map[string]any{"role": "assistant", "content": "partial"}, nil)
	for name, body := range map[string]string{
		"missing finish":   start + "data: [DONE]\n\n",
		"length":           start + streamFrame(map[string]any{}, "length") + "data: [DONE]\n\n",
		"malformed":        "data: not-json\n\n",
		"mid-stream error": start + "data: {\"error\":{\"message\":\"test-key failed\"}}\n\n",
		"oversize":         ":" + strings.Repeat("x", maxModelResponseBytes+1) + "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := ModelClient{Key: "test-key", HTTP: streamHTTP(body)}
			_, err := c.Complete(context.Background(), nil, nil)
			if err == nil || strings.Contains(err.Error(), "test-key") {
				t.Fatalf("%v", err)
			}
		})
	}
	body := "data: {\"choices\":[\n" + "data: {\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	m, err := readCompletionStream(strings.NewReader(body), nil)
	if err != nil || m.Content == nil || *m.Content != "ok" {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestTextBatchFlushesDuringModelPause(t *testing.T) {
	seen := make(chan string, 4)
	b := &textBatch{emit: func(s string) { seen <- s }}
	defer b.Close()
	b.Add("first")
	if got := <-seen; got != "first" {
		t.Fatal(got)
	}
	b.Add("second")
	select {
	case got := <-seen:
		if got != "second" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("buffered text waited for another model chunk")
	}
	b.Add("last")
	b.Close()
	if got := <-seen; got != "last" {
		t.Fatal(got)
	}
	b.Add("ignored")
	select {
	case got := <-seen:
		t.Fatalf("text after close: %q", got)
	default:
	}
}
