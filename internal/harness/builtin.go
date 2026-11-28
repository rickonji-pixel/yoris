package harness

import (
	"context"
	"encoding/json"
	"time"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// 宿主保留命名空间；MCP 清单不可注册同名服务。
const builtinID = "builtin"

// The agent binds definitions to HTTP forwarding; it does not execute file handlers.
type builtinTool struct {
	Tool     Tool
	Approval ApprovalMode
	Execute  func(context.Context, Invocation) Response
}

func (r *Runner) builtinRegistry() map[string]builtinTool {
	if r.builtins == nil {
		r.builtins = map[string]builtinTool{
			"current_time": {
				Tool: Tool{ExecutionSemantics: "no_effect", Name: "current_time", Description: "读取控制服务机器的当前时间，返回带时区偏移的时间、UTC 时间及 Unix 时间戳。无参数，不读写用户文件。", Effect: EffectRead,
					InputSchema: ToolSchema(`{"type":"object","properties":{},"additionalProperties":false}`)},
				Approval: ApprovalAuto,
				Execute: func(ctx context.Context, in Invocation) Response {
					if err := ctx.Err(); err != nil {
						return Failure(in.CallID, "CANCELLED", err.Error())
					}
					now := time.Now()
					result, _ := json.Marshal(map[string]any{"local_time": now.Format(time.RFC3339), "utc_time": now.UTC().Format(time.RFC3339), "unix_seconds": now.Unix()})
					return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Result: result, Source: "builtin"}
				},
			},
		}
		for name, tool := range toolspec.Definitions(r.executor != nil && r.executor.info.Backend == "docker") {
			r.builtins[name] = builtinTool{Tool: tool.Tool, Approval: tool.Approval, Execute: r.executeRemote}
		}
	}
	if r.checkpoint != nil && r.checkpoint.State.Version >= 3 {
		for name, tool := range r.taskTools() {
			r.builtins[name] = tool
		}
	}
	return r.builtins
}
