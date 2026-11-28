package webapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

// Only explicit local browser validation starts a listener. No provider or private data is used.
func TestBrowserFixture(t *testing.T) {
	file := os.Getenv("HARNESS_BROWSER_URL_FILE")
	if file == "" {
		t.Skip("opt-in browser fixture")
	}
	s := fixture(t)
	s.config.Timeout = 10 * time.Minute
	s.config.Client = &harness.ModelClient{Key: "fixture-only", HTTP: &http.Client{Transport: transportFunc(func(q *http.Request) (*http.Response, error) {
		var input struct {
			Messages []harness.Message `json:"messages"`
		}
		if err := json.NewDecoder(q.Body).Decode(&input); err != nil {
			return nil, err
		}
		goal := ""
		result := ""
		for _, m := range input.Messages {
			if m.Content != nil {
				if m.Role == "user" {
					goal = *m.Content
				}
				if m.Role == "tool" {
					result = *m.Content
				}
			}
		}
		reader, writer := io.Pipe()
		go func() {
			defer writer.Close()
			emit := func(delta any, finish any) bool {
				payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
				_, err := fmt.Fprintf(writer, "data: %s\n\n", payload)
				return err == nil
			}
			wait := func(delay time.Duration) bool {
				select {
				case <-q.Context().Done():
					return false
				case <-time.After(delay):
					return true
				}
			}
			if !emit(map[string]any{"role": "assistant", "content": ""}, nil) {
				return
			}
			if strings.Contains(goal, "保存") && result == "" {
				if !emit(map[string]any{"content": "我会将这份测试总结保存为文件，执行前请你确认。"}, nil) {
					return
				}
				if !wait(time.Second) {
					return
				}
				args, _ := json.Marshal(map[string]string{"filename": fmt.Sprintf("browser-%d.md", time.Now().UnixNano()), "content": "# 浏览器测试报告\n\n已验证流式展示和审批。"})
				if !emit(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "save-report", "type": "function", "function": map[string]any{"name": "reports__save", "arguments": string(args)}}}}, "tool_calls") {
					return
				}
			} else {
				chunks := []string{"## 验证结果\n\n", "正文会逐步显示，", "不用等待整句话生成完。\n\n", "**关键点**\n\n- 游标记录已读到的位置。\n", "- 同一消息的文字会连续追加。\n- 工具参数完整后才执行。\n\n", "| 项目 | 结果 |\n| --- | --- |\n| 流式展示 | 通过 |\n| 增量读取 | 通过 |\n\n", "```go\nfmt.Println(\"hello, agent\")\n```\n\n", "这是一份本地验证用的合成回复。"}
				if result != "" {
					if strings.Contains(result, "USER_DENIED") {
						chunks = []string{"你拒绝了这次操作。", "没有执行保存，也没有创建文件。"}
					} else {
						chunks = []string{"文件已保存。", "工具返回了实际结果，你可以展开上方操作查看。"}
					}
				}
				if strings.Contains(goal, "慢速") {
					chunks = []string{}
					for i := 0; i < 50; i++ {
						chunks = append(chunks, fmt.Sprintf("正在处理第 %d 项。\n", i+1))
					}
				}
				if strings.Contains(goal, "中断测试") {
					chunks = []string{"这是已经生成的部分文字。", "接下来模拟上游连接中断。"}
				}
				for _, chunk := range chunks {
					if !emit(map[string]any{"content": chunk}, nil) {
						return
					}
					if !wait(700 * time.Millisecond) {
						return
					}
				}
				if strings.Contains(goal, "中断测试") {
					return
				}
				if !emit(map[string]any{}, "stop") {
					return
				}
			}
			fmt.Fprint(writer, "data: [DONE]\n\n")
		}()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
	})}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.config.Address = listener.Addr().String()
	server := &http.Server{Handler: s}
	defer server.Close()
	data, _ := json.Marshal(map[string]string{"url": "http://" + s.config.Address, "workspace": s.config.Store.Workspace})
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	<-ctx.Done()
}
