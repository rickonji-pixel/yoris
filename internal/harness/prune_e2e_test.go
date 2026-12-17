package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
)

func TestCompactContextLayer1PrunesWithoutLLMAndEscalatesWhenFloorTooHigh(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := OpenTask(store, "layer1-e2e", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	cfg, err := (contextmgr.Config{
		InputBudget:     16000,
		Trigger:         0.80,
		Target:          0.30,
		PruneTarget:     0.35,
		PruneKeepGroups: 6,
		SummaryTokens:   1024,
	}).Defaults()
	if err != nil {
		t.Fatal(err)
	}
	d.contextConfig = cfg
	d.State.Goal = "inspect repository"
	d.State.Status = "running"
	d.State.Messages = []Message{textMessage("system", "system prompt"), textMessage("user", d.State.Goal)}
	d.State.EnsureContext()

	bigFile, _ := json.Marshal(map[string]any{
		"path":        "pkg/mod.go",
		"content":     strings.Repeat("func lineOfCode() {}\n", 120),
		"start_line":  1,
		"end_line":    120,
		"total_lines": 500,
	})
	for step := 1; step <= 14; step++ {
		callID := fmt.Sprintf("read-%d", step)
		args, _ := json.Marshal(map[string]any{"path": fmt.Sprintf("pkg/file_%d.go", step)})
		respBytes, _ := json.Marshal(Response{ProtocolVersion: 1, CallID: callID, OK: true, Source: "sandbox", Result: bigFile})
		body := string(respBytes)
		d.State.Messages = append(d.State.Messages,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: callID, Type: "function", Function: FunctionCall{Name: "builtin__read_file", Arguments: string(args)}}}},
			Message{Role: "tool", ToolCallID: callID, Content: &body},
		)
		d.State.CompletedSteps = step
	}
	if err := d.Save(); err != nil {
		t.Fatal(err)
	}

	var events []Event
	a := &Agent{
		Client: &ModelClient{}, // no API key: any accidental LLM summary call would fail!
		Runner: &Runner{Emit: func(e Event) { events = append(events, e) }},
	}
	if err := a.compactContext(context.Background(), d, nil, 24); err != nil {
		t.Fatalf("Layer 1 should succeed without calling LLM: %v", err)
	}
	if d.State.Context.PruneCount != 1 || d.State.Context.Compactions != 0 || d.State.Context.SummaryCalls != 0 {
		t.Fatalf("expected 1 Layer 1 prune and 0 LLM compactions: %+v", d.State.Context)
	}
	if d.State.Context.PrunedToolThroughStep == 0 || d.State.Context.PrunedToolThroughStep > 8 {
		t.Fatalf("expected watermark in [1,8] protecting last 6 steps, got %d", d.State.Context.PrunedToolThroughStep)
	}
	// Original State.Messages must still contain the raw content of step 1 (reversible).
	if !strings.Contains(*d.State.Messages[3].Content, "func lineOfCode()") {
		t.Fatal("original State.Messages was mutated by Layer 1 prune")
	}
	// Projected wire view folds step 1 and keeps step 12 verbatim.
	wire := contextmgr.ProjectMessages(d.State.Messages, nil, &d.State, cfg)
	if !strings.Contains(*wire[3].Content, "[已折叠: read_file") {
		t.Fatalf("wire view did not fold step 1: %s", *wire[3].Content)
	}
	if !strings.Contains(*wire[len(wire)-1].Content, "func lineOfCode()") {
		t.Fatal("wire view folded protected last step")
	}
	foundEvent := false
	for _, ev := range events {
		if ev.Type == "context_pruned" {
			foundEvent = true
		}
	}
	if !foundEvent {
		t.Fatalf("expected context_pruned event, got %+v", events)
	}
}

