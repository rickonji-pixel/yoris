package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"unicode/utf8"
)

func safeLocalPath(p string) bool {
	if !fs.ValidPath(p) {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if s != "." && (strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".pem") || s == "id_rsa" || s == "id_ed25519") {
			return false
		}
	}
	return true
}
func fileBuiltins() map[string]builtinTool {
	out := map[string]builtinTool{}
	for _, name := range []string{"list", "find", "grep", "read_file", "write_file"} {
		properties := map[string]any{"path": map[string]string{"type": "string", "description": "workspace 内相对路径；目录操作可用 ."}}
		required := []string{"path"}
		effect := EffectRead
		description := "在 workspace 内操作，拒绝隐藏路径、凭据文件、符号链接和越界路径。读取最多256KiB，扫描最多5000项，结果最多100项。"
		switch name {
		case "list":
			description = "列出目录的直接子项。" + description
		case "find":
			description = "按文件名包含 query 搜索目录树。" + description
			properties["query"] = map[string]string{"type": "string"}
			required = append(required, "query")
		case "grep":
			description = "按 query 字面文本搜索目录树的 UTF-8 文本，返回路径、行号和片段。" + description
			properties["query"] = map[string]string{"type": "string"}
			required = append(required, "query")
		case "read_file":
			description = "读取 UTF-8 文件。" + description
		case "write_file":
			description = "创建 UTF-8 文件，最多256KiB，父目录必须存在，绝不覆盖已有文件。" + description
			properties["content"] = map[string]string{"type": "string"}
			required = append(required, "content")
			effect = EffectWrite
		}
		schema, _ := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false})
		out[name] = builtinTool{Tool: Tool{Name: name, Description: description, Effect: effect, InputSchema: ToolSchema(schema)}, Approval: ApprovalAuto, Execute: func(ctx context.Context, in Invocation) Response {
			result, err := runFileTool(ctx, in)
			if err != nil {
				return Response{ProtocolVersion: 1, CallID: in.CallID, Source: "builtin", Error: &ToolError{Code: "FILE_ERROR", Message: err.Error()}}
			}
			b, _ := json.Marshal(result)
			return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Source: "builtin", Result: b}
		}}
	}
	return out
}
func runFileTool(ctx context.Context, in Invocation) (any, error) {
	p, _ := in.Arguments["path"].(string)
	if !safeLocalPath(p) {
		return nil, fmt.Errorf("path is outside allowed workspace or hidden/sensitive")
	}
	root, err := os.OpenRoot(in.Workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// Reject links in every component, including links staying inside the root.
	current := ""
	for _, part := range strings.Split(p, "/") {
		current = path.Join(current, part)
		st, e := root.Lstat(current)
		if e != nil {
			if in.Tool == "write_file" && current == p && os.IsNotExist(e) {
				break
			}
			return nil, e
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlinks are not allowed")
		}
	}
	read := func(p string) (string, error) {
		f, e := root.OpenFile(p, os.O_RDONLY|sysNoFollow, 0)
		if e != nil {
			return "", e
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil {
			return "", e
		}
		if !st.Mode().IsRegular() {
			return "", fmt.Errorf("not a regular file")
		}
		b, e := io.ReadAll(io.LimitReader(f, 256*1024+1))
		if e != nil {
			return "", e
		}
		if len(b) > 256*1024 || !utf8.Valid(b) || strings.ContainsRune(string(b), 0) {
			return "", fmt.Errorf("file is too large or not UTF-8 text")
		}
		return string(b), nil
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	switch in.Tool {
	case "read_file":
		s, e := read(p)
		return map[string]any{"path": p, "content": s}, e
	case "write_file":
		s := in.Arguments["content"].(string)
		if len(s) > 256*1024 {
			return nil, fmt.Errorf("content exceeds 256KiB")
		}
		f, e := root.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|sysNoFollow, 0600)
		if e != nil {
			return nil, e
		}
		_, e = f.WriteString(s)
		if e == nil {
			e = f.Sync()
		}
		ce := f.Close()
		if e == nil {
			e = ce
		}
		if e != nil {
			return nil, fmt.Errorf("write result uncertain, inspect %s before retry: %w", p, e)
		}
		return map[string]any{"path": p, "bytes": len(s)}, nil
	}
	results := []any{}
	scanned := 0
	limited := false
	query, _ := in.Arguments["query"].(string)
	if (in.Tool == "find" || in.Tool == "grep") && query == "" {
		return nil, fmt.Errorf("query must not be empty")
	}
	err = fs.WalkDir(root.FS(), p, func(name string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		scanned++
		if scanned > 5000 || len(results) >= 100 {
			limited = true
			return fs.SkipAll
		}
		if !safeLocalPath(name) || d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if name == p {
			return nil
		}
		if in.Tool == "list" {
			results = append(results, map[string]any{"path": name, "directory": d.IsDir()})
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if in.Tool == "find" && strings.Contains(path.Base(name), query) {
			results = append(results, map[string]any{"path": name, "directory": d.IsDir()})
		}
		if in.Tool == "grep" && !d.IsDir() {
			s, e := read(name)
			if e != nil {
				return nil
			}
			for i, line := range strings.Split(s, "\n") {
				if strings.Contains(line, query) {
					results = append(results, map[string]any{"path": name, "line": i + 1, "text": preview(line, 300)})
					if len(results) >= 100 {
						limited = true
						return fs.SkipAll
					}
				}
			}
		}
		return nil
	})
	return map[string]any{"results": results, "scanned": scanned, "limited": limited}, err
}
