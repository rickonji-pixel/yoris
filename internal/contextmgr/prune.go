package contextmgr

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// PrunePlan describes a single batched watermark advance for Layer 1
// programmatic tool-result folding. It is accepted only when folding stays
// strictly before the protected recent groups AND recovers enough headroom to
// avoid cache thrashing; otherwise callers escalate directly to Layer 2.
type PrunePlan struct {
	Before       int
	After        int
	ThroughSeq   int64
	ThroughStep  int
	GroupsFolded int
}

// ProjectMessages returns a deterministic wire view of messages where eligible
// role="tool" outputs at or before the current prune watermark are folded into
// compact stubs. Underlying messages and WAL records are never mutated.
func ProjectMessages(messages []taskstate.Message, seqs []int64, s *taskstate.State, cfg Config) []taskstate.Message {
	if s == nil || s.Context == nil || len(messages) == 0 {
		return messages
	}
	c := s.Context
	if c.SessionManaged && c.PrunedToolThroughSeq <= 0 {
		return messages
	}
	if !c.SessionManaged && c.PrunedToolThroughStep <= 0 {
		return messages
	}
	cfg, err := cfg.Defaults()
	if err != nil {
		return messages
	}
	return projectWithWatermark(messages, seqs, s, c.PrunedToolThroughSeq, c.PrunedToolThroughStep, cfg.PruneMinBytes)
}

func projectWithWatermark(messages []taskstate.Message, seqs []int64, s *taskstate.State, throughSeq int64, throughStep, minBytes int) []taskstate.Message {
	if len(messages) == 0 {
		return messages
	}
	sessionManaged := s != nil && s.Context != nil && s.Context.SessionManaged
	if sessionManaged && throughSeq <= 0 {
		return messages
	}
	if !sessionManaged && throughStep <= 0 {
		return messages
	}
	rawStart := 0
	archivedSteps := 0
	if !sessionManaged && s != nil {
		rawStart = s.RawStart()
		if s.Context != nil {
			archivedSteps = s.Context.ArchivedSteps
		}
	}

	var out []taskstate.Message
	calls := map[string]taskstate.ToolCall{}
	step := archivedSteps

	for i, m := range messages {
		if m.Role == "assistant" {
			if !sessionManaged && i >= rawStart {
				step++
			}
			for _, tc := range m.ToolCalls {
				calls[tc.ID] = tc
			}
			continue
		}
		if m.Role != "tool" || m.Content == nil || len(*m.Content) <= minBytes {
			continue
		}
		var seq int64
		if i < len(seqs) {
			seq = seqs[i]
		}
		eligible := false
		if sessionManaged {
			eligible = seq > 0 && seq <= throughSeq
		} else {
			eligible = step > archivedSteps && step <= throughStep
		}
		if !eligible {
			continue
		}
		folded := foldToolMessage(calls[m.ToolCallID], *m.Content, seq, minBytes)
		if folded == "" || len(folded) >= len(*m.Content) {
			continue
		}
		if out == nil {
			out = append([]taskstate.Message(nil), messages...)
		}
		text := folded
		out[i].Content = &text
	}
	if out == nil {
		return messages
	}
	return out
}

