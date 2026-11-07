package harness

import (
	"context"
	"encoding/json"
	"time"
)

// 宿主保留命名空间；MCP 清单不可注册同名服务。
const builtinID = "builtin"

type ApprovalMode uint8

const (
	ApprovalReview ApprovalMode = iota // 默认进入模型，不从 Effect 推导免审。
	ApprovalAuto
)

// 只有宿主代码能注册。Auto 的依据是实现和强制范围，不能由 MCP 自报。
// 新增文件写入工具时，路径、覆盖限制必须在实现中强制执行。
// Execute 必须遵守 ctx；原生函数没有可强杀的子进程，不能忽略取消。
type builtinTool struct {
	Tool     Tool
	Approval ApprovalMode
	Execute  func(context.Context, Invocation) Response
}

func (r *Runner) builtinRegistry() map[string]builtinTool {
	if r.builtins == nil {
		r.builtins = map[string]builtinTool{
			"current_time": {
				Tool: Tool{Name: "current_time", Description: "读取执行机器的当前时间，返回带时区偏移的时间、UTC 时间及 Unix 时间戳。无参数，不读写用户文件。", Effect: EffectRead,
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
		for name, tool := range fileBuiltins() {
			r.builtins[name] = tool
		}
	}
	return r.builtins
}
