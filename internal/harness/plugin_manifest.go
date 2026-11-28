package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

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
	if m.ProtocolVersion != 1 || !toolspec.ValidName(m.ID) || m.ID == builtinID || m.Name == "" || m.Version == "" || m.Description == "" {
		return m, fmt.Errorf("invalid plugin identity or unsupported protocol")
	}

	// entry 固定为 [解释器名, 相对脚本]：解释器名不允许带路径，避免直接指定绝对可执行文件。
	if len(m.Entry) != 2 || m.Entry[0] == "" || strings.ContainsAny(m.Entry[0], "/\\") {
		return m, fmt.Errorf("entry must be [interpreter-name, relative-script]")
	}
	if m.Entry[1] == "." || filepath.IsAbs(m.Entry[1]) || toolspec.Escapes(m.Entry[1]) {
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
	if err != nil || toolspec.Escapes(rel) {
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
		if !toolspec.ValidName(t.Name) || t.Description == "" || len(m.ID+"__"+t.Name) > 64 || seen[t.Name] {
			return m, fmt.Errorf("invalid or duplicate tool %s", t.Name)
		}
		seen[t.Name] = true
		if err = t.InputSchema.Check(); err != nil {
			return m, fmt.Errorf("tool %s: %w", t.Name, err)
		}
	}
	return m, nil
}

// Escapes 判断相对路径是否越过根目录（".." 或以 ".."+分隔符开头）或直接是绝对路径。
