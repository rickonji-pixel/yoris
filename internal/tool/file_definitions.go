package tool

import (
	"encoding/json"
)

func FileDefinitions() map[string]Definition {
	out := map[string]Definition{}
	for _, name := range []string{"list", "find", "grep", "read_file", "write_file", "edit_file", "mkdir"} {
		properties := map[string]any{"path": map[string]string{"type": "string", "description": "workspace 内相对路径；目录操作可用 ."}}
		required := []string{"path"}
		effect := EffectRead
		approval := ApprovalAuto
		description := "在 workspace 内操作，拒绝隐藏路径、凭据文件、符号链接和越界路径。读取最多256KiB，扫描最多5000项，结果最多100项。"
		switch name {
		case "list":
			description = "列出目录的直接子项。" + description
		case "find":
			description = "按文件名包含 query 搜索目录树。" + description
			properties["query"] = map[string]string{"type": "string"}
			required = append(required, "query")
		case "grep":
			properties["query"] = map[string]string{"type": "string", "description": "搜索关键字或正则表达式"}
			properties["regex"] = map[string]any{"type": "boolean", "description": "false 为字面匹配（默认），true 为正则"}
			properties["ignore_case"] = map[string]any{"type": "boolean", "description": "是否忽略大小写（rg -i）"}
			properties["glob"] = map[string]any{"type": "string", "description": "可选 rg --glob 文件过滤（如 *.go、!*_test.go）"}
			properties["context_lines"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 5, "description": "命中行前后附带上下文行数（0-5，仅 content 模式生效）"}
			properties["output_mode"] = map[string]any{"type": "string", "enum": []string{"content", "files_with_matches", "count"}, "description": "输出模式：content（默认，返回命中行）、files_with_matches（仅返回文件路径，省 token）、count（每文件命中数）"}
			properties["max_results"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "最大返回条数（默认 50，上限 200）"}
			description = "通过原生 rg 搜索 UTF-8 文本，支持字面/正则、忽略大小写、glob 过滤、上下文行及 files_with_matches/count 模式；不跟随符号链接，自动跳过常见构建/依赖目录，单次响应上限 12KiB。" + description
			required = []string{"query"}
		case "read_file":
			properties["start_line"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000}
			properties["max_lines"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 500}
			description = "读取 UTF-8 文件，默认返回 250 行（最多 500 行、单页最多 16KiB），大文件最多 8MiB，截断时返回 next_start_line 供按行分页。" + description
		case "mkdir":
			description = "创建单层目录，父目录必须存在，不覆盖。" + description
			effect = EffectWrite
		case "edit_file":
			description = "精确替换文件中唯一出现的 old_text 为 new_text；原文不匹配或多次匹配则拒绝。文件最多256KiB，保留权限，临时文件加原子替换；需要审批。" + description
			properties["old_text"] = map[string]any{"type": "string", "minLength": 1}
			properties["new_text"] = map[string]string{"type": "string"}
			required = append(required, "old_text", "new_text")
			effect = EffectWrite
			approval = ApprovalReview
		case "write_file":
			description = "创建 UTF-8 文件，最多256KiB，父目录必须存在，绝不覆盖已有文件。" + description
			properties["content"] = map[string]string{"type": "string"}
			required = append(required, "content")
			effect = EffectWrite
		}
		schema, _ := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false})
		out[name] = Definition{Tool: Tool{Name: name, Description: description, Effect: effect, InputSchema: ToolSchema(schema)}, Approval: approval}

	}
	return out
}
