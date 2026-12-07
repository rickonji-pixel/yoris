package tool

import (
	"encoding/json"
	"strings"
)

func IntegerArg(args map[string]any, key string, fallback int) int {
	if n, ok := args[key].(json.Number); ok {
		v, ok := NumericValue(n)
		if ok && v.IsInt() && v.Num().IsInt64() {
			return int(v.Num().Int64())
		}
		return fallback
	}
	if n, ok := args[key].(float64); ok {
		return int(n)
	}
	if n, ok := args[key].(int); ok {
		return n
	}
	return fallback
}
func CommandDefinitions() map[string]Definition {
	defs := map[string]struct {
		description, schema string
		effect              Effect
		approval            ApprovalMode
	}{
		"exec_command": {"在执行器绑定工作区运行 /bin/sh -c 命令，用于 Git、编译、测试和脚本。命令拥有执行器系统账户权限，并不受文件工具的路径过滤限制；必须审批。返回 job_id、输出、退出码或 running；长期命令随后 poll_command。输出最多256KiB，超限终止进程组；最长600秒。", `{"type":"object","properties":{"command":{"type":"string","minLength":1,"maxLength":32768},"timeout_seconds":{"type":"integer","minimum":1,"maximum":600},"yield_ms":{"type":"integer","minimum":0,"maximum":5000}},"required":["command"],"additionalProperties":false}`, EffectUnknown, ApprovalReview},
		"poll_command": {"读取本执行器命令的输出和退出码，cursor 为上次返回的 next_cursor（字节偏移）。最多等待5秒。", `{"type":"object","properties":{"job_id":{"type":"string"},"cursor":{"type":"integer","minimum":0,"maximum":262144},"wait_ms":{"type":"integer","minimum":0,"maximum":5000}},"required":["job_id"],"additionalProperties":false}`, EffectRead, ApprovalAuto},
		"stop_command": {"停止指定命令及其进程组，保留已产生的文件与输出。", `{"type":"object","properties":{"job_id":{"type":"string"}},"required":["job_id"],"additionalProperties":false}`, EffectWrite, ApprovalReview},
	}
	out := map[string]Definition{}
	for name, d := range defs {
		out[name] = Definition{Tool: Tool{Name: name, Description: d.description, Effect: d.effect, InputSchema: ToolSchema(d.schema)}, Approval: d.approval}
	}
	return out
}
func executionDefinitions() map[string]Definition {
	out := FileDefinitions()
	for n, t := range CommandDefinitions() {
		out[n] = t
	}
	return out
}
func PermissionDefinition() Definition {
	return Definition{Approval: ApprovalReview, Tool: Tool{Name: "request_permissions", Effect: EffectUnknown, Description: "申请额外文件目录或网络权限。独立审批模型可允许/拒绝，不确定才询问用户。批准后实际准备受限执行环境，返回permission_id及挂载路径；后续工具引用permission_id才使用该环境。默认仅一次调用，TTL最多600秒；不会直接执行业务命令，也不会绕过沙盒。", InputSchema: ToolSchema(`{"type":"object","properties":{"reason":{"type":"string","minLength":1,"maxLength":2000},"mcp_server":{"type":"string","description":"可选：为该本地MCP服务配置权限并在下一次调用重启服务，必须scope=task"},"filesystem":{"type":"array","maxItems":8,"items":{"type":"object","properties":{"path":{"type":"string"},"access":{"type":"string","enum":["read","write"]}},"required":["path","access"],"additionalProperties":false}},"network":{"type":"array","maxItems":8,"items":{"type":"string","description":"精确域名:80或域名:443，不允许IP/通配符"}},"scope":{"type":"string","enum":["call","task"]},"ttl_seconds":{"type":"integer","minimum":1,"maximum":600}},"required":["reason"],"additionalProperties":false}`)}}
}

func Definitions(sandbox bool) map[string]Definition {
	out := executionDefinitions()
	defer func() {
		for n, d := range out {
			d.Tool.ExecutionSemantics = BuiltinSemantics(n)
			out[n] = d
		}
	}()
	if !sandbox {
		return out
	}
	out["request_permissions"] = PermissionDefinition()
	out["current_time"] = Definition{Tool: Tool{Name: "current_time", Description: "读取沙盒执行环境时间。", Effect: EffectRead, InputSchema: ToolSchema(`{"type":"object","properties":{},"additionalProperties":false}`)}, Approval: ApprovalAuto}
	for name, t := range out {
		if name == "request_permissions" || name == "poll_command" || name == "stop_command" {
			continue
		}
		var schema map[string]any
		json.Unmarshal(t.Tool.InputSchema, &schema)
		properties := schema["properties"].(map[string]any)
		properties["permission_id"] = map[string]any{"type": "string", "description": "request_permissions返回的同任务权限编号；省略使用默认离线工作区"}
		t.Tool.InputSchema = SchemaOf(schema)
		if _, file := FileDefinitions()[name]; file {
			t.Tool.Description = strings.ReplaceAll(t.Tool.Description, "拒绝隐藏路径、凭据文件、符号链接和越界路径", "包含工作区隐藏文件；拒绝符号链接和未授权越界路径")
			t.Tool.Description += " 额外目录使用权限结果中的/extra/N路径。"
		}
		if name == "exec_command" {
			t.Tool.Description = "在Linux沙盒/workspace运行命令，默认只有当前工作区读写权限且无外网；需审批。可指定已批准permission_id。返回job_id、输出及退出码；后台用poll_command，最多600秒，输出上限256KiB。"
		}
		out[name] = t
	}
	return out
}
