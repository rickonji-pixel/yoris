package harness

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"time"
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
	unsafeToRetry   bool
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

// ApprovalContext 是展示给审批人的元数据；Config 已脱敏，不含密钥。
type ApprovalContext struct {
	PluginID  string         `json:"plugin_id"`
	Version   string         `json:"version"`
	Workspace string         `json:"workspace"`
	Config    map[string]any `json:"config"`
}

// Event 是 CLI 与 Web 共用的运行事件流；Response 指针用于区分“没有结果”与空结果。
type Event struct {
	CallID       string           `json:"call_id,omitempty"`
	StepID       int              `json:"step_id,omitempty"`
	MessageID    string           `json:"message_id,omitempty"`
	Type         string           `json:"type"`
	Tool         string           `json:"tool,omitempty"`
	Arguments    map[string]any   `json:"arguments,omitempty"`
	Approval     *ApprovalContext `json:"approval,omitempty"`
	Decision     *Decision        `json:"decision,omitempty"`
	Response     *Response        `json:"response,omitempty"`
	Message      string           `json:"message,omitempty"`
	Milliseconds int64            `json:"milliseconds,omitempty"`
}

// Runner 在一个 task 内顺序执行工具；策略先判定，只有 ask 才调用人工审批。
type Runner struct {
	peers    map[string]*mcpPeer
	builtins map[string]builtinTool
	Reviewer ReviewFunc
	Goal     string
	StepID   int // 当前 task 内的模型 step；直接调用工具时为 0。
	Store    *Store
	Timeout  time.Duration
	Approve  func(context.Context, ApprovalRequest) bool
	denied   map[string]bool // 本 task 内用户明确拒绝的工具与完整参数指纹
	Emit     func(Event)
}

// Failure 构造宿主侧失败回包；Source=host 表示这不是插件的业务错误。
func Failure(id, code, message string) Response {
	return Response{ProtocolVersion: 1, CallID: id, Error: &ToolError{Code: code, Message: message}, Source: "host"}
}

// event 在配置了回调时转发运行事件；Emit 为空时静默忽略。
func (r *Runner) event(e Event) {
	if e.StepID == 0 {
		e.StepID = r.StepID
	}
	if r.Emit != nil {
		r.Emit(e)
	}
}

