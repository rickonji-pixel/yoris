package harness

import (
	"context"
	"database/sql"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/modelconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/recovery"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// recoverCalls settles the interrupted batch before allowing a new model step.
func (a *Agent) recoverCalls(ctx context.Context, d *TaskStore, bindings map[string]Binding) error {
	oldGoal := a.Runner.Goal
	a.Runner.Goal = d.State.Goal
	defer func() { a.Runner.Goal = oldGoal }()
	for i := range d.State.CurrentStep.Calls {
		c := &d.State.CurrentStep.Calls[i]
		if c.Status != "inflight" {
			continue
		}
		if e := d.CheckControl(); e != nil {
			return e
		}
		controlID := "recovery-" + signature([]any{d.State.ID, d.State.CurrentStep.Number, c.ID, c.Identity, c.Attempts})[:32]
		if choice, e := d.DB.ControlMetadata(controlID); e != nil && e != sql.ErrNoRows {
			return e
		} else if e == nil {
			switch choice.Decision {
			case "retry":
				resetRecoveryCall(c)
			case "skip":
				v := Failure(c.ID, "SKIPPED_UNKNOWN", "User chose not to retry; original effects remain unknown. Do not repeat this operation.")
				v.EffectsUnknown = true
				if err := d.CompleteCall(c.ID, v); err != nil {
					return err
				}
				d.State.Uncertain[c.Tool] = true
			default:
				return fmt.Errorf("RECOVERY_REQUIRED: task remains paused")
			}
			if d.DB.IsMySQL() {
				d.State.AppliedRecoveryID = controlID
			}
			if e = d.Save(); e != nil {
				return e
			}
			if !d.DB.IsMySQL() {
				if e = d.DB.Applied(controlID); e != nil {
					return e
				}
			}
			continue
		}
		b, ok := bindings[c.Tool]
		if !ok {
			return fmt.Errorf("RECOVERY_REQUIRED: original tool unavailable")
		}
		semantics := toolspec.BuiltinSemantics(b.Tool.Name)
		if b.PluginID == builtinID && (semantics == "no_effect" || semantics == "idempotent") && d.State.CurrentStep.RecoveryProbe == nil {
			resetRecoveryCall(c)
			if e := d.Save(); e != nil {
				return e
			}
			continue
		}
		in := a.recoveryInput(d, c, b, bindings)
		refreshRequired := in.PreviousAction == "wait"
		if d.State.CurrentStep.RecoveryProbe != nil {
			if e := a.runRecoveryProbe(ctx, d, c, bindings, &in); e != nil {
				return e
			}
			refreshRequired = false
			in.PreviousAction = "inspect"
		}
		cfg := modelconfig.Config{Key: a.Client.Key, BaseURL: a.Client.BaseURL, Model: a.Client.Model}
		if cfg.Model == "" {
			cfg.Model = modelconfig.DefaultModel
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = modelconfig.DefaultBaseURL
		}
		reason := "核对预算已用尽或证据不足，需要选择如何继续。"
		for round := 0; round < 5 && len(c.Recovery) < 10; round++ {
			if e := ctx.Err(); e != nil {
				return e
			}
			if e := d.CheckControl(); e != nil {
				return e
			}
			if len(in.Evidence) > 0 && in.Evidence[len(in.Evidence)-1].Result.EffectsUnknown {
				reason = "核对调用本身的执行结果未知，未自动重复查询；原操作仍需人工确认。"
				break
			}
			attemptCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
			plan, e := recovery.Advise(attemptCtx, cfg, a.Client.HTTP, in)
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if e != nil {
				reason = e.Error()
				break
			}
			if e = d.CheckControl(); e != nil {
				return e
			}
			raw, _ := json.Marshal(plan)
			c.Recovery = append(c.Recovery, raw)
			if e = d.Save(); e != nil {
				return e
			}
			a.Runner.event(Event{Type: "recovery", CallID: c.ID, StepID: d.State.CurrentStep.Number, Message: plan.Reason})
			reason = plan.Reason
			if plan.Action == "inspect" {
				check, exists := bindings[plan.Tool]
				if !exists || check.PluginID == builtinID && toolspec.BuiltinSemantics(check.Tool.Name) != "no_effect" || sameRecoveryCall(plan.Tool, plan.Arguments, c) {
					reason = "恢复核对不能执行此工具或重做原调用"
					break
				}
				args, e := json.Marshal(plan.Arguments)
				if e != nil {
					return e
				}
				id := "probe-" + signature([]any{d.State.ID, d.State.CurrentStep.Number, c.ID, c.Attempts, len(c.Recovery)})[:32]
				if d.State.Call(id) != nil {
					return fmt.Errorf("recovery probe ID collision")
				}
				d.State.CurrentStep.RecoveryProbe = &taskstate.RecoveryProbe{ParentCallID: c.ID, Call: taskstate.Call{ID: id, Tool: plan.Tool, Arguments: args, Status: "pending"}}
				if e = d.Save(); e != nil {
					return e
				}
				if e = a.runRecoveryProbe(ctx, d, c, bindings, &in); e != nil {
					return e
				}
				refreshRequired = false
				in.PreviousAction = "inspect"
				continue
			}
			if refreshRequired && (plan.Action == "retry" || plan.Action == "use_result" || plan.Action == "wait") {
				reason = "上次已暂停等待，继续前需要重新查询当前状态；" + plan.Reason
				break
			}
			if plan.Action == "retry" && recoveryRetryAllowed(b, plan, in.Evidence) {
				resetRecoveryCall(c)
				if e = d.Save(); e != nil {
					return e
				}
				break
			}
			if plan.Action == "use_result" {
				if verifiedFileEffect(b, c, in.Evidence) {
					data, _ := json.Marshal(map[string]any{"verified_current_effect": true, "path": in.Arguments["path"], "note": "Recovered by checking current file; original response unavailable"})
					if err := d.CompleteCall(c.ID, Response{ProtocolVersion: 1, CallID: c.ID, OK: true, Source: "recovery_verified", Result: data}); err != nil {
						return err
					}
				} else if evidence, valid := selectedEvidence(plan, in.Evidence); valid && (plan.Outcome == "succeeded" || plan.Outcome == "failed") && !(b.PluginID == builtinID && b.Tool.Name == "write_file") {
					data, _ := json.Marshal(map[string]any{"recovered": true, "assessment": "model", "outcome": plan.Outcome, "conclusion": plan.Reason, "correlation": plan.Correlation, "evidence": evidence, "note": "Original response unavailable; conclusion inferred from the attached observations"})
					result := Response{ProtocolVersion: 1, CallID: c.ID, OK: plan.Outcome == "succeeded", Source: "recovery_model", Result: data}
					if !result.OK {
						result.Error = &ToolError{Code: "RECOVERED_FAILURE", Message: plan.Reason}
					}
					if err := d.CompleteCall(c.ID, result); err != nil {
						return err
					}
				} else {
					reason = "恢复结论缺少有效关联证据，或与内置文件核对结果不符；" + plan.Reason
				}
				if c.Status == "done" {
					if e = d.Save(); e != nil {
						return e
					}
					break
				}
			}
			if plan.Action == "wait" {
				if _, valid := selectedEvidence(plan, in.Evidence); valid {
					d.State.Status, d.State.PauseReason, d.State.Error = "paused", "recovery_wait", plan.Reason
					if e = d.Save(); e != nil {
						return e
					}
					return fmt.Errorf("RECOVERY_WAIT: %s", plan.Reason)
				}
				reason = "等待决定缺少实际状态查询依据；" + plan.Reason
			}
			break
		}
		if c.Status != "inflight" {
			continue
		}
		payload, _ := json.Marshal(map[string]any{"call_id": c.ID, "tool": c.Tool, "arguments": in.Arguments, "reason": reason, "evidence": in.Evidence, "options": []string{"retry", "skip", "pause"}, "warning": "重试可能重复产生副作用；跳过不代表已经成功。"})
		if e := d.DB.RequestOwned(d.owner, taskdb.Control{ID: controlID, TaskID: d.State.ID, Kind: "recovery", Step: d.State.CurrentStep.Number, Binding: c.Identity, Payload: payload}); e != nil {
			return e
		}
		d.State.Status, d.State.PauseReason, d.State.Error = "paused", "recovery_required", reason
		if e := d.Save(); e != nil {
			return e
		}
		return fmt.Errorf("RECOVERY_REQUIRED: %s", reason)
	}
	return nil
}

func resetRecoveryCall(c *taskstate.Call) { c.Status, c.Identity, c.Result = "pending", "", nil }

// These are generic admission conditions for a model decision, not business-specific verifiers.
func recoveryRetryAllowed(b Binding, p recovery.Plan, evidence []recovery.Evidence) bool {
	if strings.TrimSpace(p.Correlation) == "" {
		return false
	}
	switch p.RetryBasis {
	case "no_effect", "idempotent":
		if b.PluginID == builtinID {
			return toolspec.BuiltinSemantics(b.Tool.Name) == p.RetryBasis
		}
		return true // external semantics are a recorded model assessment; dispatch still requires normal approval
	case "not_executed":
		_, ok := selectedEvidence(p, evidence)
		return ok
	default:
		return false
	}
}

// Only deterministic, full-file evidence can confirm this narrow local-file effect.
func verifiedFileEffect(b Binding, c *taskstate.Call, ev []recovery.Evidence) bool {
	if b.PluginID != builtinID || b.Tool.Name != "write_file" {
		return false
	}
	var args map[string]any
	json.Unmarshal(c.Arguments, &args)
	for _, e := range ev {
		if e.Tool != "builtin__read_file" || !e.Result.OK || e.Arguments["path"] != args["path"] || e.Arguments["permission_id"] != args["permission_id"] {
			continue
		}
		var r struct {
			Content string `json:"content"`
			Limited bool   `json:"limited"`
			Start   int    `json:"start_line"`
		}
		if json.Unmarshal(e.Result.Result, &r) != nil || r.Limited || r.Start > 1 {
			continue
		}
		if b.Tool.Name == "write_file" {
			v, ok := args["content"].(string)
			if ok && r.Content == v {
				return true
			}
		}

	}
	return false
}
