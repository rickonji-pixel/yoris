package harness

import (
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// Freeze a few completed turns into the first durable model context. Prior
// tool calls, model reasoning, host permissions and unrelated sessions stay out.
// In MySQL mode, returns parallel log sequence numbers (0 for synthetic summary
// prefix messages, >0 for session log messages).
func (t *TaskStore) priorConversation(store *Store, base []Message, tools []any) ([]Message, []int64, error) {
	if t.DB.IsMySQL() {
		v, tail, err := t.DB.SessionTail(t.State.ID)
		if err != nil {
			return nil, nil, err
		}
		c := t.State.EnsureContext()
		c.SessionManaged, c.SessionVersion, c.CoveredThroughSeq = true, v.Version, v.CoveredThroughSeq
		c.SessionSummary, c.SessionMemory = v.Summary, v.MemoryView
		messages := sessionSummaryPrefix(&t.State)
		seqs := make([]int64, len(messages))
		for _, row := range tail {
			messages = append(messages, row.Message)
			seqs = append(seqs, row.Seq)
		}
		return messages, seqs, nil
	}
	rows, err := t.DB.OlderCompleted(t.State.ID)
	if err != nil {
		return nil, nil, err
	}
	var history []Message
	initial := contextmgr.Estimate(base, tools, 1)
	// Reserve room for the current task's tool loop, including tiny test budgets.
	budget := min(4096, t.contextConfig.InputBudget/4, t.contextConfig.InputBudget-initial)
	for _, row := range rows {
		question, answer := row.Question, row.Answer
		if !t.DB.IsMySQL() {
			var prior TaskState
			prior, err = loadTask(store, row.ID, t.DB, t.Archive, false)
			if err != nil {
				return nil, nil, err
			}
			question = prior.Goal
			if len(prior.Messages) > 0 {
				m := prior.Messages[len(prior.Messages)-1]
				if m.Role == "assistant" && len(m.ToolCalls) == 0 && m.Content != nil {
					answer = *m.Content
				}
			}
		}
		if answer == "" {
			continue
		}
		// Older Web checkpoints appended this host-generated suffix to the user goal.
		if !t.DB.IsMySQL() && strings.HasSuffix(question, "This context is not an additional task.]") {
			if cut := strings.LastIndex(question, "\n\n[Host runtime context:"); cut >= 0 {
				question = question[:cut]
			}
		}
		pair := []Message{textMessage("user", toolspec.Preview(question, 512)), textMessage("assistant", toolspec.Preview(answer, 1024))}
		cost := contextmgr.Estimate(pair, nil, 1)
		if cost > budget {
			break
		}
		budget -= cost
		history = append(pair, history...)
	}
	return history, nil, nil
}
