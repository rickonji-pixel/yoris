package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func sessionSummaryPrefix(s *taskstate.State) []Message {
	c := s.Context
	if c == nil || c.SessionVersion == 0 {
		return nil
	}
	messages := []Message{textMessage("user", c.SessionMemory), textMessage("user", c.SessionSummary)}
	if c.PinnedGoal {
		messages = append(messages, textMessage("user", s.Goal))
	}
	return messages
}

// One group ends after one assistant decision and all of its tool results.
// The next user's goal or steering can start the following group.
func sessionGroups(raw []Message) ([]contextmgr.Group, error) {
	var groups []contextmgr.Group
	for i := 0; i < len(raw); {
		start := i
		for i < len(raw) && raw[i].Role == "user" {
			i++
		}
		if i == len(raw) {
			break
		}
		if raw[i].Role != "assistant" {
			return nil, fmt.Errorf("invalid session transcript at %d", i)
		}
		calls := raw[i].ToolCalls
		i++
		for _, call := range calls {
			if i >= len(raw) || raw[i].Role != "tool" || raw[i].ToolCallID != call.ID {
				return nil, fmt.Errorf("incomplete tool group at %d", start)
			}
			i++
		}
		groups = append(groups, contextmgr.Group{Start: start, End: i})
	}
	return groups, nil
}

