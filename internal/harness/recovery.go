package harness

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"localharness/internal/modelconfig"
	"localharness/internal/recovery"
	"localharness/internal/taskdb"
	"localharness/internal/taskstate"
	toolspec "localharness/internal/tool"
	"sort"
	"time"
)

// recoverCalls never starts the main-model loop while there is an unsettled invocation.
func (a *Agent) recoverCalls(ctx context.Context, d *TaskStore, bindings map[string]Binding) error {
	for i := range d.State.CurrentStep.Calls {
		c := &d.State.CurrentStep.Calls[i]
		if c.Status != "inflight" {
			continue
		}
		if e := d.CheckControl(); e != nil {
			return e
		}
		// Persisted human choice is authoritative, even after process restart.
		controlID := "recovery-" + signature([]any{d.State.ID, d.State.CurrentStep.Number, c.ID, c.Identity, c.Attempts})[:32]
		if choice, e := d.DB.Control(controlID); e != nil && e != sql.ErrNoRows {
			return e
		} else if e == nil {
			switch choice.Decision {
			case "retry":
				c.Status = "pending"
				c.Identity = ""
				c.Result = nil
			case "skip":
				v := Failure(c.ID, "SKIPPED_UNKNOWN", "User chose not to retry; original effects remain unknown. Do not repeat this operation.")
				v.EffectsUnknown = true
				d.CompleteCall(c.ID, v)
				d.State.Uncertain[c.Tool] = true
			default:
				return fmt.Errorf("RECOVERY_REQUIRED: task remains paused")
			}
			if e = d.Save(); e != nil {
				return e
			}
			if e = d.DB.Applied(controlID); e != nil {
				return e
			}
			continue
		}
		b, ok := bindings[c.Tool]
		if !ok {
			return fmt.Errorf("RECOVERY_REQUIRED: original tool unavailable")
		}
		// Only our host-defined no_effect tools may use the direct replay path.
		if b.PluginID == builtinID && toolspec.BuiltinSemantics(b.Tool.Name) == "no_effect" {
			c.Status = "pending"
			c.Identity = ""
			if e := d.Save(); e != nil {
				return e
			}
			continue
		}
		var args map[string]any
		if e := DecodeStrict(c.Arguments, &args); e != nil {
			return e
		}
		input := recovery.Input{Goal: d.State.Goal, Tool: c.Tool, Description: b.Tool.Description, Arguments: args, Semantics: "unknown", SemanticsSource: "untrusted_external", DeclaredSemantics: b.Tool.ExecutionSemantics, SemanticsNote: b.Tool.SemanticsNote, Annotations: b.Tool.Annotations}
		if b.PluginID == builtinID {
			input.Semantics = toolspec.BuiltinSemantics(b.Tool.Name)
			input.SemanticsSource = "host_definition"
		}
		for n, v := range bindings {
			if v.PluginID == builtinID && toolspec.BuiltinSemantics(v.Tool.Name) == "no_effect" {
				input.Available = append(input.Available, n)
			}
		}
		sort.Strings(input.Available)
		for _, n := range input.Available {
			def := bindings[n].Tool
			def.Name = n
			input.ReadTools = append(input.ReadTools, def)
		}
		cfg := modelconfig.Config{Key: a.Client.Key, BaseURL: a.Client.BaseURL, Model: a.Client.Model}
		if cfg.Model == "" {
			cfg.Model = modelconfig.DefaultModel
		}
		if cfg.BaseURL == "" {
			cfg.BaseURL = modelconfig.DefaultBaseURL
		}
		reason := "无法可靠确认原调用结果，需要选择如何继续。"
		for round := 0; round < 5 && len(c.Recovery) < 10; round++ {
			attemptCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
			plan, e := recovery.Advise(attemptCtx, cfg, a.Client.HTTP, input)
			cancel()
			if e != nil {
				reason = e.Error()
				break
			}
			raw, _ := json.Marshal(plan)
			c.Recovery = append(c.Recovery, raw)
			if e = d.Save(); e != nil {
				return e
			}
			a.Runner.event(Event{Type: "recovery", CallID: c.ID, Message: plan.Reason})
			if plan.Action == "inspect" {
				check, exists := bindings[plan.Tool]
				if !exists || check.PluginID != builtinID || toolspec.BuiltinSemantics(check.Tool.Name) != "no_effect" {
					reason = "恢复核对只能使用可信无副作用工具"
					break
				}
				// Same approval and sandbox path, but never mix a probe into the original batch's model tool messages.
				saved := a.Runner.checkpoint
				a.Runner.checkpoint = nil
				result := a.Runner.Call(ctx, check, plan.Arguments, fmt.Sprintf("recover-%s-%d-%d", c.ID, c.Attempts, len(c.Recovery)))
				a.Runner.checkpoint = saved
				evidence := recovery.Evidence{Tool: plan.Tool, Arguments: plan.Arguments, Result: result}
				input.Evidence = append(input.Evidence, evidence)
				raw, _ = json.Marshal(evidence)
				c.Recovery = append(c.Recovery, raw)
				if e = d.Save(); e != nil {
					return e
				}
				continue
			}
			if plan.Action == "use_result" && verifiedFileEffect(b, c, input.Evidence) {
				resultBytes, _ := json.Marshal(map[string]any{"verified_current_effect": true, "path": args["path"], "note": "Recovered by checking current file; original response unavailable"})
				v := Response{ProtocolVersion: 1, CallID: c.ID, OK: true, Source: "recovery_verified", Result: resultBytes}
				d.CompleteCall(c.ID, v)
				if e = d.Save(); e != nil {
					return e
				}
				break
			}
			// A model cannot declare arbitrary shell/MCP replay safe or fabricate the original response.
			reason = plan.Reason
			break
		}
		if c.Status == "done" {
			continue
		}
		payload, _ := json.Marshal(map[string]any{"call_id": c.ID, "tool": c.Tool, "arguments": args, "reason": reason, "options": []string{"retry", "skip", "pause"}, "warning": "重试可能重复产生副作用；跳过不代表已经成功。"})
		if e := d.DB.Request(taskdb.Control{ID: controlID, TaskID: d.State.ID, Kind: "recovery", Step: d.State.CurrentStep.Number, Binding: c.Identity, Payload: payload}); e != nil {
			return e
		}
		d.State.Status = "paused"
		d.State.PauseReason = "recovery_required"
		d.State.Error = reason
		if e := d.Save(); e != nil {
			return e
		}
		return fmt.Errorf("RECOVERY_REQUIRED: %s", reason)
	}
	return nil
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
