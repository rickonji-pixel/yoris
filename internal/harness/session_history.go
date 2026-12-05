package harness

import (
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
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
		c.SessionSummary = v.Summary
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
	budget := max(0, min(t.contextConfig.InputBudget/4, t.contextConfig.InputBudget-initial-4096))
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
				last := prior.Messages[len(prior.Messages)-1]
				if last.Role == "assistant" && last.Content != nil {
					answer = *last.Content
				}
			}
		}
		if strings.TrimSpace(question) == "" || strings.TrimSpace(answer) == "" {
			continue
		}
		pair := []Message{textMessage("user", question), textMessage("assistant", answer)}
		cost := contextmgr.Estimate(pair, nil, 1)
		if cost > budget {
			break
		}
		budget -= cost
		history = append(pair, history...)
	}
	return history, nil, nil
}
