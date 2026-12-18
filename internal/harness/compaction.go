package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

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
		firstSample := c.PromptTokens == 0
		c.PromptTokens = usage.PromptTokens
		observed := math.Max(0.35, math.Min(64, float64(usage.PromptTokens)/float64(estimate)*1.05))
		switch {
		case firstSample || c.EstimateScale <= 0:
			c.EstimateScale = observed
		case observed > c.EstimateScale:
			// React quickly to upward spikes so we don't blow context limits.
			c.EstimateScale = 0.4*c.EstimateScale + 0.6*observed
		default:
			// Smoothly decay back toward actual model tokenizer ratio.
			c.EstimateScale = 0.7*c.EstimateScale + 0.3*observed
		}
		a.Runner.event(Event{Type: "model_usage", Message: fmt.Sprintf("input=%d output=%d; input estimate=%d", usage.PromptTokens, usage.CompletionTokens, estimate)})
	}
}

type summaryCompatError struct{ err error }

func (e summaryCompatError) Error() string { return e.err.Error() }
func (e summaryCompatError) Unwrap() error { return e.err }

// runLayer2Summary prefers KV-cache-reusing forked compaction (exact live
// prefix + tools + tool_choice="none") and falls back automatically to
// single-shot standalone Summarize when the prefix overflows or a provider rejects
// tool_choice="none" / emits tool calls.
func (a *Agent) runLayer2Summary(ctx context.Context, d *TaskStore, plan *contextmgr.Plan, tools []any, cfg contextmgr.Config, maxRequests int) (string, bool, error) {
	invoke := func(messages []Message, reqTools []any, toolChoice string) (string, error) {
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
		m, err := a.Client.completeStreamWithToolChoice(ctx, messages, reqTools, toolChoice, nil, a.usageObserver(d, messages, reqTools), 4096)
		if err != nil {
			if len(reqTools) > 0 && (strings.Contains(err.Error(), "Model API HTTP 400") || strings.Contains(err.Error(), "Model API HTTP 422")) {
				return "", summaryCompatError{err: err}
			}
			return "", fmt.Errorf("context summary: %w", err)
		}
		if len(m.ToolCalls) != 0 || m.Content == nil {
			err := fmt.Errorf("summary attempted tool execution or returned no text")
			if len(reqTools) > 0 {
				return "", summaryCompatError{err: err}
			}
			return "", err
		}
		return *m.Content, nil
	}

	summary, ok, forkErr := contextmgr.SummarizeFork(ctx, &d.State, plan, tools, cfg, func(ctx context.Context, req []Message) (string, error) {
		return invoke(req, tools, "none")
	})
	if ok && forkErr == nil {
		return summary, true, nil
	}
	if forkErr != nil {
		var compat summaryCompatError
		if !errors.As(forkErr, &compat) && !strings.Contains(forkErr.Error(), "summary is empty or exceeds configured summary budget") {
			return "", false, forkErr
		}
		// Compatibility / tool-call / oversize-summary fallback only when budget & context remain valid.
		if ctx.Err() != nil || d.CheckControl() != nil || d.State.ModelCalls+1 >= maxRequests {
			return "", false, forkErr
		}
	}
	summary, err := contextmgr.Summarize(ctx, &d.State, plan, cfg, func(ctx context.Context, req []Message) (string, error) {
		return invoke(req, nil, "")
	})
	return summary, false, err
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
	summary, forked, err := a.runLayer2Summary(ctx, d, plan, tools, d.contextConfig, maxRequests)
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
	mode := "独立兼容回退"
	if forked {
		mode = "Fork 缓存复用"
	}
	a.Runner.event(Event{Type: "context_compacted", Message: fmt.Sprintf("上下文已整理（%s）：估算输入 %d → %d tokens；原文已保存", mode, plan.Before, count)})
	return nil
}
