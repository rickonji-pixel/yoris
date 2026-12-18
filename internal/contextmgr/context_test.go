package contextmgr

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func historyState() taskstate.State {
	s := taskstate.State{Version: 3, Goal: "preserve goal", CompletedSteps: 4, Messages: []taskstate.Message{Text("system", "rules"), Text("user", "preserve goal")}}
	for _, id := range []string{"a", "b", "c", "d"} {
		s.Messages = append(s.Messages, taskstate.Message{Role: "assistant", ReasoningContent: "reason-" + id, ToolCalls: []taskstate.ToolCall{{ID: id, Type: "function", Function: taskstate.FunctionCall{Name: "read", Arguments: "{}"}}}}, taskstate.Message{Role: "tool", ToolCallID: id, Content: ptr(strings.Repeat("payload ", 1300))})
	}
	s.Memory.Register("cos://synthetic-bucket/precise.csv", "raw evidence", "a")
	s.Memory.Notes = "金额单位为元，尚未完成最后校验"
	return s
}
func ptr(s string) *string { return &s }

func TestPrepareChoosesFirstCutMeetingTarget(t *testing.T) {
	s := historyState()
	groups, err := Groups(s.Messages, s.RawStart())
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []float64{0.1, 0.45, 0.75} {
		cfg, err := (Config{InputBudget: 11000, Trigger: 0.85, Target: target, SummaryTokens: 160}).Defaults()
		if err != nil {
			t.Fatal(err)
		}
		want := len(groups) - 1
		for i := 0; i < len(groups)-1; i++ {
			messages := Build(&s, strings.Repeat("s", cfg.SummaryTokens*3), groups[i].End)
			if Estimate(messages, nil, 1) <= int(float64(cfg.InputBudget)*target) {
				want = i + 1
				break
			}
		}
		plan, err := Prepare(&s, nil, cfg)
		if err != nil || plan == nil || plan.RemovedSteps != want {
			t.Fatalf("target %.2f: want %d removed steps, got %+v, err %v", target, want, plan, err)
		}
	}
}

func BenchmarkSummarizeShortSteps(b *testing.B) {
	s := taskstate.State{Goal: "summarize"}
	p := Plan{}
	for i := 0; i < 1000; i++ {
		s.Messages = append(s.Messages, Text("assistant", "completed one step"))
		p.Groups = append(p.Groups, Group{Start: i, End: i + 1})
	}
	cfg, _ := (Config{}).Defaults()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := Summarize(context.Background(), &s, &p, cfg, func(context.Context, []taskstate.Message) (string, error) {
			return "summary", nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}

func TestSummarizeSingleShotAndRejectsOversize(t *testing.T) {
	s := historyState()
	groups, err := Groups(s.Messages, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Oversized single-shot request must fail cleanly instead of multi-chunk rolling.
	smallCfg, _ := (Config{InputBudget: 5000, SummaryTokens: 300}).Defaults()
	called := 0
	if _, err := Summarize(context.Background(), &s, &Plan{Groups: groups}, smallCfg, func(_ context.Context, _ []taskstate.Message) (string, error) {
		called++
		return "summary", nil
	}); err == nil || called != 0 {
		t.Fatalf("expected budget rejection without calling model, err=%v called=%d", err, called)
	}

	// Normal single-shot request sends all selected groups in order in one call.
	fitCfg, _ := (Config{InputBudget: 24000, SummaryTokens: 300}).Defaults()
	_, err = Summarize(context.Background(), &s, &Plan{Groups: groups[:2]}, fitCfg, func(_ context.Context, req []taskstate.Message) (string, error) {
		called++
		_, raw, found := strings.Cut(*req[1].Content, "以下为待整理的历史资料：\n")
		var msgs []taskstate.Message
		if !found || json.Unmarshal([]byte(raw), &msgs) != nil || len(msgs) != 4 {
			t.Fatalf("expected 2 closed tool groups (4 messages), got %d", len(msgs))
		}
		return "summary", nil
	})
	if err != nil || called != 1 {
		t.Fatalf("expected 1 single-shot summary call, err=%v called=%d", err, called)
	}
}
func TestCompactionPreservesMemoryGoalAndWholeGroups(t *testing.T) {
	s := historyState()
	c, _ := (Config{InputBudget: 15000, SummaryTokens: 500}).Defaults()
	p, err := Prepare(&s, nil, c)
	if err != nil || p == nil || p.RemovedSteps < 2 {
		t.Fatal(p, err)
	}
	summary, err := Summarize(context.Background(), &s, p, c, func(_ context.Context, messages []taskstate.Message) (string, error) {
		if Estimate(messages, nil, 1) > c.InputBudget {
			t.Fatal("oversized summarizer request")
		}
		return "已完成较早操作；故意省略所有文件地址。", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	next := Build(&s, summary, p.Cut)
	if *next[0].Content != "rules" || *next[1].Content != s.Goal || !strings.Contains(*next[2].Content, "precise.csv") || !strings.Contains(*next[2].Content, "金额单位") {
		t.Fatal("protected content lost", next)
	}
	groups, err := Groups(next, 4)
	if err != nil || len(groups) != s.CompletedSteps-p.RemovedSteps || next[4].ReasoningContent == "" {
		t.Fatal(groups, err)
	}
}
func TestIncompleteCallsAndOversizeGoalAreNotTruncated(t *testing.T) {
	s := historyState()
	s.CurrentStep = &taskstate.Step{Phase: "tools"}
	c, _ := (Config{InputBudget: 4096, SummaryTokens: 500}).Defaults()
	if _, err := Prepare(&s, nil, c); err == nil {
		t.Fatal("compacted unfinished tools")
	}
	if _, err := Groups(s.Messages[:len(s.Messages)-1], 2); err == nil {
		t.Fatal("split tool group")
	}
	s.CurrentStep = nil
	s.Messages = []taskstate.Message{Text("system", "rules"), Text("user", strings.Repeat("long goal ", 5000))}
	s.CompletedSteps = 0
	if _, err := Prepare(&s, nil, c); err == nil {
		t.Fatal("oversized goal silently accepted")
	}
}
func TestSummaryFailureLeavesRawMessagesAndNewNotesUntouched(t *testing.T) {
	s := historyState()
	before, _ := json.Marshal(s)
	c, _ := (Config{InputBudget: 15000, SummaryTokens: 500}).Defaults()
	p, _ := Prepare(&s, nil, c)
	_, err := Summarize(context.Background(), &s, p, c, func(context.Context, []taskstate.Message) (string, error) { return "", context.Canceled })
	after, _ := json.Marshal(s)
	if err == nil || string(before) != string(after) {
		t.Fatal("failed compaction changed state")
	}
}
