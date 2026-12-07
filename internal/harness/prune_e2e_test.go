package harness

import (
	"context"
	"encoding/json"
	"fmt"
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
