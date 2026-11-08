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
			properties["regex"] = map[string]string{"type": "boolean"}
			description = "通过 rg 搜索 UTF-8 文本，默认字面匹配，regex=true 使用正则；忽略隐藏目录和常见依赖/构建目录，不读取 .gitignore，返回路径、行号和片段。" + description
			properties["query"] = map[string]string{"type": "string"}
			required = append(required, "query")
		case "read_file":
			properties["start_line"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000}
			properties["max_lines"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 2000}
			description = "读取 UTF-8 文件，可用 start_line/max_lines 按行分页，大文件最多8MiB、每页最多256KiB，返回实际行范围与是否截断。" + description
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
