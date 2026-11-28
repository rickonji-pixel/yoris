package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func isTaskTool(name string) bool {
	return name == "session_files" || name == "task_memory_read" || name == "task_memory_update" || name == "task_history_read" || name == "history_search" || name == "history_read"
}
func (r *Runner) taskTools() map[string]builtinTool {
	makeTool := func(name, description, schema string, write bool, execute func(context.Context, Invocation) (any, error)) builtinTool {
		effect, semantics := EffectRead, "no_effect"
		if write {
			effect, semantics = EffectWrite, "idempotent"
		}
		return builtinTool{Approval: ApprovalAuto, Tool: Tool{Name: name, Description: description, InputSchema: ToolSchema(schema), Effect: effect, ExecutionSemantics: semantics}, Execute: func(ctx context.Context, in Invocation) Response {
			if err := ctx.Err(); err != nil {
				return Failure(in.CallID, "CANCELLED", err.Error())
			}
			if r.checkpoint == nil {
				return taskToolFailure(in.CallID, fmt.Errorf("durable task required"))
			}
			value, err := execute(ctx, in)
			if err != nil {
				return taskToolFailure(in.CallID, err)
			}
			data, err := json.Marshal(value)
			if err != nil {
				return taskToolFailure(in.CallID, err)
			}
			return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Result: data, Source: "builtin"}
		}}
	}
	tools := map[string]builtinTool{
		"task_memory_read": makeTool("task_memory_read", "读取当前task的任务笔记和文件目录。offset按文件条目分页；query可匹配ID、地址或说明。不会读取任意本地文件。", `{"type":"object","properties":{"offset":{"type":"integer","minimum":0},"query":{"type":"string","maxLength":256}},"additionalProperties":false}`, false, func(ctx context.Context, in Invocation) (any, error) {
			var args struct {
				Offset int    `json:"offset"`
				Query  string `json:"query"`
			}
			decodeTaskArgs(in, &args)
			memory := r.checkpoint.State.Memory
			matches := []taskstate.Artifact{}
			for _, a := range memory.Artifacts {
				if args.Query == "" || strings.Contains(a.ID+" "+a.Location+" "+a.Description, args.Query) {
					matches = append(matches, a)
				}
			}
			if args.Offset > len(matches) {
				return nil, fmt.Errorf("offset exceeds artifact count")
			}
			end, size := args.Offset, 0
			for end < len(matches) && end-args.Offset < 16 {
				b, _ := json.Marshal(matches[end])
				if end > args.Offset && size+len(b) > 8192 {
					break
				}
				size += len(b)
				end++
			}
			return map[string]any{"notes": memory.Notes, "artifacts": matches[args.Offset:end], "total": len(matches), "next_offset": end, "has_more": end < len(matches)}, nil
		}),
		"task_memory_update": makeTool("task_memory_update", "替换当前task的简短任务笔记（目标约束、结论、未完成事项）；也可登记脚本/MCP产生的重要文件地址。notes省略则不变，artifacts按位置合并。只更新任务记忆，不修改执行状态、不访问文件、不授予权限。", `{"type":"object","properties":{"notes":{"type":"string","maxLength":12000},"artifacts":{"type":"array","maxItems":32,"items":{"type":"object","properties":{"location":{"type":"string","minLength":1,"maxLength":4096},"description":{"type":"string","maxLength":2048}},"required":["location","description"],"additionalProperties":false}}},"additionalProperties":false}`, true, func(ctx context.Context, in Invocation) (any, error) {
			var args struct {
				Notes     *string              `json:"notes"`
				Artifacts []taskstate.Artifact `json:"artifacts"`
			}
			decodeTaskArgs(in, &args)
			memory := r.checkpoint.State.Memory
			memory.Artifacts = append([]taskstate.Artifact(nil), memory.Artifacts...)
			if args.Notes != nil {
				if len(*args.Notes) > taskstate.MaxNotesBytes {
					return nil, fmt.Errorf("notes exceed 12KiB; keep long documents in files")
				}
				memory.Notes = *args.Notes
			}
			registered := []taskstate.Artifact{}
			for _, item := range args.Artifacts {
				a, e := memory.Register(item.Location, item.Description, in.CallID)
				if e != nil {
					return nil, e
				}
				registered = append(registered, a)
			}
			r.checkpoint.State.Memory = memory
			return map[string]any{"notes": memory.Notes, "registered": registered}, nil
		}),
		"task_history_read": makeTool("task_history_read", "查询本task归档历史/完整大工具结果。省略object_id列出归档；指定目录中的object_id读取，offset为字符偏移，每次最多返回4096字符。不接受路径、URL或其它task ID。", `{"type":"object","properties":{"object_id":{"type":"string","pattern":"^[0-9a-f]{64}$"},"offset":{"type":"integer","minimum":0}},"additionalProperties":false}`, false, func(ctx context.Context, in Invocation) (any, error) {
			var args struct {
				ID     string `json:"object_id"`
				Offset int    `json:"offset"`
			}
			decodeTaskArgs(in, &args)
			t := r.checkpoint
			if args.ID == "" {
				if args.Offset > len(t.State.Objects) {
					return nil, fmt.Errorf("offset exceeds object count")
				}
				end := min(args.Offset+20, len(t.State.Objects))
				return map[string]any{"objects": t.State.Objects[args.Offset:end], "next_offset": end, "total": len(t.State.Objects)}, nil
			}
			b, e := t.readObject(ctx, args.ID)
			if e != nil {
				return nil, e
			}
			chars := []rune(string(b))
			if args.Offset > len(chars) {
				return nil, fmt.Errorf("offset exceeds object text")
			}
			end := min(args.Offset+4096, len(chars))
			text := string(chars[args.Offset:end])
			return map[string]any{"object_id": args.ID, "text": text, "offset": args.Offset, "next_offset": end, "has_more": end < len(chars), "estimated_tokens": contextmgr.TextTokens(text)}, nil
		}),
	}
	if r.checkpoint != nil && r.checkpoint.DB != nil && r.checkpoint.DB.IsMySQL() {
		tools["session_files"] = makeTool("session_files", "分页列出本会话的大工具结果，也可用 kind=registered 查任务登记的文件地址。传来源 task_id 和 object_id 可读取工具结果原件的一段。offset 在列表中按项，在正文中按字符。", `{"type":"object","properties":{"kind":{"type":"string","enum":["objects","registered"]},"task_id":{"type":"string"},"object_id":{"type":"string","pattern":"^[0-9a-f]{64}$"},"offset":{"type":"integer","minimum":0}},"additionalProperties":false}`, false, func(ctx context.Context, in Invocation) (any, error) {
			var args struct {
				Kind   string `json:"kind"`
				Task   string `json:"task_id"`
				Object string `json:"object_id"`
				Offset int    `json:"offset"`
			}
			decodeTaskArgs(in, &args)
			t := r.checkpoint
			if args.Kind == "registered" {
				return t.DB.SessionRegisteredFiles(ctx, t.State.ID, args.Task, args.Offset)
			}
			if args.Object == "" {
				return t.DB.SessionArtifacts(ctx, t.State.ID, args.Task, args.Offset)
			}
			if args.Task == "" {
				return nil, fmt.Errorf("task_id required with object_id")
			}
			o, err := t.DB.SessionArtifact(ctx, t.State.ID, args.Task, args.Object)
			if err != nil {
				return nil, err
			}
			raw, err := t.fetchRuntimeObject(ctx, o)
			if err != nil {
				return nil, err
			}
			chars := []rune(string(raw))
			if args.Offset > len(chars) {
				return nil, fmt.Errorf("offset exceeds object length")
			}
			end := min(len(chars), args.Offset+4096)
			return map[string]any{"text": string(chars[args.Offset:end]), "next_offset": end, "has_more": end < len(chars)}, nil
		})
		tools["history_search"] = makeTool("history_search", "按关键词检索本项目其他已完成任务的提问与最终答复，每个任务一条摘录，最多五条。返回可用于 history_read 的原文位置。多个关键词以空格分隔。", `{"type":"object","properties":{"query":{"type":"string","minLength":2,"maxLength":128}},"required":["query"],"additionalProperties":false}`, false, func(ctx context.Context, in Invocation) (any, error) {
			var a struct {
				Query string `json:"query"`
			}
			decodeTaskArgs(in, &a)
			return r.checkpoint.DB.SearchProjectHistory(ctx, r.checkpoint.State.ID, a.Query)
		})
		tools["history_read"] = makeTool("history_read", "按 history_search 的位置读取本项目已完成任务的原话，每页最多1200字。offset 从0开始，按字符计。", `{"type":"object","properties":{"task_id":{"type":"string"},"step":{"type":"integer","minimum":0},"position":{"type":"integer","minimum":0},"offset":{"type":"integer","minimum":0}},"required":["task_id","step","position"],"additionalProperties":false}`, false, func(ctx context.Context, in Invocation) (any, error) {
			var a struct {
				taskdb.Citation
				Offset int `json:"offset"`
			}
			decodeTaskArgs(in, &a)
			return r.checkpoint.DB.ReadProjectHistory(ctx, r.checkpoint.State.ID, a.Citation, a.Offset)
		})
	}
	return tools
}
func decodeTaskArgs(in Invocation, into any) {
	b, _ := json.Marshal(in.Arguments)
	_ = json.Unmarshal(b, into)
}
func taskToolFailure(id string, err error) Response {
	r := Failure(id, "TASK_DATA_ERROR", err.Error())
	r.Source = "builtin" // deterministic failure, not an unknown remote effect
	return r
}
