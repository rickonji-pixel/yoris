package sessionpersist

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

const ColdTakeoverNoticeText = "[系统提示] 运行节点发生切换，最近一段尚未归档的对话原文无法取回。请依据当前可见记录继续任务，缺失部分的分析或工具结果不能当作已知事实。"

// RecoverLeased is the executing worker's takeover path. Inspectors cannot mark
// an unarchived range unavailable or move a task into a recovery pause.
func (a *Archiver) RecoverLeased(ctx context.Context, lease taskdb.Lease) (taskstate.State, error) {
	s, err := a.db.RuntimeCheckpoint(lease.TaskID)
	if !errors.Is(err, sessionarchive.ErrContentUnavailable) {
		return s, err
	}
	if e := a.db.CheckLease(ctx, lease); e != nil {
		return s, e
	}
	s, sysMsg, err := a.db.RecoveryControl(lease.TaskID)
	if err != nil {
		return s, err
	}
	if s.SessionID != lease.SessionID || s.Revision != lease.Revision {
		return s, taskdb.ErrConflict
	}
	wm, err := a.db.SessionWatermarks(ctx, lease.SessionID)
	if err != nil {
		return s, err
	}

	minEvidenceSeq := s.FirstSeq
	if minEvidenceSeq <= 0 {
		minEvidenceSeq = 1
	}

	// Losing model text cannot turn a recorded dispatch into another dispatch.
	// The SQL control record survives independently of the original tool output.
	risky := s.LastEffectStep == nil && s.Calls > 0
	if s.LastEffectStep != nil && *s.LastEffectStep > 0 {
		closed, err := a.db.HasClosedStepEvidence(ctx, lease.SessionID, lease.TaskID, 0, *s.LastEffectStep, minEvidenceSeq)
		if err != nil {
			return s, err
		}
		risky = !closed
	}
	if p := s.CurrentStep; p != nil {
		completedEffect := false
		for _, c := range p.Calls {
			if c.Status != "pending" && c.Status != "done" && c.Semantics != "no_effect" {
				risky = true
			}
			completedEffect = completedEffect || c.Status == "done" && c.Semantics != "no_effect"
		}
		if completedEffect && !risky {
			closed, err := a.db.HasClosedStepEvidence(ctx, lease.SessionID, lease.TaskID, p.Number-1, p.Number, minEvidenceSeq)
			if err != nil {
				return s, err
			}
			risky = !closed
		}
	}
	if risky {
		const reason = "任务已暂停：有工具已派发，当前节点缺少完整执行证据。恢复原持久卷后可重试；原卷永久丢失时，请核对外部执行结果并终止本任务。"
		if err := a.db.PauseLeaseForEvidence(ctx, lease, reason); err != nil {
			return s, err
		}
		return s, errors.New(reason)
	}
	controls, err := a.db.ControlsMetadata(s.ID)
	if err != nil {
		return s, err
	}
	for _, c := range controls {
		if !c.Applied && c.Kind == "approval" {
			const reason = "任务已暂停：未完成的审批绑定了缺少原文的调用。恢复原持久卷后可重试；原卷永久丢失时，请核对外部执行结果并终止本任务。"
			if err := a.db.PauseLeaseForEvidence(ctx, lease, reason); err != nil {
				return s, err
			}
			return s, errors.New(reason)
		}
	}

	// If the session summary only covered archived records, preserve it; if it
	// covered lost unarchived records, rewind it and replay from 0.
	summaryValid := wm.SummaryVersion > 0 && wm.SummaryCoveredSeq <= wm.ArchivedSeq && wm.Summary != ""
	afterSeq := int64(0)
	if summaryValid {
		afterSeq = wm.SummaryCoveredSeq
	}

	archivedRecs, err := a.db.ReplayArchivedTask(ctx, lease.SessionID, lease.TaskID, afterSeq)
	if err != nil {
		return s, err
	}
	unsealedSteer, err := a.db.UnsealedConsumedSteering(ctx, lease.TaskID, wm.ArchivedSeq)
	if err != nil {
		return s, err
	}

	nextCompleted := s.CompletedSteps
	if s.CurrentStep != nil {
		nextCompleted = max(nextCompleted, s.CurrentStep.Number)
	}

	// Materialize a contiguous active.jsonl covering (ArchivedSeq, CommittedSeq]
	// with recovered goal/steering records and explicit gap markers for lost lines,
	// plus one ordinary user notice record at CommittedSeq+1 when a gap occurred.
	var gapMaxSeq int64
	newCommitted := wm.CommittedSeq
	var noticeRec *sessionarchive.Record
	if wm.CommittedSeq > wm.ArchivedSeq {
		steerBySeq := make(map[int64]sessionarchive.Record, len(unsealedSteer))
		for _, r := range unsealedSteer {
			steerBySeq[r.Seq] = r
		}
		var activeTail []sessionarchive.Record
		for seq := wm.ArchivedSeq + 1; seq <= wm.CommittedSeq; seq++ {
			if rec, ok := steerBySeq[seq]; ok {
				activeTail = append(activeTail, rec)
				continue
			}
			if s.FirstSeq > 0 && seq == s.FirstSeq && s.Goal != "" {
				goal := s.Goal
				activeTail = append(activeTail, sessionarchive.Record{
					Seq:      seq,
					TaskID:   lease.TaskID,
					Step:     0,
					Position: 0,
					Message:  taskstate.Message{Role: "user", Content: &goal},
				})
				continue
			}
			activeTail = append(activeTail, sessionarchive.Record{
				Seq:     seq,
				TaskID:  lease.TaskID,
				Missing: true,
			})
			gapMaxSeq = seq
		}
		if gapMaxSeq > 0 {
			newCommitted = wm.CommittedSeq + 1
			text := ColdTakeoverNoticeText
			rec := sessionarchive.Record{
				Seq:      newCommitted,
				TaskID:   lease.TaskID,
				Step:     nextCompleted,
				Position: 0,
				Message:  taskstate.Message{Role: "user", Content: &text},
			}
			activeTail = append(activeTail, rec)
			noticeRec = &rec
		}
		if err := a.files.ResetActive(lease.SessionID, activeTail); err != nil {
			return s, err
		}
	}

	// Build the clean, ready-to-run message slice directly (no special RecoveryNotice
	// or RecoveredMessages fields).
	var messages []taskstate.Message
	var seqs []int64
	if sysMsg != nil {
		messages = append(messages, *sysMsg)
		seqs = append(seqs, 0)
	}
	if summaryValid {
		c := s.EnsureContext()
		c.SessionManaged = true
		c.SessionVersion = wm.SummaryVersion
		c.CoveredThroughSeq = wm.SummaryCoveredSeq
		c.SessionSummary = wm.Summary
		c.PinnedGoal = s.FirstSeq > 0 && s.FirstSeq <= wm.SummaryCoveredSeq
		sumText := wm.Summary
		messages = append(messages, taskstate.Message{Role: "user", Content: &sumText})
		seqs = append(seqs, 0)
		if c.PinnedGoal {
			goalText := s.Goal
			messages = append(messages, taskstate.Message{Role: "user", Content: &goalText})
			seqs = append(seqs, 0)
		}
	} else if s.Context != nil && s.Context.SessionManaged {
		s.Context.SessionVersion = 0
		s.Context.CoveredThroughSeq = 0
		s.Context.SessionSummary = ""
		s.Context.PinnedGoal = false
	}
	if s.Context != nil && s.Context.PrunedToolThroughSeq > wm.ArchivedSeq {
		s.Context.PrunedToolThroughSeq = wm.ArchivedSeq
	}

	// Inherit archived prior-task tail (if any) when reconstructing from scratch.
	if _, priorTail, tailErr := a.db.SessionTailAfter(lease.TaskID, afterSeq); tailErr == nil && len(priorTail) > 0 {
		for _, item := range priorTail {
			messages = append(messages, item.Message)
			seqs = append(seqs, item.Seq)
		}
	}

	// Ensure task goal appears if it wasn't pinned above and wasn't archived.
	goalPinned := summaryValid && s.FirstSeq > 0 && s.FirstSeq <= wm.SummaryCoveredSeq
	goalInArchived := false
	for _, r := range archivedRecs {
		if r.Step == 0 && r.Position == 0 && r.Message.Role == "user" {
			goalInArchived = true
			break
		}
	}
	if !goalPinned && !goalInArchived && s.Goal != "" {
		goalText := s.Goal
		messages = append(messages, taskstate.Message{Role: "user", Content: &goalText})
		seqs = append(seqs, s.FirstSeq)
	}

	combined := make([]sessionarchive.Record, 0, len(archivedRecs)+len(unsealedSteer))
	combined = append(combined, archivedRecs...)
	combined = append(combined, unsealedSteer...)
	sort.Slice(combined, func(i, j int) bool { return combined[i].Seq < combined[j].Seq })

	messages, seqs = replayOrdered(messages, seqs, combined)
	if noticeRec != nil {
		messages = append(messages, noticeRec.Message)
		seqs = append(seqs, noticeRec.Seq)
	}

	s.Messages, s.MessageSeqs = messages, seqs
	if s.Goal == "" {
		s.Goal = lease.Goal
	}
	if s.CurrentStep != nil {
		s.CompletedSteps = nextCompleted
		s.CurrentStep = nil
	}
	if err := s.ValidateContext(); err != nil {
		return s, err
	}
	if err := a.db.CommitColdTakeover(ctx, lease, wm.CommittedSeq, wm.ArchivedSeq, gapMaxSeq, newCommitted, &s); err != nil && !(gapMaxSeq == 0 && errors.Is(err, sql.ErrNoRows)) {
		return s, err
	}
	return s, nil
}

