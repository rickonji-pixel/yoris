package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func (a *Agent) usageObserver(d *TaskStore, messages []Message, tools []any) func(ModelUsage) {
	estimate := contextmgr.Estimate(messages, tools, 1)
	d.State.EnsureContext().InputEstimate = estimate
	return func(usage ModelUsage) {
		if usage.PromptTokens <= 0 {
			return
		}
		c := d.State.EnsureContext()
		c.PromptTokens = usage.PromptTokens
		c.EstimateScale = math.Max(math.Max(c.EstimateScale, 1), math.Min(64, float64(usage.PromptTokens)/float64(estimate)*1.05))
		a.Runner.event(Event{Type: "model_usage", Message: fmt.Sprintf("input=%d output=%d; input estimate=%d", usage.PromptTokens, usage.CompletionTokens, estimate)})
	}
}

func (a *Agent) compactContext(ctx context.Context, d *TaskStore, tools []any, maxRequests int) error {
	if err := d.CheckControl(); err != nil {
		return err
	}
	if d.State.Context != nil && d.State.Context.SessionManaged {
		return a.compactSession(ctx, d, tools, maxRequests)
	}
	plan, err := contextmgr.Prepare(&d.State, tools, d.contextConfig)
	if err != nil {
		return err
	}
	if plan == nil {
		return nil
	}
	a.Runner.event(Event{Type: "context_compacting", Message: fmt.Sprintf("正在整理较早的 %d 个步骤，保留任务笔记、文件引用与近期操作", plan.RemovedSteps)})
	summary, err := contextmgr.Summarize(ctx, &d.State, plan, d.contextConfig, func(ctx context.Context, messages []Message) (string, error) {
		if d.State.ModelCalls+1 >= maxRequests {
			return "", budgetError("MODEL_BUDGET: no allowance for summary and next task request")
		}
		if err := d.CheckControl(); err != nil {
			return "", err
		}
		d.State.ModelCalls++
		d.State.EnsureContext().SummaryCalls++
		if err := d.Save(); err != nil {
			return "", err
		}
		m, err := a.Client.completeStream(ctx, messages, nil, nil, a.usageObserver(d, messages, nil), 4096, "summary")
		if err != nil {
			return "", fmt.Errorf("context summary: %w", err)
		}
		if len(m.ToolCalls) != 0 || m.Content == nil {
			return "", fmt.Errorf("summary attempted tool execution or returned no text")
		}
		return *m.Content, nil
	})
	if err != nil {
		return err
	} // old messages still intact
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = d.CheckControl(); err != nil {
		return err
	}
	messages := contextmgr.Build(&d.State, summary, plan.Cut)
	count := contextmgr.Estimate(messages, tools, d.State.EnsureContext().EstimateScale)
	if count >= d.contextConfig.InputBudget || count >= plan.Before {
		return fmt.Errorf("CONTEXT_LIMIT: summary cannot produce a smaller valid request (%d estimated tokens)", count)
	}
	old := d.State.EnsureContext()
	block := taskstate.HistoryBlock{TaskID: d.State.ID, FirstStep: old.ArchivedSteps + 1, LastStep: old.ArchivedSteps + plan.RemovedSteps, Messages: d.State.Messages[d.State.RawStart():plan.Cut]}
	b, err := json.Marshal(block)
	if err != nil {
		return err
	}
	object, err := d.writeObject("history", b)
	if err != nil {
		return fmt.Errorf("history persistence: %w", err)
	}
	// The history is durable first. Commit the complete new view in one state write.
	next := d.State
	next.Context = new(taskstate.Context)
	*next.Context = *old
	next.Context.Compactions++
	next.Context.ArchivedSteps = block.LastStep
	next.Context.PromptTokens = 0
	next.Context.InputEstimate = count
	next.Objects = append([]taskstate.Object(nil), next.Objects...)
	next.AddObject(object)
	next.History = append(append([]taskstate.History(nil), next.History...), taskstate.History{ObjectID: object.ID, FirstStep: block.FirstStep, LastStep: block.LastStep})
	next.Messages = messages
	next.CurrentStep = nil // an interrupted model request can safely restart at this boundary
	if err = next.ValidateContext(); err != nil {
		return err
	}
	d.State = next
	if err = d.Save(); err != nil {
		return fmt.Errorf("compaction commit: %w", err)
	}
	a.Runner.event(Event{Type: "context_compacted", Message: fmt.Sprintf("上下文已整理：估算输入 %d → %d tokens；原文已保存", plan.Before, count)})
	return nil
}
