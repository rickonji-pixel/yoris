package harness

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/approval"
	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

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
	executor        *executorClient
	commandJobs     map[string]bool
	cleanupCommands bool
	peers           map[string]*mcpPeer
	builtins        map[string]builtinTool
	checkpoint      *TaskStore
	reviewPurpose   string // host-only recovery inspection constraint
	Reviewer        ReviewFunc
	Goal            string
	StepID          int // 当前 task 内的模型 step；直接调用工具时为 0。
	Store           *Store
	Timeout         time.Duration
	Approve         func(context.Context, ApprovalRequest) bool
	denied          map[string]bool // 本 task 内用户明确拒绝的工具与完整参数指纹
	Emit            func(Event)
}

var toolLog = slog.New(slog.NewJSONHandler(os.Stderr, nil))

// Limit individual log records. Large canonical results are available through
// the receipt entry and its object reference even if the collector drops a log.
func logValue(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "invalid json"
	}
	if len(b) > 8192 {
		return map[string]any{"bytes": len(b), "sha256": taskstate.Hash(b)}
	}
	return json.RawMessage(b)
}

// event 在配置了回调时转发运行事件；Emit 为空时静默忽略。
func (r *Runner) event(e Event) {
	if e.StepID == 0 {
		e.StepID = r.StepID
	}
	if d := r.checkpoint; d != nil && d.DB != nil && d.DB.IsMySQL() && (e.Type == "tool_start" || e.Type == "tool_result" || e.Type == "tool_rejected") {
		id := e.CallID
		if id == "" && e.Response != nil {
			id = e.Response.CallID
		}
		pos, attempt := -1, 0
		if p := d.State.CurrentStep; p != nil {
			for i, c := range p.Calls {
				if c.ID == id {
					pos = i + 1
					attempt = c.Attempts
					break
				}
			}
			if p.RecoveryProbe != nil && p.RecoveryProbe.Call.ID == id {
				attempt = p.RecoveryProbe.Call.Attempts
			}
		}
		if e.Type == "tool_start" {
			attempt++
		}
		toolLog.Info(e.Type, "session_id", d.State.SessionID, "task_id", d.State.ID, "step_no", e.StepID, "position_no", pos, "call_id", id, "attempt", attempt, "tool", e.Tool, "arguments", logValue(e.Arguments), "response", logValue(e.Response), "duration_ms", e.Milliseconds)
	}
	if r.Emit != nil {
		r.Emit(e)
	}
}

