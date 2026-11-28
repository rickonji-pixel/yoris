package approval

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type Action string

const (
	Allow Action = "allow"
	Ask   Action = "ask"
	Deny  Action = "deny"
)

type Decision struct {
	Action Action `json:"action"`
	Source string `json:"source"`
	Reason string `json:"reason"`
}

// InvocationKey 不含 call_id；字段顺序、JSON 空白、1 与 1.0 不会改变同一请求身份。
// 递归处理嵌套参数，数字单独标注类型，避免与字符串发生碰撞。
func InvocationKey(tool string, args map[string]any) string {
	var normalize func(any) any
	normalize = func(v any) any {
		if number, ok := toolspec.NumericValue(v); ok {
			return []any{"number", number.RatString()}
		}
		switch x := v.(type) {
		case map[string]any:
			m := map[string]any{}
			for k, a := range x {
				m[k] = normalize(a)
			}
			return []any{"object", m}
		case []any:
			a := make([]any, len(x))
			for i, v := range x {
				a[i] = normalize(v)
			}
			return []any{"array", a}
		default:
			return []any{"value", v}
		}
	}
	values := normalize(args)
	data, _ := json.Marshal(values)
	return fmt.Sprintf("%s:%x", tool, sha256.Sum256(data))
}

// ApprovalRequest 直接交给终端或 Web，不再从展示事件中反向取审批上下文。
type ApprovalRequest struct {
	Step      int              `json:"step_no,omitempty"`
	RequestID string           `json:"request_id,omitempty"`
	CallID    string           `json:"call_id"`
	Tool      string           `json:"tool"`
	Arguments map[string]any   `json:"arguments"`
	Context   *ApprovalContext `json:"context"`
	Reason    string           `json:"reason"`
}

// ApprovalContext 是展示给审批人的元数据；Config 已脱敏，不含密钥。
type ApprovalContext struct {
	Execution map[string]any `json:"execution,omitempty"`
	PluginID  string         `json:"plugin_id"`
	Version   string         `json:"version"`
	Workspace string         `json:"workspace"`
	Config    map[string]any `json:"config"`
}
