package sessionpersist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
	ref, err := a.db.ArchiveSnapshot(ctx, lease.SessionID)
	if err != nil {
		return s, err
	}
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
	// Losing model text cannot turn a recorded dispatch into another dispatch.
	// The SQL control record survives independently of the original tool output.
	risky := s.LastEffectStep == nil && s.Calls > 0 || s.LastEffectStep != nil && *s.LastEffectStep > snap.CompletedSteps
	if p := s.CurrentStep; p != nil {
		for _, c := range p.Calls {
			if c.Status != "pending" && c.Semantics != "no_effect" {
				risky = true
			}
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
	controls, err := a.db.Controls(s.ID)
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
	messages, err := a.replaySealed(ctx, lease, ref.Through, snap.Messages)
	if err != nil {
		return s, err
	}
	if err := a.db.MarkUnavailableTail(ctx, lease); err != nil {
		return s, err
	}
	if err := a.db.RestoreSessionView(ctx, lease, ref, sessionContext); err != nil {
		return s, err
	}
	s.Messages = messages
	if len(snap.Messages) == 0 {
		// The harness still has to install its system prompt, session prefix and
		// original goal. Append the verified suffix only after that entry point.
		s.Messages, s.RecoveredMessages = nil, messages
	}
	s.Context, s.Memory, s.PriorMessages = snap.Context, snap.Memory, snap.PriorMessages
	s.Objects, s.History = snap.Objects, snap.History
	if s.Goal == "" {
		s.Goal = lease.Goal
	}
	if s.CurrentStep != nil {
		// Allocate a fresh step number for replanning. Old message coordinates
		// and any known read-only results keep their original identity.
		s.CompletedSteps = max(s.CompletedSteps, s.CurrentStep.Number)
		s.CurrentStep = nil
	}
	s.RecoveryNotice = "运行节点发生切换，最近一段尚未归档的对话原文无法取回。请依据当前可见记录继续任务，缺失部分的分析或工具结果不能当作已知事实。"
	return s, s.ValidateContext()
}

func (a *Archiver) replaySealed(ctx context.Context, lease taskdb.Lease, after int64, messages []taskstate.Message) ([]taskstate.Message, error) {
	havePrefix := len(messages) != 0
	segments, err := a.db.ArchivedTaskSegments(ctx, lease.SessionID, lease.TaskID, after)
	if err != nil {
		return nil, err
	}
	for _, seg := range segments {
		lines, err := a.files.ReadSegment(ctx, lease.SessionID, seg)
		if err != nil {
			return nil, err
		}
		for _, line := range lines {
			if line.TaskID != lease.TaskID || line.Seq <= after {
				continue
			}
			if line.MissingSHA != "" {
				messages = closedMessages(messages)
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
				messages = closedMessages(messages)
			}
			messages = append(messages, m)
		}
	}
	return closedMessages(messages), nil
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
func closedMessages(messages []taskstate.Message) []taskstate.Message {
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
					return messages[:i]
				}
			}
		}
		break
	}
	return messages
}
