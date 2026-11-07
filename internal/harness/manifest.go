package harness

import (
	"encoding/json"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Schema is the flat local configuration form. MCP tool inputs use ToolSchema.
// 配置只支持扁平对象；MCP 工具参数单独使用完整 JSON Schema 校验。
type Schema struct {
	Type                 string              `json:"type"`
	Properties           map[string]Property `json:"properties"`
	Required             []string            `json:"required,omitempty"`
	AdditionalProperties *bool               `json:"additionalProperties"`
}
type Property struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Enum        []any  `json:"enum,omitempty"`
}
type Tool struct {
	Name         string               `json:"name"`
	Description  string               `json:"description"`
	Effect       Effect               `json:"effect"`
	InputSchema  ToolSchema           `json:"input_schema"`
	Annotations  *mcp.ToolAnnotations `json:"annotations,omitempty"`
	OutputSchema ToolSchema           `json:"output_schema,omitempty"`
}

// UnmarshalJSON 将旧清单一次性转换；运行时和输出只使用 effect。
func (t *Tool) UnmarshalJSON(data []byte) error {
	type current Tool
	var wire struct {
		current
		Legacy *bool `json:"requires_confirmation"`
	}
	if err := DecodeStrict(data, &wire); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	_, hasLegacy := fields["requires_confirmation"]
	_, hasEffect := fields["effect"]
	if hasLegacy && hasEffect {
		return fmt.Errorf("tool cannot declare both effect and requires_confirmation")
	}
	*t = Tool(wire.current)
	if wire.Legacy != nil {
		if *wire.Legacy {
			t.Effect = EffectUnknown // 旧布尔值只表示需审批，无法推导是否普通写入。
		} else {
			t.Effect = EffectRead
		}
	}
	if t.Effect == "" {
		t.Effect = EffectUnknown
	}
	if t.Effect != EffectRead && t.Effect != EffectWrite && t.Effect != EffectDestructive && t.Effect != EffectUnknown {
		return fmt.Errorf("invalid tool effect %q", t.Effect)
	}
	return nil
}

// Manifest 插件清单，描述插件的基本信息、权限、配置模式、工具等。
type Manifest struct {
	ProtocolVersion int            `json:"protocol_version"`
	Transport       string         `json:"transport,omitempty"`
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Version         string         `json:"version"`
	Description     string         `json:"description"`
	Entry           []string       `json:"entry"`
	Permissions     []string       `json:"permissions"`
	ConfigSchema    Schema         `json:"config_schema"`
	DefaultConfig   map[string]any `json:"default_config"`
	Tools           []Tool         `json:"tools"`
}

var identifier = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// validName 限定小写标识符且禁止 "__"，保证工具全名 “插件__工具” 可以被无歧义拆分。
func validName(s string) bool { return identifier.MatchString(s) && !strings.Contains(s, "__") }

// Check 校验 schema 形状本身：只能拒绝未知字段的扁平 object，且 enum 类型必须与声明一致。
func (s Schema) Check() error {
	if s.Type != "object" || s.Properties == nil || s.AdditionalProperties == nil || *s.AdditionalProperties {
		return fmt.Errorf("schema needs type=object, properties and additionalProperties=false")
	}

	for key, p := range s.Properties {
		if key == "" {
			return fmt.Errorf("empty property name")
		}
		switch p.Type {
		case "string", "integer", "number", "boolean":
		default:
			return fmt.Errorf("property %s: unsupported type %s", key, p.Type)
		}
		if p.Enum != nil && len(p.Enum) == 0 {
			return fmt.Errorf("property %s: enum must not be empty", key)
		}
		for _, v := range p.Enum {
			if !matchesType(p.Type, v) {
				return fmt.Errorf("property %s: enum type mismatch", key)
			}
		}
	}

	// required 必须指向已声明属性且不能重复，否则校验逻辑会自相矛盾。
	seen := map[string]bool{}
	for _, key := range s.Required {
		if _, ok := s.Properties[key]; !ok || seen[key] {
			return fmt.Errorf("invalid required property %s", key)
		}
		seen[key] = true
	}
	return nil
}

// matchesType 判断 JSON 值是否符合声明类型；integer 额外要求是 ±2^53-1 内的精确整数。
func matchesType(kind string, v any) bool {
	switch kind {
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := numericValue(v)
		return ok
	case "integer":
		n, ok := numericValue(v)
		return ok && n.IsInt() && new(big.Int).Abs(n.Num()).Cmp(big.NewInt(9007199254740991)) <= 0
	}
	return false
}