// PlanPrune evaluates whether advancing the programmatic prune watermark while
// keeping the last PruneKeepGroups untouched brings projected input tokens
// below (Trigger - PruneMinHeadroom). Returns nil when Layer 1 cannot provide
// sufficient headroom (caller should escalate immediately to Layer 2).
func PlanPrune(s *taskstate.State, groups []Group, groupBase int, tools []any, cfg Config) (*PrunePlan, error) {
	cfg, err := cfg.Defaults()
	if err != nil {
		return nil, err
	}
	scale := 1.0
	if s.Context != nil && s.Context.EstimateScale > 1 {
		scale = s.Context.EstimateScale
	}
	curWire := ProjectMessages(s.Messages, s.MessageSeqs, s, cfg)
	before := Estimate(curWire, tools, scale)
	trigger := int(float64(cfg.InputBudget) * cfg.Trigger)
	if before < trigger {
		return nil, nil
	}
	maxCutGroups := len(groups) - cfg.PruneKeepGroups
	if maxCutGroups <= 0 {
		return nil, nil
	}

	sessionManaged := s.Context != nil && s.Context.SessionManaged
	curSeq, curStep := int64(0), 0
	archivedSteps := 0
	if s.Context != nil {
		curSeq = s.Context.PrunedToolThroughSeq
		curStep = s.Context.PrunedToolThroughStep
		archivedSteps = s.Context.ArchivedSteps
	}

	watermarkFor := func(gIdx int) (int64, int, bool) {
		if sessionManaged {
			endIdx := groupBase + groups[gIdx].End - 1
			if endIdx < 0 || endIdx >= len(s.MessageSeqs) {
				return 0, 0, false
			}
			seq := s.MessageSeqs[endIdx]
			if seq <= curSeq {
				return 0, 0, false
			}
			return seq, 0, true
		}
		step := archivedSteps + gIdx + 1
		if step <= curStep {
			return 0, 0, false
		}
		return 0, step, true
	}

	maxSeq, maxStep, ok := watermarkFor(maxCutGroups - 1)
	if !ok {
		return nil, nil
	}
	ceiling := int(float64(cfg.InputBudget) * (cfg.Trigger - cfg.PruneMinHeadroom))
	target := int(float64(cfg.InputBudget) * cfg.PruneTarget)

	estimateAt := func(seq int64, step int) int {
		wire := projectWithWatermark(s.Messages, s.MessageSeqs, s, seq, step, cfg.PruneMinBytes)
		return Estimate(wire, tools, scale)
	}

	minPossible := estimateAt(maxSeq, maxStep)
	if minPossible > ceiling || minPossible >= before {
		// Cannot guarantee enough headroom while protecting recent groups;
		// escalate directly to Layer 2 without wasting a cache miss.
		return nil, nil
	}

	// Find earliest valid advance index in [0, maxCutGroups-1].
	firstValid := 0
	for firstValid < maxCutGroups {
		if _, _, valid := watermarkFor(firstValid); valid {
			break
		}
		firstValid++
	}
	if firstValid >= maxCutGroups {
		return nil, nil
	}

	// Binary search for earliest group cut reaching target (or fall back to
	// maxCutGroups-1 which is guaranteed <= ceiling).
	span := maxCutGroups - firstValid
	rel := sort.Search(span, func(k int) bool {
		seq, step, valid := watermarkFor(firstValid + k)
		if !valid {
			return false
		}
		return estimateAt(seq, step) <= target
	})
	chosen := firstValid + rel
	if chosen >= maxCutGroups {
		chosen = maxCutGroups - 1
	}
	seq, step, ok := watermarkFor(chosen)
	if !ok {
		return nil, nil
	}
	after := estimateAt(seq, step)
	if after > ceiling || after >= before {
		seq, step, after = maxSeq, maxStep, minPossible
		chosen = maxCutGroups - 1
	}
	return &PrunePlan{
		Before:       before,
		After:        after,
		ThroughSeq:   seq,
		ThroughStep:  step,
		GroupsFolded: chosen + 1,
	}, nil
}

