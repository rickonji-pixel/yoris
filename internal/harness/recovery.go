package harness

import (
	"context"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// recoverCalls settles any interrupted inflight tool calls on resume so the
// task returns directly to the main model loop without a separate recovery
// state machine:
//   - Trusted built-in no_effect / idempotent calls reset cleanly to pending.
//   - All other inflight calls close with a standard EFFECTS_UNKNOWN tool
//     response and mark the tool uncertain (preventing blind retry), letting
//     the main model inspect external state with ordinary read-only tools or
//     confirm with the user.
func (a *Agent) recoverCalls(_ context.Context, d *TaskStore, bindings map[string]Binding) error {
	changed := false
	for i := range d.State.CurrentStep.Calls {
		c := &d.State.CurrentStep.Calls[i]
		if c.Status != "inflight" {
			continue
		}
		if e := d.CheckControl(); e != nil {
			return e
		}
		if b, ok := bindings[c.Tool]; ok && b.PluginID == builtinID {
			semantics := toolspec.BuiltinSemantics(b.Tool.Name)
			if semantics == "no_effect" || semantics == "idempotent" {
				c.Status, c.Identity, c.Invocation, c.Result = "pending", "", nil, nil
				changed = true
				continue
			}
		}
		res := Failure(c.ID, "EFFECTS_UNKNOWN", "工具派发后进程中断，外部执行结果未知。严禁盲目重试，请先使用只读工具核对外部状态，或向用户说明情况并确认后续操作。")
		res.EffectsUnknown = true
		res.UnsafeToRetry = true
		if err := d.CompleteCall(c.ID, res); err != nil {
			return err
		}
		if d.State.Uncertain == nil {
			d.State.Uncertain = map[string]bool{}
		}
		d.State.Uncertain[c.Tool] = true
		a.Runner.event(Event{Type: "recovery", CallID: c.ID, StepID: d.State.CurrentStep.Number, Message: fmt.Sprintf("中断调用 %s 结果未知，已交回主流程核对", c.Tool)})
		changed = true
	}
	if changed {
		return d.Save()
	}
	return nil
}

func resetRecoveryCall(c *taskstate.Call) {
	c.Status, c.Identity, c.Invocation, c.Result = "pending", "", nil, nil
}