// Validate 校验一个具体对象；requireAll=false 用于禁用状态下逐步补齐配置的场景。
func (s Schema) Validate(v map[string]any, requireAll bool) error {
	if v == nil {
		return fmt.Errorf("expected JSON object, not null")
	}

	if requireAll {
		for _, key := range s.Required {
			if _, ok := v[key]; !ok {
				return fmt.Errorf("missing required field %s", key)
			}
		}
	}

	// additionalProperties=false 的等价实现：任何未声明字段都视为错误。
	for key, val := range v {
		p, ok := s.Properties[key]
		if !ok {
			return fmt.Errorf("unknown field %s", key)
		}
		if !matchesType(p.Type, val) {
			return fmt.Errorf("field %s must be %s", key, p.Type)
		}
		if len(p.Enum) > 0 {
			found := false
			for _, e := range p.Enum {
				if sameValue(val, e) {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("field %s is not in enum", key)
			}
		}
	}

	// Normalize only after every field passes. Python should receive integer 5,
	// not float 5.0, for an integer schema; all values are within the safe range.
	// 只有全部校验通过后才改写值，避免在校验失败时留下半归一化的对象。
	for key, val := range v {
		if s.Properties[key].Type == "integer" {
			n, _ := numericValue(val)
			v[key] = float64(n.Num().Int64())
		}
	}
	return nil
}

// ReadManifest 读取并全面校验 <dir>/plugin.json；返回的 Manifest 已补齐默认配置。
func ReadManifest(dir string) (Manifest, error) {
	var m Manifest
	path := filepath.Join(dir, "plugin.json")

	// 用 Lstat 拒绝符号链接，并限制 manifest 体积，避免把任意文件当 manifest 解析。
	info, err := os.Lstat(path)
	if err != nil {
		return m, err
	}
	if !info.Mode().IsRegular() || info.Size() > 128*1024 {
		return m, fmt.Errorf("manifest must be a regular file <=128 KiB")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err = DecodeStrict(data, &m); err != nil {
		return m, fmt.Errorf("manifest: %w", err)
	}

	// 身份与协议版本是最基本的门槛：没有它们后续的目录名、工具命名都无从校验。
	if m.ProtocolVersion != 1 || !validName(m.ID) || m.ID == builtinID || m.Name == "" || m.Version == "" || m.Description == "" {
		return m, fmt.Errorf("invalid plugin identity or unsupported protocol")
	}

	// entry 固定为 [解释器名, 相对脚本]：解释器名不允许带路径，避免直接指定绝对可执行文件。
	if len(m.Entry) != 2 || m.Entry[0] == "" || strings.ContainsAny(m.Entry[0], "/\\") {
		return m, fmt.Errorf("entry must be [interpreter-name, relative-script]")
	}
	if m.Entry[1] == "." || filepath.IsAbs(m.Entry[1]) || escapes(m.Entry[1]) {
		return m, fmt.Errorf("entry script escapes plugin directory")
	}

	script, err := os.Lstat(filepath.Join(dir, m.Entry[1]))
	if err != nil || !script.Mode().IsRegular() {
		return m, fmt.Errorf("entry script missing or not regular")
	}

	// Resolve parent-directory symlinks too, not just the final script.
	// 解析真实路径后再比较相对位置：父目录是指向别处的符号链接也必须被拦住。
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return m, err
	}
	realScript, err := filepath.EvalSymlinks(filepath.Join(dir, m.Entry[1]))
	if err != nil {
		return m, err
	}
	rel, err := filepath.Rel(realDir, realScript)
	if err != nil || escapes(rel) {
		return m, fmt.Errorf("entry script escapes through symlink")
	}

	// ConfigSchema 描述 registry 中保存的插件配置，与每个工具的 InputSchema 是两套契约。
	if err = m.ConfigSchema.Check(); err != nil {
		return m, fmt.Errorf("config schema: %w", err)
	}
	if m.DefaultConfig == nil {
		m.DefaultConfig = map[string]any{}
	}
	// 默认配置允许不完整（requireAll=false），但已有的值必须类型正确。
	if err = m.ConfigSchema.Validate(m.DefaultConfig, false); err != nil {
		return m, fmt.Errorf("default config: %w", err)
	}

	if m.Transport != "stdio" {
		return m, fmt.Errorf("MCP stdio package required; migrate legacy plugins first")
	}

	// 工具名需全插件唯一，且 “插件__工具” 不超过 64 字符（模型侧函数名限制）。
	seen := map[string]bool{}
	for _, t := range m.Tools {
		if !validName(t.Name) || t.Description == "" || len(m.ID+"__"+t.Name) > 64 || seen[t.Name] {
			return m, fmt.Errorf("invalid or duplicate tool %s", t.Name)
		}
		seen[t.Name] = true
		if err = t.InputSchema.Check(); err != nil {
			return m, fmt.Errorf("tool %s: %w", t.Name, err)
		}
	}
	return m, nil
}

// escapes 判断相对路径是否越过根目录（".." 或以 ".."+分隔符开头）或直接是绝对路径。
func escapes(path string) bool {
	clean := filepath.Clean(path)
	return clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean)
}