func foldToolMessage(tc taskstate.ToolCall, raw string, seq int64, minBytes int) string {
	var resp tool.Response
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		if len(raw) <= minBytes {
			return ""
		}
		return fmt.Sprintf("[已折叠: tool_result (%dB)%s；预览: %s]", len(raw), seqTag(seq), clipUTF8(raw, 256))
	}

	// Hard protection: never fold safety/policy denials, unknown side effects, or permission grants.
	if resp.EffectsUnknown || tc.Function.Name == "builtin__request_permissions" {
		return ""
	}
	if resp.Error != nil && (resp.Error.Code == "EFFECTS_UNKNOWN" || resp.Error.Code == "USER_DENIED" || resp.Error.Code == "REVIEW_DENIED") {
		return ""
	}
	if resp.Source == "host" && !resp.OK {
		return ""
	}

	var args map[string]any
	if tc.Function.Arguments != "" {
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
	}
	var res map[string]any
	if len(resp.Result) > 0 {
		_ = json.Unmarshal(resp.Result, &res)
	}

	toolName := tc.Function.Name
	short := strings.TrimPrefix(toolName, "builtin__")
	if toolName == "" {
		toolName, short = "tool", "tool"
	}
	tag := seqTag(seq)

	switch toolName {
	case "builtin__read_file":
		if resp.OK {
			p := stringField(res, "path", stringField(args, "path", "?"))
			start := intField(res, "start_line")
			end := intField(res, "end_line")
			total := intField(res, "total_lines")
			if start > 0 && total > 0 {
				return fmt.Sprintf("[已折叠: read_file %s (第%d-%d/%d行, %dB)%s；如需细节可重新读取]", p, start, end, total, len(raw), tag)
			}
			return fmt.Sprintf("[已折叠: read_file %s (%dB)%s；如需细节可重新读取]", p, len(raw), tag)
		}
	case "builtin__grep", "builtin__find", "builtin__list":
		if resp.OK {
			p := stringField(args, "path", ".")
			q := stringField(args, "query", "")
			qTag := ""
			if q != "" {
				qTag = fmt.Sprintf(" query=%q", clipUTF8(q, 64))
			}
			cnt := intField(res, "count")
			if cnt == 0 {
				if arr, ok := res["results"].([]any); ok {
					cnt = len(arr)
				}
			}
			return fmt.Sprintf("[已折叠: %s %s%s (%d项, %dB)%s；如需细节可重新查询]", short, p, qTag, cnt, len(raw), tag)
		}
	case "builtin__exec_command", "builtin__poll_command":
		cmdText := clipUTF8(strings.TrimSpace(stringField(args, "command", "")), 80)
		cmdTag := ""
		if cmdText != "" {
			cmdTag = fmt.Sprintf(" %q", cmdText)
		}
		exitVal, hasExit := numberField(res, "exit_code")
		failed := !resp.OK || (hasExit && exitVal != 0)
		if !failed {
			return fmt.Sprintf("[已折叠: %s%s (exit=0, %dB)%s；原文已保留]", short, cmdTag, len(raw), tag)
		}
		output := stringField(res, "output", "")
		if output == "" && resp.Error != nil {
			output = resp.Error.Message
		}
		status := "error"
		if hasExit {
			status = fmt.Sprintf("exit=%d", exitVal)
		}
		tail := tailLines(output, 15, 1024)
		if tail != "" {
			return fmt.Sprintf("[已折叠失败输出: %s%s (%s, 原文%dB)%s，末尾输出:\n%s]", short, cmdTag, status, len(raw), tag, tail)
		}
		return fmt.Sprintf("[已折叠失败输出: %s%s (%s, 原文%dB)%s]", short, cmdTag, status, len(raw), tag)
	}

	if ext, _ := res["externalized"].(bool); ext {
		if oid := stringField(res, "object_id", ""); oid != "" {
			return fmt.Sprintf("[已折叠: %s (ok=%t, object_id=%s, %dB)%s；可用 builtin__task_history_read 回读]", toolName, resp.OK, oid, len(raw), tag)
		}
	}
	previewSrc := string(resp.Result)
	if !resp.OK && resp.Error != nil {
		previewSrc = resp.Error.Code + ": " + resp.Error.Message
	}
	return fmt.Sprintf("[已折叠: %s (ok=%t, %dB)%s；预览: %s]", toolName, resp.OK, len(raw), tag, clipUTF8(previewSrc, 256))
}

func seqTag(seq int64) string {
	if seq > 0 {
		return fmt.Sprintf(", seq=%d", seq)
	}
	return ""
}

func stringField(m map[string]any, key, fallback string) string {
	if m == nil {
		return fallback
	}
	if v, ok := m[key].(string); ok && v != "" {
		return v
	}
	return fallback
}

func intField(m map[string]any, key string) int {
	v, _ := numberField(m, key)
	return v
}

func numberField(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

func clipUTF8(s string, maxBytes int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

func tailLines(s string, maxLines, maxBytes int) string {
	s = strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	joined := strings.Join(lines, "\n")
	if len(joined) <= maxBytes {
		return joined
	}
	start := len(joined) - maxBytes
	for start < len(joined) && !utf8.RuneStart(joined[start]) {
		start++
	}
	return "..." + joined[start:]
}
