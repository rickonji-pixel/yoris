// Package taskstate defines the single durable task snapshot, independent of orchestration.
package taskstate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/filecommit"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

var ValidID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

const MaxBytes = 64 * 1024 * 1024

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}
type Message struct {
	Role             string          `json:"role"`
	Content          *string         `json:"content"`
	ToolCalls        []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	Reasoning        string          `json:"reasoning,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ReasoningDetails json.RawMessage `json:"reasoning_details,omitempty"`
}
type Call struct {
	ID         string            `json:"call_id"`
	Tool       string            `json:"tool"`
	Arguments  json.RawMessage   `json:"arguments"`
	Status     string            `json:"status"`
	Identity   string            `json:"identity,omitempty"`
	Invocation *tool.Invocation  `json:"invocation,omitempty"`
	Semantics  string            `json:"execution_semantics,omitempty"`
	Result     *tool.Response    `json:"result,omitempty"`
	Attempts   int               `json:"attempts"`
	Recovery   []json.RawMessage `json:"recovery,omitempty"`
}
type Step struct {
	Number         int            `json:"number"`
	Phase          string         `json:"phase"`
	AssistantIndex int            `json:"assistant_message_index"`
	Calls          []Call         `json:"calls,omitempty"`
	RecoveryProbe  *RecoveryProbe `json:"recovery_probe,omitempty"`
}

// One observation at a time, journaled separately from the original model batch.
type RecoveryProbe struct {
	ParentCallID string `json:"parent_call_id"`
	Call         Call   `json:"call"`
}
type State struct {
	AppliedRecoveryID string          `json:"-"`
	SteeringIDs       []string        `json:"-"`
	MessageSeqs       []int64         `json:"-"` // parallel to Messages in MySQL v6: >0 is session log seq, 0 is synthetic
	RecoveredSeqs     []int64         `json:"-"` // parallel to RecoveredMessages
	FirstSeq          int64           `json:"-"` // first session log seq assigned to this task (0 before start)
	Version           int             `json:"schema_version"`
	Revision          int64           `json:"revision"`
	ID                string          `json:"task_id"`
	SessionID         string          `json:"session_id"`
	Goal              string          `json:"goal"`
	Signature         string          `json:"environment_signature"`
	Status            string          `json:"status"`
	PauseReason       string          `json:"pause_reason,omitempty"`
	Error             string          `json:"error,omitempty"`
	PriorMessages     int             `json:"prior_messages,omitempty"` // bounded earlier user/assistant pairs in the stable prefix
	Messages          []Message       `json:"messages"`
	Context           *Context        `json:"context,omitempty"`
	Memory            Memory          `json:"task_memory,omitempty"`
	Objects           []Object        `json:"objects,omitempty"`
	History           []History       `json:"history_segments,omitempty"`
	CurrentStep       *Step           `json:"current_step"`
	CompletedSteps    int             `json:"completed_steps"`
	RecoveredMessages []Message       `json:"-"`                          // verified suffix while the system prompt is being reconstructed
	LastEffectStep    *int            `json:"last_effect_step,omitempty"` // nil predates tracking or no dispatch has happened
	RecoveryNotice    string          `json:"-"`                          // inserted once into the next model input after cold-tail loss
	Calls             int             `json:"tool_calls"`
	Successful        int             `json:"successful_calls"`
	ModelCalls        int             `json:"model_calls"`
	Denied            map[string]bool `json:"denied,omitempty"`
	Uncertain         map[string]bool `json:"uncertain,omitempty"`
	Updated           time.Time       `json:"updated"`
}

func (s *State) Call(id string) *Call {
	if s.CurrentStep != nil {
		for i := range s.CurrentStep.Calls {
			if s.CurrentStep.Calls[i].ID == id {
				return &s.CurrentStep.Calls[i]
			}
		}
		if p := s.CurrentStep.RecoveryProbe; p != nil && p.Call.ID == id {
			return &p.Call
		}
	}
	return nil
}
func (s *State) Blocked() bool {
	if s.CurrentStep != nil {
		for _, c := range s.CurrentStep.Calls {
			if c.Status == "inflight" {
				return true
			}
		}
	}
	return false
}
func Hash(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func Read(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("checkpoint too large")
	}
	return b, e
}
func Decode(b []byte, id string) (State, error) {
	var s State
	e := tool.DecodeStrict(b, &s)
	if e != nil {
		return s, e
	}
	if (s.Version != 2 && s.Version != 3) || s.ID != id || !ValidID.MatchString(id) {
		return s, fmt.Errorf("incompatible checkpoint: legacy v1 requires explicit migration, never auto replay")
	}
	if !ValidID.MatchString(s.SessionID) || s.Revision < 0 || s.CompletedSteps < 0 || s.ModelCalls < 0 || s.Calls < 0 || s.Successful < 0 || s.Successful > s.Calls {
		return s, fmt.Errorf("invalid checkpoint metadata")
	}
	switch s.Status {
	case "queued", "running", "paused", "completed", "failed", "cancelled":
	default:
		return s, fmt.Errorf("invalid task status")
	}
	if s.CurrentStep != nil {
		step := s.CurrentStep
		if step.Number != s.CompletedSteps+1 || (step.Phase != "model" && step.Phase != "tools") {
			return s, fmt.Errorf("invalid current step")
		}
		seen := map[string]bool{}
		for _, c := range step.Calls {
			if c.ID == "" || seen[c.ID] {
				return s, fmt.Errorf("invalid duplicate call ID")
			}
			seen[c.ID] = true
			switch c.Status {
			case "pending", "inflight":
			case "done":
				if c.Result == nil {
					return s, fmt.Errorf("done call missing result")
				}
			default:
				return s, fmt.Errorf("invalid call status")
			}
		}
		if p := step.RecoveryProbe; p != nil {
			parent := s.Call(p.ParentCallID)
			if p.Call.ID == "" || seen[p.Call.ID] || parent == nil || parent.Status != "inflight" || p.ParentCallID == p.Call.ID || !json.Valid(p.Call.Arguments) {
				return s, fmt.Errorf("invalid recovery probe binding")
			}
			if p.Call.Status != "pending" && p.Call.Status != "inflight" && p.Call.Status != "done" || p.Call.Status == "done" && p.Call.Result == nil {
				return s, fmt.Errorf("invalid recovery probe state")
			}
		}
	}
	if s.Denied == nil {
		s.Denied = map[string]bool{}
	}
	if s.Uncertain == nil {
		s.Uncertain = map[string]bool{}
	}
	if err := s.ValidateContext(); err != nil {
		return s, err
	}
	return s, nil
}

// JournalArguments keeps model input that can be embedded in a checkpoint.
// Keep the original wire string in the assistant message even when it was
// malformed, so the runtime can return an ordinary invalid-arguments result.
func JournalArguments(wire string) json.RawMessage {
	raw := json.RawMessage(wire)
	var value json.RawMessage
	if err := tool.DecodeStrict(raw, &value); err != nil {
		return json.RawMessage("null")
	}
	return raw
}

// ValidateResume verifies the protocol reference before Agent indexes the saved assistant batch.
func (s *State) ValidateResume() error {
	if s.CurrentStep == nil || s.CurrentStep.Phase != "tools" {
		return nil
	}
	step := s.CurrentStep
	if step.AssistantIndex < 0 || step.AssistantIndex >= len(s.Messages) {
		return fmt.Errorf("checkpoint assistant reference is out of range")
	}
	m := s.Messages[step.AssistantIndex]
	if m.Role != "assistant" || len(m.ToolCalls) != len(step.Calls) {
		return fmt.Errorf("checkpoint tool batch mismatch")
	}
	for i, c := range step.Calls {
		tc := m.ToolCalls[i]
		if tc.ID != c.ID || tc.Function.Name != c.Tool {
			return fmt.Errorf("checkpoint call binding mismatch")
		}
		// DecodeStrict keeps integer identifiers exact and ignores JSON object
		// member order, including old checkpoints that reserialized arguments.
		var want, got any
		if err := tool.DecodeStrict([]byte(tc.Function.Arguments), &want); err != nil {
			want = nil // malformed model input was journaled as null
		}
		if err := tool.DecodeStrict(c.Arguments, &got); err != nil || !reflect.DeepEqual(want, got) {
			return fmt.Errorf("checkpoint call arguments differ from model batch")
		}
		if c.Status == "done" {
			found := false
			for _, result := range s.Messages[step.AssistantIndex+1:] {
				if result.Role == "tool" && result.ToolCallID == c.ID {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("completed call has no protocol result")
			}
		}
	}
	return nil
}
func AtomicWrite(path string, b []byte) error {
	if len(b) > MaxBytes {
		return fmt.Errorf("checkpoint too large")
	}
	dir := filepath.Dir(path)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".state-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return filecommit.Replace(f.Name(), path)
}
func Save(path string, s *State) error {
	s.Revision++
	s.Updated = time.Now().UTC()
	b, e := json.Marshal(s)
	if e != nil {
		return e
	}
	return AtomicWrite(path, b)
}
