package sessionpersist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// RecoverLeased is the executing worker's takeover path. Inspectors cannot mark
// an unarchived range unavailable or move a task into a recovery pause.
func (a *Archiver) RecoverLeased(ctx context.Context, lease taskdb.Lease) (taskstate.State, error) {
	s, err := LoadCheckpoint(a.files.Root, a.files.Prefix, lease.TaskID, a.db, a.files.Store)
	if !errors.Is(err, sessionarchive.ErrContentUnavailable) {
		return s, err
	}
	if e := a.db.CheckLease(ctx, lease); e != nil {
		return s, e
	}
	s, err = a.db.RecoveryControl(lease.TaskID)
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
	ref := wm.Snapshot
	var snap sessionSnapshot
	var sessionContext *taskstate.Context
	if ref.Object.Key != "" {
		payload, err := a.files.ReadSnapshot(ctx, lease.SessionID, ref.Object)
		if err != nil {
			return s, err
		}
		var archived sessionSnapshot
		if err := json.Unmarshal(payload, &archived); err != nil || archived.Session != lease.SessionID || archived.Task != ref.TaskID || archived.Revision != ref.Revision || archived.Through != ref.Through {
			return s, fmt.Errorf("invalid archive recovery snapshot")
		}
		sessionContext = archived.Context
		if archived.Task == lease.TaskID {
			snap = archived
		}
	}

	minEvidenceSeq := s.FirstSeq
	if snap.Task == lease.TaskID && snap.NextStepSeq > 0 {
		minEvidenceSeq = snap.NextStepSeq
	}
	if minEvidenceSeq <= 0 {
		minEvidenceSeq = 1
	}

	// Losing model text cannot turn a recorded dispatch into another dispatch.
	// The SQL control record survives independently of the original tool output.
	risky := s.LastEffectStep == nil && s.Calls > 0
	if s.LastEffectStep != nil && *s.LastEffectStep > snap.CompletedSteps {
		closed, err := a.db.HasClosedStepEvidence(ctx, lease.SessionID, lease.TaskID, snap.CompletedSteps, *s.LastEffectStep, minEvidenceSeq)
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
		risky = risky || p.RecoveryProbe != nil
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
		if !c.Applied && (c.Kind == "approval" || c.Kind == "recovery") {
			const reason = "任务已暂停：未完成的审批或恢复决定绑定了缺少原文的调用。恢复原持久卷后可重试；原卷永久丢失时，请核对外部执行结果并终止本任务。"
			if err := a.db.PauseLeaseForEvidence(ctx, lease, reason); err != nil {
				return s, err
			}
			return s, errors.New(reason)
		}
	}

	// Load archived records after ref.Through and any unsealed consumed steering
	// (published to COS before admission).
	archivedRecs, err := a.db.ReplayArchivedTask(ctx, lease.SessionID, lease.TaskID, ref.Through)
	if err != nil {
		return s, err
	}
	unsealedSteer, err := a.db.UnsealedConsumedSteering(ctx, lease.TaskID, max(ref.Through, wm.ArchivedSeq))
	if err != nil {
		return s, err
	}

	// Materialize a contiguous active.jsonl covering (ArchivedSeq, CommittedSeq]
	// with recovered goal/steering records and explicit gap markers for lost lines,
	// so future segment sealing and WriteSessionLog stay gap-free.
	var gapMaxSeq int64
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
		if err := a.files.ResetActive(lease.SessionID, activeTail); err != nil {
			return s, err
		}
	}

	// Merge archived records after ref.Through and unsealed steering in seq order.
	combined := make([]sessionarchive.Record, 0, len(archivedRecs)+len(unsealedSteer))
	combined = append(combined, archivedRecs...)
	combined = append(combined, unsealedSteer...)
	sort.Slice(combined, func(i, j int) bool { return combined[i].Seq < combined[j].Seq })

	snapSeqs := make([]int64, len(snap.Messages))
	copy(snapSeqs, snap.MessageSeqs)
	messages, seqs := replayOrdered(snap.Messages, snapSeqs, combined)

	if err := a.db.MarkUnavailableTail(ctx, lease, gapMaxSeq); err != nil && !(gapMaxSeq == 0 && errors.Is(err, sql.ErrNoRows)) {
		return s, err
	}
	if err := a.db.RestoreSessionView(ctx, lease, ref, sessionContext); err != nil {
		return s, err
	}

	s.Messages, s.MessageSeqs = messages, seqs
	if len(snap.Messages) == 0 {
		// Harness installs system prompt, prior session history and original goal
		// before appending the verified recovered suffix.
		s.Messages, s.MessageSeqs = nil, nil
		s.RecoveredMessages, s.RecoveredSeqs = messages, seqs
	}
	s.Context, s.Memory, s.PriorMessages = snap.Context, snap.Memory, snap.PriorMessages
	s.Objects, s.History = snap.Objects, snap.History
	if s.Goal == "" {
		s.Goal = lease.Goal
	}
	if s.CurrentStep != nil {
		s.CompletedSteps = max(s.CompletedSteps, s.CurrentStep.Number)
		s.CurrentStep = nil
	}
	s.RecoveryNotice = "运行节点发生切换，最近一段尚未归档的对话原文无法取回。请依据当前可见记录继续任务，缺失部分的分析或工具结果不能当作已知事实。"
	return s, s.ValidateContext()
}

func replayOrdered(base []taskstate.Message, baseSeqs []int64, records []sessionarchive.Record) ([]taskstate.Message, []int64) {
	havePrefix := len(base) != 0
	messages := append([]taskstate.Message(nil), base...)
	seqs := append([]int64(nil), baseSeqs...)
	for _, line := range records {
		if line.Missing {
			messages, seqs = closedMessages(messages, seqs)
			continue
		}
		m := line.Message
		if !havePrefix && line.Step == 0 && line.Position == 0 && m.Role == "user" {
			continue
		}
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

// A timer snapshot may end inside a parallel tool batch. A replayed input must
// contain either the whole call/reply group or none of it.
func closedMessages(messages []taskstate.Message, seqs []int64) ([]taskstate.Message, []int64) {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role == "tool" {
			continue
		}
		if len(m.ToolCalls) > 0 {
			replied := make(map[string]bool)
			for _, r := range messages[i+1:] {
				replied[r.ToolCallID] = true
			}
			for _, c := range m.ToolCalls {
				if !replied[c.ID] {
					return messages[:i], seqs[:i]
				}
			}
		}
		break
	}
	return messages, seqs
}
