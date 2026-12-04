package taskdb

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// ReplayArchivedTask reads all archived records belonging to task with Seq > afterSeq
// from session_segments (local sealed cache first, COS fallback).
func (d *DB) ReplayArchivedTask(ctx context.Context, session, task string, afterSeq int64) ([]sessionarchive.Record, error) {
	if d.reader == nil {
		return nil, fmt.Errorf("archive reader is not configured")
	}
	segs, err := d.ArchiveSegments(ctx, session, afterSeq)
	if err != nil {
		return nil, err
	}
	var out []sessionarchive.Record
	for _, seg := range segs {
		recs, err := d.reader.ReadSegment(ctx, session, seg)
		if err != nil {
			return nil, fmt.Errorf("reading session %s segment %d: %w", session, seg.First, err)
		}
		for _, r := range recs {
			if r.Seq > afterSeq && r.TaskID == task {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// UnsealedConsumedSteering loads consumed user steering messages whose
// applied_seq > afterSeq (i.e. not yet sealed into session_segments). Because
// steering inputs are published to COS before admission, missing/corrupt bodies
// return ErrPublishedContentUnavailable rather than becoming recovery gaps.
func (d *DB) UnsealedConsumedSteering(ctx context.Context, task string, afterSeq int64) ([]sessionarchive.Record, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT applied_seq,step_no,payload FROM control_requests
		 WHERE task_id=? AND kind='steer' AND applied=1 AND applied_seq>?
		 ORDER BY applied_seq`, task, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionarchive.Record
	idx := 0
	for rows.Next() {
		var seq int64
		var stepNo int
		var payload []byte
		if err = rows.Scan(&seq, &stepNo, &payload); err != nil {
			return nil, err
		}
		text, err := d.steeringText(ctx, payload)
		if err != nil {
			return nil, err
		}
		idx++
		out = append(out, sessionarchive.Record{
			Seq:      seq,
			TaskID:   task,
			Step:     stepNo,
			Position: -idx,
			Message:  taskstate.Message{Role: "user", Content: &text},
		})
	}
	return out, rows.Err()
}

// HasClosedStepEvidence checks archived session segments starting at minSeq
// (covering every step > afterStep and <= throughStep for task) to verify that
// every intervening step has a complete assistant tool_calls batch and matching
// non-unknown tool receipts.
func (d *DB) HasClosedStepEvidence(ctx context.Context, session, task string, afterStep, throughStep int, minSeq int64) (bool, error) {
	if throughStep <= afterStep {
		return true, nil
	}
	if d.reader == nil {
		return false, nil
	}
	after := max(minSeq-1, int64(0))
	segs, err := d.ArchiveSegments(ctx, session, after)
	if err != nil {
		return false, err
	}
	var records []sessionarchive.Record
	for _, seg := range segs {
		recs, err := d.reader.ReadSegment(ctx, session, seg)
		if err != nil {
			return false, err
		}
		for _, r := range recs {
			if r.TaskID == task && r.Step > afterStep && r.Step <= throughStep && r.Position >= 0 {
				if r.Missing {
					return false, nil
				}
				records = append(records, r)
			}
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Step != records[j].Step {
			return records[i].Step < records[j].Step
		}
		return records[i].Position < records[j].Position
	})
	step := afterStep
	var calls []taskstate.ToolCall
	answered := 0
	for _, r := range records {
		m := r.Message
		if r.Step != step {
			if r.Step != step+1 || answered != len(calls) || r.Position != 0 || m.Role != "assistant" {
				return false, nil
			}
			step, calls, answered = r.Step, m.ToolCalls, 0
			seen := make(map[string]bool, len(calls))
			for _, call := range calls {
				if call.ID == "" || seen[call.ID] {
					return false, nil
				}
				seen[call.ID] = true
			}
			continue
		}
		if r.Position != answered+1 || answered >= len(calls) || m.Role != "tool" || m.ToolCallID != calls[answered].ID || m.Content == nil {
			return false, nil
		}
		var result tool.Response
		if json.Unmarshal([]byte(*m.Content), &result) != nil || result.CallID != m.ToolCallID || result.EffectsUnknown || !result.OK && result.Error == nil {
			return false, nil
		}
		answered++
	}
	return step == throughStep && answered == len(calls), nil
}
