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
		observed := math.Max(1, math.Min(64, float64(usage.PromptTokens)/float64(estimate)*1.05))
		switch {
		case c.EstimateScale <= 1:
			c.EstimateScale = observed
		case observed > c.EstimateScale:
			// React quickly to upward spikes so we don't blow context limits.
			c.EstimateScale = 0.4*c.EstimateScale + 0.6*observed
		default:
			// Smoothly decay back after transient outlier turns.
			c.EstimateScale = 0.7*c.EstimateScale + 0.3*observed
		}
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
	if d.State.CurrentStep == nil || (d.State.CurrentStep.Phase == "model" && len(d.State.CurrentStep.Calls) == 0) {
		if len(d.State.Messages) >= d.State.RawStart() {
			if groups, err := contextmgr.Groups(d.State.Messages, d.State.RawStart()); err == nil {
				if prunePlan, err := contextmgr.PlanPrune(&d.State, groups, d.State.RawStart(), tools, d.contextConfig); err != nil {
					return err
				} else if prunePlan != nil {
					c := d.State.EnsureContext()
					c.PrunedToolThroughStep = prunePlan.ThroughStep
					c.PruneCount++
					c.InputEstimate = prunePlan.After
					d.State.CurrentStep = nil
					if err := d.Save(); err != nil {
						return fmt.Errorf("prune commit: %w", err)
					}
					a.Runner.event(Event{Type: "context_pruned", Message: fmt.Sprintf("已程序性折叠较早 %d 组工具输出（保留最近 %d 组），估算输入 %d → %d tokens", prunePlan.GroupsFolded, d.contextConfig.PruneKeepGroups, prunePlan.Before, prunePlan.After)})
					return nil
				}
			}
		}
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
		m, err := a.Client.completeStream(ctx, messages, nil, nil, a.usageObserver(d, messages, nil), 4096)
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
	old := d.State.EnsureContext()
	next := d.State
	next.Context = new(taskstate.Context)
	*next.Context = *old
	next.Context.Compactions++
	next.Context.ArchivedSteps = old.ArchivedSteps + plan.RemovedSteps
	if next.Context.PrunedToolThroughStep <= next.Context.ArchivedSteps {
		next.Context.PrunedToolThroughStep = 0
	}
	next.Context.PromptTokens = 0
	next.Messages = messages
	count := contextmgr.Estimate(contextmgr.ProjectMessages(messages, nil, &next, d.contextConfig), tools, next.Context.EstimateScale)
	if count >= d.contextConfig.InputBudget || count >= plan.Before {
		return fmt.Errorf("CONTEXT_LIMIT: summary cannot produce a smaller valid request (%d estimated tokens)", count)
	}
	block := taskstate.HistoryBlock{TaskID: d.State.ID, FirstStep: old.ArchivedSteps + 1, LastStep: next.Context.ArchivedSteps, Messages: d.State.Messages[d.State.RawStart():plan.Cut]}
	b, err := json.Marshal(block)
	if err != nil {
		return err
	}
	object, err := d.writeObject("history", b)
	if err != nil {
		return fmt.Errorf("history persistence: %w", err)
	}
	// The history is durable first. Commit the complete new view in one state write.
	next.Context.InputEstimate = count
	next.Objects = append([]taskstate.Object(nil), next.Objects...)
	next.AddObject(object)
	next.History = append(append([]taskstate.History(nil), next.History...), taskstate.History{ObjectID: object.ID, FirstStep: block.FirstStep, LastStep: block.LastStep})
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