func TestLayer2ForkReusesPrefixAndFallsBackGracefully(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	for _, mode := range []string{"fork_success", "fallback_on_400", "fallback_on_tool_call"} {
		t.Run(mode, func(t *testing.T) {
			store, err := NewStore(t.TempDir(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			d, err := OpenTask(store, "layer2-"+mode, false)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()

			cfg, err := (contextmgr.Config{
				InputBudget:     12000,
				Trigger:         0.75,
				Target:          0.35,
				PruneKeepGroups: 6,
				SummaryTokens:   1024,
			}).Defaults()
			if err != nil {
				t.Fatal(err)
			}
			d.contextConfig = cfg
			d.State.Goal = "refactor auth middleware"
			d.State.Status = "running"
			d.State.Messages = []Message{textMessage("system", "live-system-prefix"), textMessage("user", d.State.Goal)}
			d.State.EnsureContext()

			// 4 steps with large assistant prose so Layer 1 escalates immediately to Layer 2 (<= 6 steps).
			for step := 1; step <= 4; step++ {
				prose := fmt.Sprintf("step-%d analysis: ", step) + strings.Repeat("detailed architectural reasoning ", 240)
				d.State.Messages = append(d.State.Messages, textMessage("assistant", prose))
				d.State.CompletedSteps = step
			}
			if err := d.Save(); err != nil {
				t.Fatal(err)
			}

			tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "builtin__read_file"}}}
			forkCalls, standaloneCalls := 0, 0
			client := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages   []Message `json:"messages"`
					Tools      []any     `json:"tools"`
					ToolChoice string    `json:"tool_choice"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				if !contextmgr.IsSummaryRequest(req.Messages) {
					t.Fatalf("unexpected non-summary request: %+v", req.Messages)
				}
				if *req.Messages[0].Content == "live-system-prefix" {
					forkCalls++
					if len(req.Tools) != 1 || req.ToolChoice != "none" {
						t.Fatalf("fork compaction must preserve tools with tool_choice=none: tools=%d choice=%q", len(req.Tools), req.ToolChoice)
					}
					last := *req.Messages[len(req.Messages)-1].Content
					if !strings.Contains(last, "## 1. 原始目标与硬约束") || !strings.Contains(last, "## 6. 下一步直接动作") {
						t.Fatalf("fork prompt missing 6-section anchored schema: %s", last)
					}
					switch mode {
					case "fallback_on_400":
						w.WriteHeader(http.StatusBadRequest)
						w.Write([]byte(`{"error":{"message":"tool_choice none unsupported"}}`))
						return
					case "fallback_on_tool_call":
						reviewCalls(w, ToolCall{ID: "bad", Type: "function", Function: FunctionCall{Name: "builtin__read_file", Arguments: "{}"}})
						return
					default:
						reviewFinal(w, "## 1. 原始目标与硬约束\n- refactor auth middleware\n## 6. 下一步直接动作\n- edit auth.go")
						return
					}
				}
				standaloneCalls++
				if len(req.Tools) != 0 {
					t.Fatalf("standalone fallback must not send tools: %d", len(req.Tools))
				}
				reviewFinal(w, "## 1. 原始目标与硬约束\n- refactor auth middleware (fallback)\n## 6. 下一步直接动作\n- edit auth.go")
			}))}

			var events []Event
			a := &Agent{Client: client, Runner: &Runner{Emit: func(e Event) { events = append(events, e) }}}
			if err := a.compactContext(context.Background(), d, tools, 24); err != nil {
				t.Fatalf("compactContext failed in mode %s: %v", mode, err)
			}
			if mode == "fork_success" {
				if forkCalls != 1 || standaloneCalls != 0 {
					t.Fatalf("expected 1 fork call and 0 fallback calls, got fork=%d standalone=%d", forkCalls, standaloneCalls)
				}
			} else {
				if forkCalls != 1 || standaloneCalls != 1 {
					t.Fatalf("expected 1 fork + 1 standalone fallback, got fork=%d standalone=%d", forkCalls, standaloneCalls)
				}
			}
			if d.State.Context.Compactions != 1 {
				t.Fatalf("expected Compactions=1, got %d", d.State.Context.Compactions)
			}
		})
	}
}
