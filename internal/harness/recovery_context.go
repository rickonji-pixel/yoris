package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/approval"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/recovery"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func (a *Agent) recoveryInput(d *TaskStore, c *taskstate.Call, b Binding, bindings map[string]Binding) recovery.Input {
	var args map[string]any
	_ = DecodeStrict(c.Arguments, &args)
	in := recovery.Input{Goal: d.State.Goal, Tool: c.Tool, Original: b.Tool, Description: b.Tool.Description, Arguments: args, Attempt: c.Attempts,
		Semantics: "unknown", SemanticsSource: "untrusted_external", DeclaredSemantics: b.Tool.ExecutionSemantics, SemanticsNote: b.Tool.SemanticsNote, Annotations: b.Tool.Annotations,
		Service: recovery.Service{ID: b.PluginID}}
	if b.PluginID == builtinID {
		in.Semantics, in.SemanticsSource = toolspec.BuiltinSemantics(b.Tool.Name), "host_definition"
	} else if p, err := a.Runner.Store.Get(b.PluginID); err == nil {
		in.Service = recovery.Service{ID: b.PluginID, Name: p.Manifest.Name, Version: p.Manifest.Version, Description: p.Manifest.Description, Config: approvalConfig(p.Config)}
	}
	if c.Invocation != nil {
		copy := *c.Invocation
		copy.Config = approvalConfig(copy.Config)
		in.Invocation = &copy
		in.Environment = a.Runner.executionContext(copy, b, true)
	}
	names := make([]string, 0, len(bindings))
	for name := range bindings {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		x, y := bindings[names[i]].PluginID == b.PluginID, bindings[names[j]].PluginID == b.PluginID
		if x != y {
			return x
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		v := bindings[name]
		in.Tools = append(in.Tools, recovery.Candidate{Name: name, ServiceID: v.PluginID, Definition: v.Tool,
			CanInspect: v.PluginID != builtinID || toolspec.BuiltinSemantics(v.Tool.Name) == "no_effect"})
	}
	// Older journals mixed plans and evidence. Recognize only actual result entries.
	for _, raw := range c.Recovery {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			continue
		}
		if fields["result"] == nil {
			_ = json.Unmarshal(fields["action"], &in.PreviousAction)
			continue
		}
		var e recovery.Evidence
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&e) != nil || e.OriginalAttempt != c.Attempts {
			continue
		}
		if e.ID == "" {
			e.ID = fmt.Sprintf("e%d", len(in.Evidence)+1)
		}
		in.Evidence = append(in.Evidence, e)
	}
	return in
}

// Successful evidence must come from a real completed observation, never model text.
func selectedEvidence(plan recovery.Plan, evidence []recovery.Evidence) ([]recovery.Evidence, bool) {
	if len(plan.EvidenceIDs) == 0 || strings.TrimSpace(plan.Correlation) == "" {
		return nil, false
	}
	out := []recovery.Evidence{}
	seen := map[string]bool{}
	for _, id := range plan.EvidenceIDs {
		found := false
		for _, e := range evidence {
			if e.ID == id && !seen[id] && e.Result.OK && !e.Result.EffectsUnknown {
				out, seen[id], found = append(out, e), true, true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return out, true
}

func sameRecoveryCall(name string, args map[string]any, c *taskstate.Call) bool {
	var original map[string]any
	_ = DecodeStrict(c.Arguments, &original)
	return approval.InvocationKey(name, args) == approval.InvocationKey(c.Tool, original)
}

// The existing Runner owns approval, argument freezing and durable dispatch for
// this auxiliary call too; no second tool-execution path and no main history pollution.
func (a *Agent) runRecoveryProbe(ctx context.Context, d *TaskStore, parent *taskstate.Call, bindings map[string]Binding, in *recovery.Input) error {
	p := d.State.CurrentStep.RecoveryProbe
	if p == nil || p.ParentCallID != parent.ID {
		return fmt.Errorf("invalid recovery probe parent")
	}
	check, ok := bindings[p.Call.Tool]
	if !ok {
		return fmt.Errorf("recovery inspection tool unavailable")
	}
	if p.Call.Status == "inflight" {
		if check.PluginID == builtinID && toolspec.BuiltinSemantics(check.Tool.Name) == "no_effect" {
			p.Call.Status, p.Call.Identity = "pending", ""
			if err := d.Save(); err != nil {
				return err
			}
		} else {
			// An external tool's read-only claim does not justify replay after a crash.
			result := Failure(p.Call.ID, "RECOVERY_PROBE_UNKNOWN", "上次核对调用已发出但结果未知，未自动重放；原调用仍需确认")
			result.EffectsUnknown = true
			if err := d.CompleteCall(p.Call.ID, result); err != nil {
				return err
			}
			if err := d.Save(); err != nil {
				return err
			}
		}
	}
	if p.Call.Status == "pending" {
		var args map[string]any
		if err := DecodeStrict(p.Call.Arguments, &args); err != nil {
			return err
		}
		oldPurpose, oldCheckpoint, oldStep := a.Runner.reviewPurpose, a.Runner.checkpoint, a.Runner.StepID
		a.Runner.reviewPurpose, a.Runner.checkpoint, a.Runner.StepID = "recovery_inspection", d, d.State.CurrentStep.Number
		result := a.Runner.Call(ctx, check, args, p.Call.ID)
		a.Runner.reviewPurpose, a.Runner.checkpoint, a.Runner.StepID = oldPurpose, oldCheckpoint, oldStep
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if result.Error != nil && (result.Error.Code == "PERSISTENCE_ERROR" || result.Error.Code == "RECOVERY_REQUIRED" || result.Source == "host" && result.Error.Code == "TASK_CANCELLED") {
			return fmt.Errorf("%s: %s", result.Error.Code, result.Error.Message)
		}
		// Runner deliberately leaves uncertain dispatch inflight. Record that as
		// uncertain evidence; never classify this observation as proof of a business result.
		if p.Call.Status == "inflight" {
			result.EffectsUnknown = true
		}
		if err := d.CompleteCall(p.Call.ID, result); err != nil {
			return err
		}
		if err := d.Save(); err != nil {
			return err
		}
	}
	if p.Call.Result == nil {
		return fmt.Errorf("recovery probe missing result")
	}
	var args map[string]any
	_ = DecodeStrict(p.Call.Arguments, &args)
	sequence := 1
	for _, raw := range parent.Recovery {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil && fields["result"] != nil {
			sequence++
		}
	}
	e := recovery.Evidence{ID: fmt.Sprintf("e%d", sequence), OriginalAttempt: parent.Attempts, Tool: p.Call.Tool, Arguments: args, Result: *p.Call.Result}
	in.Evidence = append(in.Evidence, e)
	raw, _ := json.Marshal(e)
	parent.Recovery = append(parent.Recovery, raw)
	d.State.CurrentStep.RecoveryProbe = nil
	return d.Save()
}
