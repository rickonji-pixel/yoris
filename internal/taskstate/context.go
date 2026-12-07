package taskstate

import (
	"fmt"
	"regexp"
	"strings"
)

// Context records indices/counters, never a second copy of the summary text.
// The stable prefix is system, optional prior user/assistant pairs, current goal.
// A compacted context adds a frozen memory view and summary before native history.
type Context struct {
	SessionManaged        bool    `json:"session_managed,omitempty"`
	PinnedGoal            bool    `json:"pinned_goal,omitempty"`
	SessionVersion        int     `json:"session_version,omitempty"`
	CoveredThroughSeq     int64   `json:"covered_through_seq,omitempty"`
	SessionSummary        string  `json:"session_summary,omitempty"`
	PrunedToolThroughSeq  int64   `json:"pruned_tool_through_seq,omitempty"`
	PrunedToolThroughStep int     `json:"pruned_tool_through_step,omitempty"`
	PruneCount            int     `json:"prune_count,omitempty"`
	Compactions           int     `json:"compactions"`
	ArchivedSteps         int     `json:"archived_steps"`
	SummaryCalls          int     `json:"summary_calls"`
	EstimateScale         float64 `json:"estimate_scale,omitempty"`
	PromptTokens          int     `json:"last_prompt_tokens,omitempty"`
	InputEstimate         int     `json:"last_input_estimate,omitempty"`
}

type Artifact struct {
	ID          string `json:"id"`
	Location    string `json:"location"`
	Description string `json:"description"`
	SourceCall  string `json:"source_call,omitempty"`
}
type Memory struct {
	Notes     string     `json:"notes,omitempty"`
	Artifacts []Artifact `json:"artifacts,omitempty"`
}
type Object struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // history or tool_result
	Size int    `json:"bytes"`
}
type History struct {
	ObjectID  string `json:"object_id"`
	FirstStep int    `json:"first_step"`
	LastStep  int    `json:"last_step"`
}
type HistoryBlock struct {
	TaskID    string    `json:"task_id"`
	FirstStep int       `json:"first_step"`
	LastStep  int       `json:"last_step"`
	Messages  []Message `json:"messages"`
}

var ObjectID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *State) PrefixSize() int { return 2 + s.PriorMessages }
func (s *State) RawStart() int {
	if s.Context != nil && s.Context.Compactions > 0 {
		return s.PrefixSize() + 2
	}
	return s.PrefixSize()
}
func (s *State) EnsureContext() *Context {
	if s.Context == nil {
		s.Context = &Context{EstimateScale: 1}
	}
	return s.Context
}
func (s *State) FindObject(id string) (Object, bool) {
	for _, o := range s.Objects {
		if o.ID == id {
			return o, true
		}
	}
	return Object{}, false
}
func (s *State) AddObject(o Object) {
	if _, exists := s.FindObject(o.ID); !exists {
		s.Objects = append(s.Objects, o)
	}
}

const MaxNotesBytes = 12 * 1024
const MaxArtifacts = 4096

// Registration stores references, never opens or grants access to a location.
func (m *Memory) Register(location, description, call string) (Artifact, error) {
	if strings.TrimSpace(location) == "" || len(location) > 4096 || len(description) > 2048 {
		return Artifact{}, fmt.Errorf("artifact location/description is empty or too long")
	}
	id := "f_" + Hash([]byte(location))[:24]
	for i, a := range m.Artifacts {
		if a.ID == id {
			if description != "" {
				m.Artifacts[i].Description = description
			}
			return m.Artifacts[i], nil
		}
	}
	if len(m.Artifacts) >= MaxArtifacts {
		return Artifact{}, fmt.Errorf("artifact registry limit reached")
	}
	a := Artifact{ID: id, Location: location, Description: description, SourceCall: call}
	m.Artifacts = append(m.Artifacts, a)
	return a, nil
}

func (s *State) ValidateContext() error {
	if s.PriorMessages < 0 || s.PriorMessages > 8 || s.PriorMessages%2 != 0 {
		return fmt.Errorf("invalid prior conversation count")
	}
	if s.PriorMessages > 0 {
		if len(s.Messages) < s.PrefixSize() || s.Messages[0].Role != "system" || s.Messages[s.PrefixSize()-1].Role != "user" {
			return fmt.Errorf("invalid conversation prefix")
		}
		for i, m := range s.Messages[1 : s.PrefixSize()-1] {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			if m.Role != role || m.Content == nil || len(m.ToolCalls) != 0 {
				return fmt.Errorf("invalid prior conversation message")
			}
		}
	}
	if len(s.Memory.Notes) > MaxNotesBytes || len(s.Memory.Artifacts) > MaxArtifacts {
		return fmt.Errorf("task memory exceeds limit")
	}
	seen := map[string]bool{}
	for _, o := range s.Objects {
		if !ObjectID.MatchString(o.ID) || seen[o.ID] || o.Size < 1 || o.Size > MaxBytes || (o.Kind != "history" && o.Kind != "tool_result") {
			return fmt.Errorf("invalid task object reference")
		}
		seen[o.ID] = true
	}
	last := 0
	for _, h := range s.History {
		o, exists := s.FindObject(h.ObjectID)
		if !exists || o.Kind != "history" || h.FirstStep != last+1 || h.LastStep < h.FirstStep || h.LastStep > s.CompletedSteps {
			return fmt.Errorf("invalid history coverage")
		}
		last = h.LastStep
	}
	if s.Context != nil {
		c := s.Context
		if c.SessionManaged {
			if c.SessionVersion < 0 || c.CoveredThroughSeq < 0 || (c.SessionVersion == 0) != (c.CoveredThroughSeq == 0) || c.SessionVersion == 0 && c.PinnedGoal {
				return fmt.Errorf("invalid session summary boundary")
			}
			if c.SessionVersion > 0 {
				if c.SessionSummary == "" || len(s.Messages) < 2 || s.Messages[0].Role != "system" || s.Messages[1].Role != "user" || s.Messages[1].Content == nil || *s.Messages[1].Content != c.SessionSummary {
					return fmt.Errorf("session summary differs from frozen model input")
				}
				if c.PinnedGoal && (len(s.Messages) < 3 || s.Messages[2].Role != "user" || s.Messages[2].Content == nil || *s.Messages[2].Content != s.Goal) {
					return fmt.Errorf("session context lost pinned task goal")
				}
			}
		}
		if c.Compactions < 0 || c.SummaryCalls < 0 || c.EstimateScale < 0 || c.EstimateScale > 64 || c.ArchivedSteps != last || c.Compactions != len(s.History) {
			return fmt.Errorf("invalid context metadata")
		}
		p := s.PrefixSize()
		if c.Compactions > 0 && (len(s.Messages) < p+2 || s.Messages[0].Role != "system" || s.Messages[p-1].Role != "user" || s.Messages[p].Role != "user" || s.Messages[p+1].Role != "user" || s.Messages[p+1].Content == nil || s.Messages[p].Content == nil) {
			return fmt.Errorf("invalid compacted context prefix")
		}
	} else if last != 0 {
		return fmt.Errorf("history missing context metadata")
	}
	if s.Version == 2 && (s.Context != nil || len(s.Objects) != 0 || len(s.Memory.Artifacts) != 0 || s.Memory.Notes != "") {
		return fmt.Errorf("v3 context fields require schema version 3")
	}
	return nil
}