func (a *Agent) compactSession(ctx context.Context, d *TaskStore, tools []any, limit int) error {
	s := &d.State
	c := s.Context
	cfg := d.contextConfig
	before := contextmgr.Estimate(s.Messages, tools, c.EstimateScale)
	if before < int(float64(cfg.InputBudget)*cfg.Trigger) {
		return nil
	}
	if s.CurrentStep != nil && s.CurrentStep.Phase != "model" {
		return fmt.Errorf("open tool group during session compaction")
	}
	start := 1 + len(sessionSummaryPrefix(s))
	if len(s.Messages) < start {
		return fmt.Errorf("invalid session prefix")
	}
	raw := s.Messages[start:]
	groups, err := sessionGroups(raw)
	if err != nil {
		return err
	}
	keep := len(groups)

	if keep == 0 {
		if before >= cfg.InputBudget {
			return fmt.Errorf("context limit: protected messages exceed input budget")
		}
		return nil
	}
	// Size the removed prefix by binary search. Reserve space for the actual summary.
	// Keep task goal/notes accessible even when its original user entry is covered.
	assets, err := d.DB.SessionArtifacts(ctx, s.ID, "", 0)
	if err != nil {
		return err
	}
	registered, err := d.DB.SessionRegisteredFiles(ctx, s.ID, "", 0)
	if err != nil {
		return err
	}
	memory := sessionMemoryText(s, assets, registered, cfg.InputBudget)

	build := func(summary string, cut int, pin bool) []Message {
		out := []Message{s.Messages[0], textMessage("user", memory), textMessage("user", summary)}
		if pin {
			out = append(out, textMessage("user", s.Goal))
		}
		return append(out, raw[cut:]...)
	}
	reserve := strings.Repeat("x", 3*cfg.SummaryTokens)
	// Prefer a raw recent group. A large final tool batch can otherwise make
	// forward progress impossible even though it is already safely in the session log.
	if groups[keep-1].End == len(raw) {
		if keep == 1 && before < cfg.InputBudget {
			return nil
		}
		if keep > 1 && contextmgr.Estimate(build(reserve, groups[keep-2].End, true), tools, c.EstimateScale) < cfg.InputBudget {
			keep--
		}
	}
	lo, hi := 1, keep
	for lo < hi {
		mid := (lo + hi) / 2
		if contextmgr.Estimate(build(reserve, groups[mid-1].End, true), tools, c.EstimateScale) <= int(float64(cfg.InputBudget)*cfg.Target) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	cut := groups[lo-1].End
	cutIdx := start + cut - 1
	if cutIdx >= len(s.MessageSeqs) || s.MessageSeqs[cutIdx] <= c.CoveredThroughSeq {
		return fmt.Errorf("compression cut sequence unavailable at %d", cutIdx)
	}
	seq := s.MessageSeqs[cutIdx]
	goalCovered := s.FirstSeq > 0 && seq >= s.FirstSeq
	a.Runner.event(Event{Type: "context_compacting", Message: fmt.Sprintf("正在压缩 %d 组会话历史", lo)})
	selected := make([]contextmgr.Group, lo)
	for i, g := range groups[:lo] {
		selected[i] = contextmgr.Group{Start: g.Start + start, End: g.End + start}
	}
	plan := contextmgr.Plan{PreviousSummary: c.SessionSummary, Groups: selected}
	summary, err := contextmgr.Summarize(ctx, s, &plan, cfg, func(ctx context.Context, request []Message) (string, error) {
		if s.ModelCalls+1 >= limit {
			return "", budgetError("MODEL_BUDGET: insufficient budget for summary and next request")
		}
		if err := d.CheckControl(); err != nil {
			return "", err
		}
		s.ModelCalls++
		c.SummaryCalls++
		if err := d.Save(); err != nil {
			return "", err
		}
		m, err := a.Client.completeStream(ctx, request, nil, nil, a.usageObserver(d, request, nil), 4096, "summary")
		if err != nil {
			return "", err
		}
		if m.Content == nil || len(m.ToolCalls) != 0 {
			return "", fmt.Errorf("invalid summary response")
		}
		return *m.Content, nil
	})
	if err != nil {
		return err
	}
	pinned := c.PinnedGoal || goalCovered
	next := build(summary, cut, pinned)
	count := contextmgr.Estimate(next, tools, c.EstimateScale)
	if count >= before && before < cfg.InputBudget {
		return nil
	}
	if count >= before || count >= cfg.InputBudget {
		return fmt.Errorf("context limit: compressed input still requires %d tokens", count)
	}
	if c.SessionVersion > 0 {
		old, err := json.Marshal(map[string]any{"session_id": s.SessionID, "version": c.SessionVersion, "covered_through_seq": c.CoveredThroughSeq, "summary": c.SessionSummary, "memory": c.SessionMemory})
		if err != nil {
			return err
		}
		o, err := d.writeObject("history", old)
		if err != nil {
			return err
		}
		s.AddObject(o)
	}
	nextSeqs := make([]int64, 0, len(next))
	nextSeqs = append(nextSeqs, 0, 0, 0) // system, memory, summary
	if pinned {
		nextSeqs = append(nextSeqs, 0) // pinned goal
	}
	if start+cut < len(s.MessageSeqs) {
		nextSeqs = append(nextSeqs, s.MessageSeqs[start+cut:]...)
	}
	s.Messages = next
	s.MessageSeqs = nextSeqs
	c.SessionVersion++
	c.CoveredThroughSeq = seq
	c.SessionSummary = summary
	c.SessionMemory = memory
	c.PinnedGoal = pinned
	c.InputEstimate = count
	s.CurrentStep = nil
	if err := d.Save(); err != nil {
		return err
	}
	a.Runner.event(Event{Type: "context_compacted", Message: fmt.Sprintf("会话摘要已覆盖至 %d，估算输入 %d → %d tokens", seq, before, count)})
	return nil
}

// Keep whole file references. The durable registries remain pageable when the
// model window cannot accommodate a large catalog or unusually long notes.
func sessionMemoryText(s *taskstate.State, objects taskdb.FilePage, files taskdb.RegisteredPage, budget int) string {
	limit := min(3500, budget/5)
	m := s.Memory
	text := contextmgr.MemoryText(m)
	for len(m.Artifacts) > 0 && contextmgr.TextTokens(text) > limit {
		cut := max(1, len(m.Artifacts)/2)
		m.Artifacts = m.Artifacts[cut:]
		text = contextmgr.MemoryText(m)
	}
	if contextmgr.TextTokens(text) > limit {
		notes := []rune(m.Notes)
		for len(notes) > 0 && contextmgr.TextTokens(text) > limit {
			notes = notes[:len(notes)/2]
			m.Notes = string(notes) + "（完整笔记见 task_memory_read）"
			text = contextmgr.MemoryText(m)
		}
	}
	text += "\n本会话已登记的文件可用 session_files 按来源任务分页。"
	appendRef := func(item any) bool {
		data, _ := json.Marshal(item)
		next := text + "\n" + string(data)
		if contextmgr.TextTokens(next) > limit {
			return false
		}
		text = next
		return true
	}
	for _, ref := range files.Items {
		if ref.Task != s.ID && !appendRef(ref) {
			break
		}
	}
	for _, ref := range objects.Items {
		if !appendRef(ref) {
			break
		}
	}
	return text
}