// Call 执行一次工具调用的完整生命周期：重读插件 -> 校验 -> 冻结 payload -> 审批 ->
// 审批后复查 -> 原生执行或 MCP tools/call -> 结果校验。
func (r *Runner) Call(ctx context.Context, b Binding, args map[string]any, id string) (resp Response) {
	start := time.Now()
	name := mcpclient.ModelToolName(b.PluginID, b.Tool.Name)
	// started 表示工具已进入执行或发送阶段，失败时不能假设没有副作用。
	started := false
	r.event(Event{Type: "tool_start", CallID: id, Tool: name, Arguments: args})

	// 统一收尾：补 effects_unknown 提示，并保证每次调用恰好发出一个终态事件。
	defer func() {
		if started && !resp.OK && resp.Source == "host" {
			resp.EffectsUnknown = true
			// 可能有副作用的失败不能盲目重试；是否询问用户不影响这个判断。
			resp.UnsafeToRetry = b.Tool.Effect != EffectRead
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
		if err := r.connectExecutor(ctx); err != nil {
			return Failure(id, "EXECUTOR_UNAVAILABLE", err.Error())
		}
		definition, found := r.builtinRegistry()[b.Tool.Name]
		if !found {
			return Failure(id, "UNKNOWN_TOOL", "unknown builtin tool")
		}
		if b.Tool.Name != "current_time" && definition.Execute != nil {
			if _, remote := toolspec.Definitions(r.executor != nil && r.executor.info.Backend == "docker")[b.Tool.Name]; remote {
				if err := r.connectExecutor(ctx); err != nil {
					return Failure(id, "EXECUTOR_UNAVAILABLE", err.Error())
				}
				if r.executor == nil {
					return Failure(id, "EXECUTOR_UNAVAILABLE", "configure independent executor; no local fallback")
				}
			}
		}
		native = &definition
		b.Tool = definition.Tool
		p = Plugin{Manifest: Manifest{ID: builtinID, Version: "1"}, Enabled: true, Config: map[string]any{}}
	} else {
		if err := r.connectExecutor(ctx); err != nil {
			return Failure(id, "EXECUTOR_UNAVAILABLE", err.Error())
		}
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
	workspace := r.Store.Workspace
	if native != nil && r.executor != nil && b.Tool.Name != "current_time" && !isTaskTool(b.Tool.Name) {
		workspace = r.executor.info.Workspace
		p.Config = map[string]any{"execution_backend": r.executor.info.Backend, "executor_id": r.executor.info.ID, "executor_identity": r.executor.info.Identity, "executor_instance": r.executor.info.Instance}
	}
	payload, err := json.Marshal(Invocation{ProtocolVersion: 1, CallID: id, Tool: b.Tool.Name, Arguments: args, Config: p.Config, Workspace: workspace})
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
	identity := signature(struct {
		Name    string
		Payload json.RawMessage
	}{name, payload})
	approvalBinding := r.approvalBinding(name, invocation, native != nil)
	if r.checkpoint != nil {
		c := r.checkpoint.State.Call(id)
		if c != nil {
			if c.Identity != "" && c.Identity != identity {
				return Failure(id, "RECOVERY_REQUIRED", "tool arguments/configuration changed")
			}
			if c.Status == "done" && c.Result != nil {
				return *c.Result
			}
			if c.Status == "inflight" {
				return Failure(id, "RECOVERY_REQUIRED", "execution outcome unknown")
			}
		}
	}
	key := approval.InvocationKey(name, invocation.Arguments)
	decision := Decision{Action: Ask, Source: "fallback", Reason: "审批模型未配置，需要人工确认"}
	// A saved human request remains authoritative. Re-running model review must
	// neither bypass a pending question nor override an already submitted choice.
	savedApproval := false
	if r.checkpoint != nil {
		old, e := r.checkpoint.DB.ControlMetadata(r.approvalID(id, approvalBinding))
		if e != nil && e != sql.ErrNoRows {
			return Failure(id, "PERSISTENCE_ERROR", e.Error())
		}
		if e == nil {
			savedApproval = true
			decision = Decision{Action: Ask, Source: "saved_request", Reason: "继续处理已保存的审批请求"}
			if old.Decision == "approve" {
				decision = Decision{Action: Allow, Source: "user", Reason: "用户已批准这次具体调用"}
			}
			if old.Decision == "reject" {
				if r.denied == nil {
					r.denied = map[string]bool{}
				}
				r.denied[key] = true
			}
		}
	}
	if !savedApproval && !r.denied[key] && native != nil && native.Approval == ApprovalAuto {
		decision = Decision{Action: Allow, Source: "program", Reason: "宿主注册的内置工具，按预设权限自动通过"}
	} else if !savedApproval && !r.denied[key] && r.Reviewer != nil {
		var reviewCopy Invocation
		_ = DecodeStrict(payload, &reviewCopy)
		environment := r.executionContext(invocation, b, native != nil || peer != nil && peer.remote != nil)
		decision = r.Reviewer(ctx, ReviewInput{Purpose: r.reviewPurpose, Execution: environment, Goal: r.Goal, Tool: name, Description: b.Tool.Description, Arguments: reviewCopy.Arguments, Effect: b.Tool.Effect, Annotations: b.Tool.Annotations, Workspace: invocation.Workspace, Config: approvalConfig(invocation.Config)})
	}
	if decision.Action != Allow && decision.Action != Ask && decision.Action != Deny {
		decision = Decision{Action: Ask, Source: "fallback", Reason: "审批决定无效，需要人工确认"}
	}
	if err = ctx.Err(); err != nil {
		return Failure(id, "CANCELLED", err.Error())
	}
	if r.denied[key] {
		decision = Decision{Action: Deny, Source: "user_denial", Reason: "本 task 中已拒绝相同工具及参数"}
	}
	r.event(Event{Type: "approval_decision", CallID: id, Tool: name, Decision: &decision})
	switch decision.Action {
	case Deny:
		if decision.Source != "user_denial" {
			return Failure(id, "REVIEW_DENIED", decision.Reason)
		}
		return Failure(id, "USER_DENIED", "same tool and arguments were denied in this task; a revised request requires a new approval decision")
	case Ask:
		approvalContext := &ApprovalContext{PluginID: p.Manifest.ID, Version: p.Manifest.Version, Workspace: invocation.Workspace, Config: approvalConfig(invocation.Config), Execution: r.executionContext(invocation, b, native != nil || peer != nil && peer.remote != nil)}
		request := ApprovalRequest{Step: r.StepID, CallID: id, Tool: name, Arguments: invocation.Arguments, Context: approvalContext, Reason: decision.Reason}
		r.event(Event{Type: "approval_required", CallID: id, Tool: name, Arguments: request.Arguments, Approval: approvalContext, Decision: &decision})
		if r.Approve == nil {
			return Failure(id, "APPROVAL_REQUIRED", "operation requires approval but no approver is configured")
		}
		approved, err := r.durableApprove(ctx, request, approvalBinding)
		if ctx.Err() != nil {
			return Failure(id, "CANCELLED", ctx.Err().Error())
		}
		if err != nil {
			return Failure(id, "PERSISTENCE_ERROR", err.Error())
		}
		if r.checkpoint != nil {
			r.checkpoint.State.Status = "running"
			r.checkpoint.State.PauseReason = ""
			if e := r.checkpoint.Save(); e != nil {
				return Failure(id, "PERSISTENCE_ERROR", e.Error())
			}
		}
		if err = ctx.Err(); err != nil {
			return Failure(id, "CANCELLED", err.Error())
		}
		if !approved {
			if r.denied == nil {
				r.denied = map[string]bool{}
			}
			r.denied[key] = true
			if r.checkpoint != nil {
				r.checkpoint.State.Denied = r.denied
				if e := r.checkpoint.Save(); e != nil {
					return Failure(id, "PERSISTENCE_ERROR", e.Error())
				}
			}
			return Failure(id, "USER_DENIED", "user declined this tool and arguments; only a revised request may be submitted for approval")
		}
		userDecision := Decision{Action: Allow, Source: "user", Reason: "用户批准本次操作"}
		r.event(Event{Type: "approved", CallID: id, Tool: name, Decision: &userDecision})
	}

	timeout := r.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
		if b.Tool.Name == "request_permissions" {
			timeout = 30 * time.Second
		}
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
	if r.checkpoint != nil {
		if e := r.checkpoint.CheckControl(); e != nil {
			return Failure(id, "CANCELLED", e.Error())
		}
		c := r.checkpoint.State.Call(id)
		if c == nil {
			if r.checkpoint.State.CurrentStep == nil {
				r.checkpoint.State.CurrentStep = &taskstate.Step{Number: r.StepID, Phase: "tools"}
			}
			raw, _ := json.Marshal(invocation.Arguments)
			r.checkpoint.State.CurrentStep.Calls = append(r.checkpoint.State.CurrentStep.Calls, taskstate.Call{ID: id, Tool: name, Arguments: raw, Status: "pending"})
			c = r.checkpoint.State.Call(id)
		}
		previous := *c
		c.Status = "inflight"
		c.Identity = identity
		c.Invocation = &execution
		c.Attempts++
		c.Semantics = "unknown"
		if native != nil {
			c.Semantics = toolspec.BuiltinSemantics(b.Tool.Name)
		}
		previousEffect := r.checkpoint.State.LastEffectStep
		stepNumber := r.checkpoint.State.CurrentStep.Number
		effectStep := 0
		if previousEffect != nil {
			effectStep = *previousEffect
		} else if r.checkpoint.State.Calls > 0 {
			// A checkpoint created before effect tracking has no proof about
			// earlier calls. Retain a conservative recovery boundary.
			effectStep = stepNumber
		}
		if c.Semantics != "no_effect" {
			effectStep = max(effectStep, stepNumber)
		}
		r.checkpoint.State.LastEffectStep = &effectStep
		if err := r.checkpoint.save(true); err != nil {
			r.checkpoint.State.LastEffectStep = previousEffect
			if errors.Is(err, taskdb.ErrDispatchCancelled) {
				*c = previous
				return Failure(id, "TASK_CANCELLED", err.Error())
			}
			return Failure(id, "PERSISTENCE_ERROR", err.Error())
		}
		// Persisting the intent can outlast the lease (e.g. a slow commit).
		// A successor owns recovery of that intent; a stale caller must not send it.
		if r.checkpoint.grant != nil {
			if err := r.checkpoint.DB.CheckLease(callCtx, *r.checkpoint.grant); err != nil {
				return Failure(id, "PERSISTENCE_ERROR", err.Error())
			}
		}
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
	if r.checkpoint != nil {
		// A host transport error does not prove failure: leave the intent unresolved.
		if !response.OK && (response.Source == "host" || response.EffectsUnknown) {
			return response
		}
		if err := r.checkpoint.CompleteCall(id, response); err != nil {
			return Failure(id, "PERSISTENCE_ERROR", err.Error())
		}
		if err := r.checkpoint.Save(); err != nil {
			return Failure(id, "PERSISTENCE_ERROR", err.Error())
		}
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

// Execution metadata is supplied by the authenticated manager, never by a plugin.
func (r *Runner) executionContext(in Invocation, b Binding, remote bool) map[string]any {
	env := map[string]any{"backend": "trusted-host", "workspace": in.Workspace}
	if r.executor == nil || !remote {
		return env
	}
	env["backend"], env["workspace"] = r.executor.info.Backend, r.executor.info.Workspace
	permission, _ := in.Arguments["permission_id"].(string)
	if b.PluginID != "builtin" {
		permission = r.executor.mcpPermissions[b.PluginID]
	}
	if raw := r.executor.permissions[permission]; len(raw) > 0 {
		var applied map[string]any
		if json.Unmarshal(raw, &applied) == nil {
			env["applied_permission"] = applied
		}
	}
	return env
}
