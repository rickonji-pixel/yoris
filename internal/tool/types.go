package tool

import (
	"encoding/json"
)

// ToolError 是协议里的错误对象：Code 供程序判定，Message 供人和模型阅读。
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Response 是 Runner.Call 的统一返回值，既承载插件回包也承载宿主侧失败。
// EffectsUnknown 只由宿主置位：调用已进入执行后的失败无法确定副作用是否落地。
type Response struct {
	ProtocolVersion int             `json:"protocol_version"`
	CallID          string          `json:"call_id"`
	OK              bool            `json:"ok"`
	Result          json.RawMessage `json:"result,omitempty"`
	Error           *ToolError      `json:"error,omitempty"`
	Source          string          `json:"source,omitempty"`
	EffectsUnknown  bool            `json:"effects_unknown,omitempty"`
	UnsafeToRetry   bool            `json:"-"`
}

// Invocation 是宿主内部冻结快照；MCP 线上只发送 tool 名与 arguments。
type Invocation struct {
	ProtocolVersion int            `json:"protocol_version"`
	CallID          string         `json:"call_id"`
	Tool            string         `json:"tool"`
	Arguments       map[string]any `json:"arguments"`
	Config          map[string]any `json:"config"`
	Workspace       string         `json:"workspace"`
}

// Effect 是可信插件对操作影响的声明，不代表操作系统权限。
type Effect string

const (
	EffectRead        Effect = "read"
	EffectWrite       Effect = "write"
	EffectDestructive Effect = "destructive"
	EffectUnknown     Effect = "unknown"
)

type Plugin struct {
	Manifest Manifest       `json:"manifest"`
	Enabled  bool           `json:"enabled"`
	Config   map[string]any `json:"config"`
}

// Failure 构造宿主侧失败回包；Source=host 表示这不是插件的业务错误。
func Failure(id, code, message string) Response {
	return Response{ProtocolVersion: 1, CallID: id, Error: &ToolError{Code: code, Message: message}, Source: "host"}
}

type ApprovalMode uint8

const (
	ApprovalReview ApprovalMode = iota // 默认进入模型，不从 Effect 推导免审。
	ApprovalAuto
)

// 只有宿主代码能注册。Auto 的依据是实现和强制范围，不能由 MCP 自报。
// 新增文件写入工具时，路径、覆盖限制必须在实现中强制执行。
// 此类型只有数据，不包含执行回调；调用路由由Runner绑定。
type Definition struct {
	Tool     Tool
	Approval ApprovalMode
}