func replayOrdered(base []taskstate.Message, baseSeqs []int64, records []sessionarchive.Record) ([]taskstate.Message, []int64) {
	messages := append([]taskstate.Message(nil), base...)
	seqs := append([]int64(nil), baseSeqs...)
	for _, line := range records {
		if line.Missing {
			messages, seqs = closedMessages(messages, seqs)
			continue
		}
		m := line.Message
		if m.Role == "tool" {
			if !matchesOpenCall(messages, m.ToolCallID) {
				continue
			}
		} else {
			messages, seqs = closedMessages(messages, seqs)
		}
		messages = append(messages, m)
		seqs = append(seqs, line.Seq)
	}
	return closedMessages(messages, seqs)
}

func matchesOpenCall(messages []taskstate.Message, id string) bool {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role == "tool" {
			if m.ToolCallID == id {
				return false
			}
			continue
		}
		for _, call := range m.ToolCalls {
			if call.ID == id {
				return true
			}
		}
		break
	}
	return false
}

// A recovered context must contain either a whole call/reply group or none of it.
func closedMessages(messages []taskstate.Message, seqs []int64) ([]taskstate.Message, []int64) {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role == "tool" {
			continue
		}
		if len(m.ToolCalls) > 0 {
			seen := make(map[string]bool, len(m.ToolCalls))
			for _, t := range messages[i+1:] {
				seen[t.ToolCallID] = true
			}
			for _, call := range m.ToolCalls {
				if !seen[call.ID] {
					return messages[:i], seqs[:i]
				}
			}
		}
		break
	}
	return messages, seqs
}
