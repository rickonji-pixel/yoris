package harness

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

const maxModelResponseBytes = 4 * 1024 * 1024

// streamDelta 只解析需要聚合的字段；工具参数是 JSON 文本分片，不能提前执行。
type streamDelta struct {
	Role             string            `json:"role"`
	Content          *string           `json:"content"`
	Reasoning        string            `json:"reasoning"`
	ReasoningContent string            `json:"reasoning_content"`
	ReasoningDetails []json.RawMessage `json:"reasoning_details"`
	ToolCalls        []struct {
		Index    *int         `json:"index"`
		ID       string       `json:"id"`
		Type     string       `json:"type"`
		Function FunctionCall `json:"function"`
	} `json:"tool_calls"`
}

type streamChunk struct {
	Usage   *ModelUsage `json:"usage"`
	Choices []struct {
		Index        int         `json:"index"`
		Delta        streamDelta `json:"delta"`
		FinishReason *string     `json:"finish_reason"`
	} `json:"choices"`
	Error *APIError `json:"error"`
}

// readCompletionStream 读取 SSE（服务端事件流），只向展示层发正文。
// 收到正常 finish_reason 和 [DONE] 后才返回可用于下一 step 的完整消息。
func readCompletionStream(body io.Reader, onText func(string)) (Message, error) {
	return readCompletionStreamUsage(body, onText, nil)
}
func readCompletionStreamUsage(body io.Reader, onText func(string), onUsage func(ModelUsage)) (Message, error) {
	limited := &io.LimitedReader{R: body, N: maxModelResponseBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), maxModelResponseBytes+1)
	var message Message
	var content, reasoning, reasoningContent strings.Builder
	var details []json.RawMessage
	calls := map[int]*ToolCall{}
	finish := ""
	hasContent := false
	firstLine := true
	var data []string

	for scanner.Scan() {
		if limited.N == 0 {
			return Message{}, fmt.Errorf("model response too large")
		}
		line := scanner.Text()
		if firstLine {
			line = strings.TrimPrefix(line, "\ufeff")
			firstLine = false
		}
		if line != "" {
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			} else if line == "data" {
				data = append(data, "")
			}
			// SSE 注释、event、id 等元数据不是模型 JSON。
			continue
		}
		if len(data) == 0 {
			continue
		}
		payload := strings.Join(data, "\n")
		data = nil
		if payload == "[DONE]" {
			message.Reasoning = reasoning.String()
			message.ReasoningContent = reasoningContent.String()
			if hasContent {
				text := content.String()
				message.Content = &text
			}
			if len(details) > 0 {
				message.ReasoningDetails, _ = json.Marshal(details)
			}
			indices := make([]int, 0, len(calls))
			for index := range calls {
				indices = append(indices, index)
			}
			sort.Ints(indices)
			for position, index := range indices {
				if position != index {
					return Message{}, fmt.Errorf("non-contiguous streamed tool indices")
				}
				message.ToolCalls = append(message.ToolCalls, *calls[index])
			}
			return validateModelMessage(message, finish)
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return Message{}, fmt.Errorf("invalid stream JSON")
		}
		if chunk.Error != nil {
			return Message{}, fmt.Errorf("OpenRouter: %s", toolspec.Preview(chunk.Error.Message, 500))
		}
		if chunk.Usage != nil && onUsage != nil {
			onUsage(*chunk.Usage)
		}
		// usage 统计帧可以没有 choices；OpenRouter 也可能重复发送同一 finish_reason。
		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				return Message{}, fmt.Errorf("unexpected streamed choice index")
			}
			d := choice.Delta
			if finish != "" && ((d.Content != nil && *d.Content != "") || d.Reasoning != "" || d.ReasoningContent != "" || len(d.ReasoningDetails) > 0 || len(d.ToolCalls) > 0) {
				return Message{}, fmt.Errorf("model sent content after finish")
			}
			if d.Role != "" {
				if d.Role != "assistant" {
					return Message{}, fmt.Errorf("model returned invalid role")
				}
				message.Role = d.Role
			}
			if d.Content != nil {
				hasContent = true
				content.WriteString(*d.Content)
				if *d.Content != "" && onText != nil {
					onText(*d.Content)
				}
			}
			reasoning.WriteString(d.Reasoning)
			reasoningContent.WriteString(d.ReasoningContent)
			// 保留推理块原始顺序与不透明字段，既不展示，也不自行摘要或改写。
			details = append(details, d.ReasoningDetails...)
			for _, delta := range d.ToolCalls {
				if delta.Index == nil || *delta.Index < 0 || *delta.Index >= 256 {
					return Message{}, fmt.Errorf("invalid streamed tool index")
				}
				call := calls[*delta.Index]
				if call == nil {
					call = &ToolCall{}
					calls[*delta.Index] = call
				}
				call.ID += delta.ID
				if delta.Type != "" {
					if delta.Type != "function" {
						return Message{}, fmt.Errorf("invalid streamed tool type")
					}
					call.Type = delta.Type
				}
				call.Function.Name += delta.Function.Name
				call.Function.Arguments += delta.Function.Arguments
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				if finish != "" && finish != *choice.FinishReason {
					return Message{}, fmt.Errorf("conflicting stream finish reasons")
				}
				finish = *choice.FinishReason
				if finish != "stop" && finish != "tool_calls" {
					return Message{}, fmt.Errorf("model did not finish normally: %s", finish)
				}
			}
		}
	}
	if limited.N == 0 {
		return Message{}, fmt.Errorf("model response too large")
	}
	if err := scanner.Err(); err != nil {
		return Message{}, fmt.Errorf("read stream: %w", err)
	}
	return Message{}, fmt.Errorf("model stream ended before [DONE]")
}

// textBatch 的首片立即发送，后续最多缓冲约 200 ms，模型停顿也会定时排空。
// 锁覆盖 emit，Close 返回时保证没有回调仍在执行，终态不会抢到正文前面。
type textBatch struct {
	mu              sync.Mutex
	pending         strings.Builder
	timer           *time.Timer
	emit            func(string)
	started, closed bool
}

func (b *textBatch) Add(text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || text == "" {
		return
	}
	if !b.started {
		b.started = true
		b.emit(text)
		return
	}
	b.pending.WriteString(text)
	if b.timer == nil {
		b.timer = time.AfterFunc(200*time.Millisecond, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.closed {
				return
			}
			b.flush()
			b.timer = nil
		})
	}
}
func (b *textBatch) flush() {
	if b.pending.Len() == 0 {
		return
	}
	b.emit(b.pending.String())
	b.pending.Reset()
}
func (b *textBatch) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
	}
	b.flush()
}