// Call 执行一次工具调用的完整生命周期：重读插件 -> 校验 -> 冻结 payload -> 审批 ->
// 审批后复查 -> 原生执行或 MCP tools/call -> 结果校验。
func (r *Runner) Call(ctx context.Context, b Binding, args map[string]any, id string) (resp Response) {
	start := time.Now()
	name := ModelToolName(b.PluginID, b.Tool.Name)
	// started 表示工具已进入执行或发送阶段，失败时不能假设没有副作用。
	started := false
	r.event(Event{Type: "tool_start", CallID: id, Tool: name, Arguments: args})

	// 统一收尾：补 effects_unknown 提示，并保证每次调用恰好发出一个终态事件。
	defer func() {
		if started && !resp.OK && resp.Source == "host" {
			resp.EffectsUnknown = true
			// 可能有副作用的失败不能盲目重试；是否询问用户不影响这个判断。
			resp.unsafeToRetry = b.Tool.Effect != EffectRead
			resp.Error.Message += "; tool dispatched: effects are unknown, verify before retrying"
		}
		r.event(Event{Type: "tool_result", CallID: id, Tool: name, Response: &resp, Milliseconds: time.Since(start).Milliseconds()})
	}()

	// 不信任调用方提供的 Tool/Effect；始终从宿主注册表或真实 MCP 发现结果取定义。
	var p Plugin
	var peer *mcpPeer
	var native *builtinTool
	var err error
	if b.PluginID == builtinID {
		definition, found := r.builtinRegistry()[b.Tool.Name]
		if !found {
			return Failure(id, "UNKNOWN_TOOL", "unknown builtin tool")
		}
		native = &definition
		b.Tool = definition.Tool
		p = Plugin{Manifest: Manifest{ID: builtinID, Version: "1"}, Enabled: true, Config: map[string]any{}}
	} else {
		p, err = r.Store.Get(b.PluginID)
		if err != nil {
			return Failure(id, "PLUGIN_UNAVAILABLE", err.Error())
		}
		if !p.Enabled {
			return Failure(id, "PLUGIN_DISABLED", "plugin is disabled")
		}
		var ephemeral bool
		peer, ephemeral, err = r.peer(ctx, p)
		if err != nil {
			return Failure(id, "MCP_CONNECT", err.Error())
		}
		if ephemeral {
			defer peer.Close()
		}
		currentTool, found := peer.tools[b.Tool.Name]
		if !found {
			return Failure(id, "UNKNOWN_TOOL", "tool is no longer available")
		}
		b.Tool = currentTool
		if err = p.Manifest.ConfigSchema.Validate(p.Config, true); err != nil {
			return Failure(id, "INVALID_CONFIG", err.Error())
		}
	}
	if err = b.Tool.InputSchema.Validate(args, true); err != nil {
		return Failure(id, "INVALID_ARGUMENTS", err.Error())
	}
	if err = ctx.Err(); err != nil {
		return Failure(id, "CANCELLED", err.Error())
	}

	// Freeze the actual invocation before asking the user, not after their answer.
	// 冻结顺序很关键：审批者看到的参数、配置与 workspace 必须就是最终执行的那一份。
	payload, err := json.Marshal(Invocation{1, id, b.Tool.Name, args, p.Config, r.Store.Workspace})
	if err != nil {
		return Failure(id, "INVALID_ARGUMENTS", err.Error())
	}
	if len(payload) > 512*1024 {
		return Failure(id, "INPUT_LIMIT", "invocation exceeds 512 KiB")
	}

	// 参数在校验后复制，审批和执行均基于同一份冻结调用。
	var invocation Invocation
	if err = DecodeStrict(payload, &invocation); err != nil {
		return Failure(id, "INVALID_ARGUMENTS", err.Error())
	}
	key := invocationKey(name, invocation.Arguments)
	decision := Decision{Ask, "fallback", "审批模型未配置，需要人工确认"}
	if !r.denied[key] && native != nil && native.Approval == ApprovalAuto {
		decision = Decision{Allow, "program", "宿主注册的内置工具，按预设权限自动通过"}
	} else if !r.denied[key] && r.Reviewer != nil {
		var reviewCopy Invocation
		_ = DecodeStrict(payload, &reviewCopy)
		decision = r.Reviewer(ctx, ReviewInput{Goal: r.Goal, Tool: name, Description: b.Tool.Description, Arguments: reviewCopy.Arguments, Effect: b.Tool.Effect, Annotations: b.Tool.Annotations, Workspace: invocation.Workspace, Config: approvalConfig(invocation.Config)})
	}
	if decision.Action != Allow && decision.Action != Ask && decision.Action != Deny {
		decision = Decision{Ask, "fallback", "审批决定无效，需要人工确认"}
	}
	if err = ctx.Err(); err != nil {
		return Failure(id, "CANCELLED", err.Error())
	}
	if r.denied[key] {
		decision = Decision{Deny, "user_denial", "本 task 中已拒绝相同工具及参数"}
	}
	r.event(Event{Type: "approval_decision", CallID: id, Tool: name, Decision: &decision})
	switch decision.Action {
	case Deny:
		if decision.Source != "user_denial" {
			return Failure(id, "REVIEW_DENIED", decision.Reason)
		}
		return Failure(id, "USER_DENIED", "same tool and arguments were denied in this task; a revised request requires a new approval decision")
	case Ask:
		approvalContext := &ApprovalContext{PluginID: p.Manifest.ID, Version: p.Manifest.Version, Workspace: invocation.Workspace, Config: approvalConfig(invocation.Config)}
		request := ApprovalRequest{CallID: id, Tool: name, Arguments: invocation.Arguments, Context: approvalContext, Reason: decision.Reason}
		r.event(Event{Type: "approval_required", CallID: id, Tool: name, Arguments: request.Arguments, Approval: approvalContext, Decision: &decision})
		if r.Approve == nil {
			return Failure(id, "APPROVAL_REQUIRED", "operation requires approval but no approver is configured")
		}
		approved := r.Approve(ctx, request)
		if err = ctx.Err(); err != nil {
			return Failure(id, "CANCELLED", err.Error())
		}
		if !approved {
			if r.denied == nil {
				r.denied = map[string]bool{}
			}
			r.denied[key] = true
			return Failure(id, "USER_DENIED", "user declined this tool and arguments; only a revised request may be submitted for approval")
		}
		userDecision := Decision{Allow, "user", "用户批准本次操作"}
		r.event(Event{Type: "approved", CallID: id, Tool: name, Decision: &userDecision})
	}

	timeout := r.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	// 单次执行超时叠加在 task 总超时之上；MCP 会终止进程组，原生工具须响应 ctx。
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Waiting for approval must not silently change the reviewed operation.
	if native == nil {
		current, err := r.Store.Get(b.PluginID)
		if err != nil {
			return Failure(id, "PLUGIN_UNAVAILABLE", err.Error())
		}
		if !current.Enabled {
			return Failure(id, "PLUGIN_DISABLED", "plugin was disabled before execution")
		}
		if !reflect.DeepEqual(current.Manifest, p.Manifest) || !reflect.DeepEqual(current.Config, p.Config) {
			return Failure(id, "PLUGIN_CHANGED", "plugin changed after approval")
		}
	}
	if err = callCtx.Err(); err != nil {
		return Failure(id, "CANCELLED", err.Error())
	}
	// Callbacks receive display copies; execution always decodes the frozen bytes again.
	var execution Invocation
	if err := DecodeStrict(payload, &execution); err != nil {
		return Failure(id, "INVALID_ARGUMENTS", err.Error())
	}
	started = true // Execution can now produce effects.
	var response Response
	if native != nil {
		response = native.Execute(callCtx, execution)
	} else {
		response = peer.call(callCtx, b.Tool.Name, execution.Arguments, id)
	}
	if ctx.Err() != nil && !response.OK {
		response = Failure(id, "CANCELLED", ctx.Err().Error())
	}
	return response
}

// approvalConfig 生成审批展示用的配置副本：只有约定的 root 目录可公开，其余值一律打码。
func approvalConfig(config map[string]any) map[string]any {
	// Only the generic directory root is public by convention; unknown third-party
	// configuration values are hidden rather than guessing which contain secrets.
	out := map[string]any{}
	for key, value := range config {
		if key == "root" {
			if path, ok := value.(string); ok {
				out[key] = path
				continue
			}
		}
		out[key] = "[REDACTED]"
	}
	return out
}

// pluginEnv 构造插件的最小环境：禁用字节码与缓冲，只透传路径和区域设置等必要变量。
func pluginEnv() []string {
	out := []string{"PYTHONDONTWRITEBYTECODE=1", "PYTHONUTF8=1"}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TMPDIR"} {
		if v, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+v)
		}
	}
	return out
}

// preview 按 rune 截断错误摘要，避免把多字节字符切成非法 UTF-8。
func preview(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}
