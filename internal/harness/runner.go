package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"time"
)

// ToolError 是协议里的错误对象：Code 供程序判定，Message 供人和模型阅读。
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Response 是 Runner.Call 的统一返回值，既承载插件回包也承载宿主侧失败。
// EffectsUnknown 只由宿主置位：进程已启动后的失败无法确定副作用是否落地。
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

// Invocation 是冻结后通过 stdin 交给插件的完整请求；CallID 必须与模型侧保持一致。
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
	Response     *Response        `json:"response,omitempty"`
	Message      string           `json:"message,omitempty"`
	Milliseconds int64            `json:"milliseconds,omitempty"`
}

// Runner 执行单次工具调用；Approve 为 nil 表示所有需要确认的操作都会被拒绝。
type Runner struct {
	StepID  int // 当前 task 内的模型 step；直接调用工具时为 0。
	Store   *Store
	Timeout time.Duration
	Approve func(context.Context, Binding, map[string]any) bool
	Emit    func(Event)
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
// 审批后重校验 -> 起进程 -> 超时/输出溢出 -> 严格解析协议 -> 校验 call_id。
func (r *Runner) Call(ctx context.Context, b Binding, args map[string]any, id string) (resp Response) {
	start := time.Now()
	name := b.PluginID + "__" + b.Tool.Name
	// started 表示进程是否成功 Start；一旦为 true，任何失败都可能已经产生副作用。
	started := false
	r.event(Event{Type: "tool_start", CallID: id, Tool: name, Arguments: args})

	// 统一收尾：补 effects_unknown 提示，并保证每次调用恰好发出一个终态事件。
	defer func() {
		if started && !resp.OK && resp.Source == "host" {
			resp.EffectsUnknown = true
			// 是否可重试由 manifest 决定：只有声明 RequiresConfirmation 的工具才视为
			// 不可安全重试，其余工具默认允许重试。
			resp.unsafeToRetry = b.Tool.RequiresConfirmation
			resp.Error.Message += "; process started: effects are unknown, verify before retrying"
		}
		r.event(Event{Type: "tool_result", CallID: id, Tool: name, Response: &resp, Milliseconds: time.Since(start).Milliseconds()})
	}()

	// 不信任模型侧快照：执行前重新读取 registry 与磁盘上的 manifest。
	p, err := r.Store.Get(b.PluginID)
	if err != nil {
		return Failure(id, "PLUGIN_UNAVAILABLE", err.Error())
	}
	if !p.Enabled {
		return Failure(id, "PLUGIN_DISABLED", "plugin is disabled")
	}

	// Resolve the current installed tool, not a stale model snapshot.
	// 工具可能已被新版本移除，此时按未知工具处理，而不是沿用旧 schema 继续执行。
	found := false
	for _, t := range p.Manifest.Tools {
		if t.Name == b.Tool.Name {
			b.Tool = t
			found = true
			break
		}
	}
	if !found {
		return Failure(id, "UNKNOWN_TOOL", "tool is no longer available")
	}

	// 配置必须完整、参数必须符合 schema；两者都在起进程之前校验，失败不会产生副作用。
	if err = p.Manifest.ConfigSchema.Validate(p.Config, true); err != nil {
		return Failure(id, "INVALID_CONFIG", err.Error())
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

	if b.Tool.RequiresConfirmation {
		// 审批上下文中的 config 已脱敏，避免把密钥打到终端或 Web 页面。
		context := &ApprovalContext{PluginID: p.Manifest.ID, Version: p.Manifest.Version, Workspace: r.Store.Workspace, Config: approvalConfig(p.Config)}
		r.event(Event{Type: "approval_required", CallID: id, Tool: name, Arguments: args, Approval: context})

		// Approve 为 nil 等同于拒绝；取消与拒绝返回不同错误码，前端才能正确展示。
		if r.Approve == nil || !r.Approve(ctx, b, args) {
			if err = ctx.Err(); err != nil {
				return Failure(id, "CANCELLED", err.Error())
			}
			return Failure(id, "USER_DENIED", "user did not approve this operation")
		}
		r.event(Event{Type: "approved", CallID: id, Tool: name})
	}

	timeout := r.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	// 单次执行超时叠加在 run 总超时之上，任一到期都会杀掉整个进程组。
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(callCtx, p.Manifest.Entry[0], p.Manifest.Entry[1])
	// 工作目录固定为插件目录，manifest 里的 entry 才能按相对路径解析。
	cmd.Dir = r.Store.PluginDir(b.PluginID)
	// 只透传白名单环境变量：宿主的 API key 等凭据不能进入插件进程。
	cmd.Env = pluginEnv()
	cmd.Stdin = bytes.NewReader(payload)
	// 独立进程组，便于把插件 fork 出来的子孙进程一起清理。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// CommandContext's default kills only the leader; kill our own process group instead.
	// 负 pid 表示向整个进程组发 SIGKILL；ESRCH 说明已退出，按惯例转成 os.ErrProcessDone。
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	// leader 退出后最多再等 500ms 让管道关闭，避免孙进程持有 stdout 导致 Wait 永久阻塞。
	cmd.WaitDelay = 500 * time.Millisecond

	// stdout 是协议通道，1 MiB 足够；stderr 只用于错误摘要，16 KiB 防止刷屏。
	// 任一超限都会 cancel 整个调用，而不是静默截断后继续解析半个协议。
	stdout := &boundedBuffer{limit: 1024 * 1024, cancel: cancel}
	stderr := &boundedBuffer{limit: 16 * 1024, cancel: cancel}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	// Approval can take minutes. Do not hold a registry lock while waiting;
	// recheck immediately before Start and refuse silently changed behavior.
	// 审批期间插件可能被禁用、升级或改配置，因此重新取一遍并逐字段比较。
	current, err := r.Store.Get(b.PluginID)
	if err != nil {
		return Failure(id, "PLUGIN_UNAVAILABLE", err.Error())
	}
	if !current.Enabled {
		return Failure(id, "PLUGIN_DISABLED", "plugin was disabled before process start")
	}
	if !reflect.DeepEqual(current.Manifest, p.Manifest) || !reflect.DeepEqual(current.Config, p.Config) {
		return Failure(id, "PLUGIN_CHANGED", "plugin manifest/config changed after snapshot; request fresh approval")
	}
	if err = callCtx.Err(); err != nil {
		return Failure(id, "CANCELLED", err.Error())
	}

	if err = cmd.Start(); err != nil {
		return Failure(id, "PROCESS_START", err.Error())
	}
	// 从这里开始进程可能已经产生副作用，defer 里的 effects_unknown 逻辑开始生效。
	started = true

	err = cmd.Wait()
	// Clean descendants even if the interpreter exited successfully first.
	// 解释器正常退出不代表没有后台子进程，这里兜底再杀一次整个进程组。
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)

	// 先判输出溢出：此时 stdout 不完整，继续解析只会得到误导性的协议错误。
	if stdout.overflow || stderr.overflow {
		return Failure(id, "OUTPUT_LIMIT", "plugin exceeded stdout/stderr limit")
	}
	// 再判超时/取消：callCtx 由外层 ctx 派生，外层取消时应报 CANCELLED 而非 TOOL_TIMEOUT。
	if callCtx.Err() != nil {
		code := "TOOL_TIMEOUT"
		if ctx.Err() != nil {
			code = "CANCELLED"
		}
		return Failure(id, code, "plugin process group stopped: "+callCtx.Err().Error())
	}
	// 非零退出：附带 stderr 摘要，便于定位插件崩溃原因。
	if err != nil {
		return Failure(id, "PROCESS_EXIT", err.Error()+" "+preview(stderr.String(), 500))
	}

	// 插件回包必须是最小协议对象；ok 用指针接收，才能区分 false 与“字段缺失”。
	var wire struct {
		ProtocolVersion int             `json:"protocol_version"`
		CallID          string          `json:"call_id"`
		OK              *bool           `json:"ok"`
		Result          json.RawMessage `json:"result"`
		Error           *ToolError      `json:"error"`
	}
	if err = DecodeStrict(stdout.Bytes(), &wire); err != nil {
		return Failure(id, "PROTOCOL_ERROR", err.Error())
	}
	// call_id 必须回显本次调用 id，防止并发或串包时把别的结果当成自己的。
	if wire.ProtocolVersion != 1 || wire.CallID != id || wire.OK == nil {
		return Failure(id, "PROTOCOL_ERROR", "missing/invalid version, call_id or ok")
	}
	// 成功与失败的字段组合必须严格互斥，避免“既成功又报错”这类模糊回包。
	if *wire.OK {
		if wire.Result == nil || wire.Error != nil {
			return Failure(id, "PROTOCOL_ERROR", "success requires result and no error")
		}
	} else if wire.Error == nil || wire.Error.Code == "" || wire.Error.Message == "" || wire.Result != nil {
		return Failure(id, "PROTOCOL_ERROR", "failure requires code/message and no result")
	}
	return Response{ProtocolVersion: wire.ProtocolVersion, CallID: wire.CallID, OK: *wire.OK, Result: wire.Result, Error: wire.Error, Source: "plugin"}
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

// boundedBuffer 限制输出缓冲区大小，防止无界增长。
type boundedBuffer struct {
	// Do not embed bytes.Buffer: promoted ReadFrom lets io.Copy bypass Write.
	buffer   bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

// Bytes/String 返回已缓存的输出；发生溢出时内容是被截断的。
func (b *boundedBuffer) Bytes() []byte  { return b.buffer.Bytes() }
func (b *boundedBuffer) String() string { return b.buffer.String() }

// Write 在剩余空间不足时只写入可容纳部分并取消整个调用：
// 返回错误可让 io.Copy 立即停止，而不是继续读取无界输出。
func (b *boundedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buffer.Len()
	if len(p) > room {
		b.buffer.Write(p[:room])
		b.overflow = true
		b.cancel()
		return room, fmt.Errorf("output limit exceeded")
	}
	return b.buffer.Write(p)
}

// preview 按 rune 截断错误摘要，避免把多字节字符切成非法 UTF-8。
func preview(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}
