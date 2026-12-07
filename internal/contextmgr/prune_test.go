package contextmgr

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func makeToolResp(t *testing.T, r tool.Response) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func makeStepMessages(t *testing.T, step int, toolName string, args map[string]any, resp tool.Response) (taskstate.Message, taskstate.Message) {
	t.Helper()
	callID := fmt.Sprintf("call-%d", step)
	argBytes, _ := json.Marshal(args)
	resp.CallID = callID
	resp.ProtocolVersion = 1
	body := makeToolResp(t, resp)
	asst := taskstate.Message{
		Role: "assistant",
		ToolCalls: []taskstate.ToolCall{{
			ID:   callID,
			Type: "function",
			Function: taskstate.FunctionCall{
				Name:      toolName,
				Arguments: string(argBytes),
			},
		}},
	}
	toolMsg := taskstate.Message{Role: "tool", ToolCallID: callID, Content: &body}
	return asst, toolMsg
}

func TestLayer1PruneProtectsLastSixStepsAndMaintainsHeadroom(t *testing.T) {
	cfg, err := (Config{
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

	s := taskstate.State{
		ID:      "task-prune",
		Goal:    "inspect codebase and fix bug",
		Context: &taskstate.Context{SessionManaged: true, EstimateScale: 1},
	}
	s.Messages = []taskstate.Message{Text("system", "system prompt"), Text("user", s.Goal)}
	s.MessageSeqs = []int64{0, 1}
	nextSeq := int64(2)

	// Build 14 steps (each with ~2.4KB read_file output -> ~1000 tokens/step).
	// At 14 steps total > 80% of 16000 (12800 tokens), while protected last 6 steps stay ~40% <= 60% ceiling.
	bigFile, _ := json.Marshal(map[string]any{
		"path":        "internal/foo.go",
		"content":     strings.Repeat("line of source code here\n", 100),
		"start_line":  1,
		"end_line":    100,
		"total_lines": 400,
	})
	var groups []Group
	base := 1 // after system prompt
	for step := 1; step <= 14; step++ {
		start := len(s.Messages) - base
		if step == 1 {
			// Group 0 includes the initial user goal message at index 1 (start=0).
			start = 0
		}
		asst, tm := makeStepMessages(t, step, "builtin__read_file",
			map[string]any{"path": fmt.Sprintf("internal/file_%d.go", step)},
			tool.Response{OK: true, Source: "sandbox", Result: bigFile})
		s.Messages = append(s.Messages, asst, tm)
		s.MessageSeqs = append(s.MessageSeqs, nextSeq, nextSeq+1)
		nextSeq += 2
		groups = append(groups, Group{Start: start, End: len(s.Messages) - base})
	}

	// Snapshot raw messages to verify pure projection never mutates them.
	rawBefore, _ := json.Marshal(s.Messages)

	plan, err := PlanPrune(&s, groups, base, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan == nil {
		t.Fatalf("expected Layer 1 prune plan, got nil (before=%d)", Estimate(s.Messages, nil, 1))
	}
	if plan.GroupsFolded > len(groups)-6 {
		t.Fatalf("violated 6-step protection: folded %d of %d groups", plan.GroupsFolded, len(groups))
	}
	ceiling := int(float64(cfg.InputBudget) * (cfg.Trigger - cfg.PruneMinHeadroom))
	if plan.After > ceiling {
		t.Fatalf("prune accepted without required headroom: after=%d ceiling=%d", plan.After, ceiling)
	}

	s.Context.PrunedToolThroughSeq = plan.ThroughSeq
	wire := ProjectMessages(s.Messages, s.MessageSeqs, &s, cfg)

	// Verify raw messages untouched.
	rawAfter, _ := json.Marshal(s.Messages)
	if string(rawBefore) != string(rawAfter) {
		t.Fatal("ProjectMessages mutated original State.Messages")
	}

	// Verify last 6 steps are 100% verbatim untouched.
	for g := len(groups) - 6; g < len(groups); g++ {
		for idx := base + groups[g].Start; idx < base + groups[g].End; idx++ {
			if !reflect.DeepEqual(wire[idx], s.Messages[idx]) {
				t.Fatalf("protected recent group %d message %d was modified", g, idx)
			}
		}
	}

	// Verify folded earlier read_file turned into compact deterministic stub.
	firstToolIdx := base + groups[0].End - 1
	if !strings.Contains(*wire[firstToolIdx].Content, "[已折叠: read_file") {
		t.Fatalf("expected folded read_file stub, got: %s", *wire[firstToolIdx].Content)
	}

	// Byte-identical repeatability across restarts.
	wireAgain := ProjectMessages(s.Messages, s.MessageSeqs, &s, cfg)
	b1, _ := json.Marshal(wire)
	b2, _ := json.Marshal(wireAgain)
	if string(b1) != string(b2) {
		t.Fatal("ProjectMessages is not deterministic")
	}

	// Adding 1 new turn below 80% must NOT trigger another prune (KV-cache stability).
	asst13, tm13 := makeStepMessages(t, 13, "builtin__read_file",
		map[string]any{"path": "internal/file_13.go"},
		tool.Response{OK: true, Source: "sandbox", Result: bigFile})
	s.Messages = append(s.Messages, asst13, tm13)
	s.MessageSeqs = append(s.MessageSeqs, nextSeq, nextSeq+1)
	groups = append(groups, Group{Start: len(s.Messages) - 2 - base, End: len(s.Messages) - base})
	if nextPlan, err := PlanPrune(&s, groups, base, nil, cfg); err != nil || nextPlan != nil {
		t.Fatalf("unexpected thrash prune below 80%%: plan=%+v err=%v", nextPlan, err)
	}
}

func TestLayer1EscalatesWhenIrreducibleFloorExceedsCeilingOrTooFewSteps(t *testing.T) {
	cfg, err := (Config{
		InputBudget:     10000,
		Trigger:         0.80,
		Target:          0.30,
		PruneTarget:     0.35,
		PruneKeepGroups: 6,
		SummaryTokens:   1024,
	}).Defaults()
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Only 6 steps (cannot fold any group while protecting last 6 steps) -> escalate (nil).
	s := taskstate.State{
		ID:      "few-steps",
		Goal:    "goal",
		Context: &taskstate.Context{SessionManaged: true, EstimateScale: 1},
	}
	s.Messages = []taskstate.Message{Text("system", "sys"), Text("user", "goal")}
	s.MessageSeqs = []int64{0, 1}
	huge, _ := json.Marshal(map[string]any{"path": "big.go", "content": strings.Repeat("a", 5000)})
	var groups []Group
	seq := int64(2)
	for step := 1; step <= 6; step++ {
		start := len(s.Messages) - 1
		if step == 1 {
			start = 0
		}
		a, tm := makeStepMessages(t, step, "builtin__read_file", map[string]any{"path": "big.go"},
			tool.Response{OK: true, Source: "sandbox", Result: huge})
		s.Messages = append(s.Messages, a, tm)
		s.MessageSeqs = append(s.MessageSeqs, seq, seq+1)
		seq += 2
		groups = append(groups, Group{Start: start, End: len(s.Messages) - 1})
	}
	plan, err := PlanPrune(&s, groups, 1, nil, cfg)
	if err != nil || plan != nil {
		t.Fatalf("expected nil plan (escalate to Layer 2) with <= 6 steps, got %+v err=%v", plan, err)
	}

	// Case 2: 10 steps, but assistant prose alone exceeds 60% ceiling -> escalate (nil), no futile prune!
	s2 := taskstate.State{
		ID:      "high-floor",
		Goal:    "goal",
		Context: &taskstate.Context{SessionManaged: true, EstimateScale: 1},
	}
	s2.Messages = []taskstate.Message{Text("system", "sys"), Text("user", "goal")}
	s2.MessageSeqs = []int64{0, 1}
	var g2 []Group
	seq = 2
	smallTool, _ := json.Marshal(map[string]any{"path": "a.go", "content": strings.Repeat("x", 900)})
	for step := 1; step <= 10; step++ {
		start := len(s2.Messages) - 1
		if step == 1 {
			start = 0
		}
		a, tm := makeStepMessages(t, step, "builtin__read_file", map[string]any{"path": "a.go"},
			tool.Response{OK: true, Source: "sandbox", Result: smallTool})
		prose := strings.Repeat("long assistant reasoning prose ", 80) // ~2.5KB prose per step (irreducible)
		a.Content = &prose
		s2.Messages = append(s2.Messages, a, tm)
		s2.MessageSeqs = append(s2.MessageSeqs, seq, seq+1)
		seq += 2
		g2 = append(g2, Group{Start: start, End: len(s2.Messages) - 1})
	}
	plan2, err := PlanPrune(&s2, g2, 1, nil, cfg)
	if err != nil || plan2 != nil {
		t.Fatalf("expected nil plan (escalate to Layer 2) when irreducible floor > 60%%, got %+v err=%v", plan2, err)
	}
}

func TestFoldToolMessageRules(t *testing.T) {
	// 1. Hard never-fold: USER_DENIED, EFFECTS_UNKNOWN, request_permissions.
	denied := makeToolResp(t, tool.Response{
		OK:     false,
		Source: "host",
		Error:  &tool.ToolError{Code: "USER_DENIED", Message: strings.Repeat("denied ", 120)},
	})
	if got := foldToolMessage(taskstate.ToolCall{Function: taskstate.FunctionCall{Name: "builtin__edit_file"}}, denied, 5, 64); got != "" {
		t.Fatalf("USER_DENIED must never fold, got: %s", got)
	}

	unknown := makeToolResp(t, tool.Response{
		OK:             false,
		EffectsUnknown: true,
		Source:         "host",
		Error:          &tool.ToolError{Code: "EFFECTS_UNKNOWN", Message: strings.Repeat("uncertain ", 120)},
	})
	if got := foldToolMessage(taskstate.ToolCall{Function: taskstate.FunctionCall{Name: "pay__refund"}}, unknown, 6, 64); got != "" {
		t.Fatalf("EFFECTS_UNKNOWN must never fold, got: %s", got)
	}

	permRes, _ := json.Marshal(map[string]any{"permission_id": "perm-1", "extra": strings.Repeat("p", 900)})
	perm := makeToolResp(t, tool.Response{OK: true, Source: "executor", Result: permRes})
	if got := foldToolMessage(taskstate.ToolCall{Function: taskstate.FunctionCall{Name: "builtin__request_permissions"}}, perm, 7, 64); got != "" {
		t.Fatalf("request_permissions must never fold, got: %s", got)
	}

	// 2. Failed exec_command preserves last 15 lines error tail.
	var logLines []string
	for i := 1; i <= 40; i++ {
		logLines = append(logLines, fmt.Sprintf("step log line %d", i))
	}
	logLines = append(logLines, "FAIL: TestCriticalAuth expected 200 got 500")
	failRes, _ := json.Marshal(map[string]any{"exit_code": 1, "output": strings.Join(logLines, "\n")})
	failRaw := makeToolResp(t, tool.Response{OK: true, Source: "sandbox", Result: failRes})
	gotFail := foldToolMessage(taskstate.ToolCall{Function: taskstate.FunctionCall{Name: "builtin__exec_command", Arguments: `{"command":"go test ./..."}`}}, failRaw, 8, 64)
	if !strings.Contains(gotFail, "FAIL: TestCriticalAuth expected 200 got 500") || !strings.Contains(gotFail, "exit=1") {
		t.Fatalf("failed exec_command lost trailing error: %s", gotFail)
	}
	if strings.Contains(gotFail, "step log line 1\n") {
		t.Fatalf("failed exec_command did not trim early noise: %s", gotFail)
	}

	// 3. Successful exec_command collapses to 1-line stub.
	okRes, _ := json.Marshal(map[string]any{"exit_code": 0, "output": strings.Repeat("PASS ok\n", 200)})
	okRaw := makeToolResp(t, tool.Response{OK: true, Source: "sandbox", Result: okRes})
	gotOK := foldToolMessage(taskstate.ToolCall{Function: taskstate.FunctionCall{Name: "builtin__exec_command", Arguments: `{"command":"go test ./..."}`}}, okRaw, 9, 64)
	if !strings.Contains(gotOK, "exit=0") || len(gotOK) > 200 {
		t.Fatalf("successful exec_command not compact: %s", gotOK)
	}
}
