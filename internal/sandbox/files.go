package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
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
func runFile(ctx context.Context, in toolspec.Invocation, root *os.Root, rg string) (any, error) {
	return runFilePolicy(ctx, in, root, rg, false)
}
func runFilePolicy(ctx context.Context, in toolspec.Invocation, root *os.Root, rg string, allowHidden bool) (any, error) {
	validPath := safeLocalPath
	if allowHidden {
		validPath = fs.ValidPath
	}

	p, _ := in.Arguments["path"].(string)
	if !validPath(p) {
		return nil, fmt.Errorf("path is outside allowed workspace or hidden/sensitive")
	}
	var err error

	// Reject links in every component, including links staying inside the root.
	current := ""
	for _, part := range strings.Split(p, "/") {
		current = path.Join(current, part)
		st, e := root.Lstat(current)
		if e != nil {
			if (in.Tool == "write_file" || in.Tool == "mkdir") && current == p && os.IsNotExist(e) {
				break
			}
			return nil, e
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlinks are not allowed")
		}
	}
	read := func(p string, limit int64) (string, error) {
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
		b, e := io.ReadAll(io.LimitReader(f, limit+1))
		if e != nil {
			return "", e
		}
		if int64(len(b)) > limit || !utf8.Valid(b) || strings.ContainsRune(string(b), 0) {
			return "", fmt.Errorf("file is too large or not UTF-8 text")
		}
		return string(b), nil
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	switch in.Tool {
	case "read_file":
		s, e := read(p, 8*1024*1024)
		if e != nil {
			return nil, e
		}
		lines := strings.SplitAfter(s, "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		start := toolspec.IntegerArg(in.Arguments, "start_line", 1)
		max := toolspec.IntegerArg(in.Arguments, "max_lines", 2000)
		if start > len(lines)+1 {
			return nil, fmt.Errorf("start_line exceeds file length")
		}
		var content strings.Builder
		end := start - 1
		for end < len(lines) && end < start-1+max {
			if content.Len()+len(lines[end]) > 256*1024 {
				break
			}
			content.WriteString(lines[end])
			end++
		}
		if end == start-1 && end < len(lines) {
			return nil, fmt.Errorf("single line exceeds 256KiB")
		}
		return map[string]any{"path": p, "content": content.String(), "start_line": start, "end_line": end, "total_lines": len(lines), "limited": end < len(lines)}, nil
	case "mkdir":
		if err := root.Mkdir(p, 0755); err != nil {
			return nil, err
		}
		if e := syncRootDirectory(root, path.Dir(p)); e != nil {
			return nil, fmt.Errorf("mkdir result uncertain: %w", e)
		}
		return map[string]any{"path": p}, nil
	case "edit_file":
		original, e := read(p, 256*1024)
		if e != nil {
			return nil, e
		}
		old := in.Arguments["old_text"].(string)
		replacement := in.Arguments["new_text"].(string)
		if old == "" || strings.Count(original, old) != 1 {
			return nil, fmt.Errorf("old_text must match exactly once; read the latest file first")
		}
		content := strings.Replace(original, old, replacement, 1)
		if len(content) > 256*1024 {
			return nil, fmt.Errorf("edited file exceeds 256KiB")
		}
		st, e := root.Stat(p)
		if e != nil {
			return nil, e
		}
		tmp := path.Join(path.Dir(p), ".edit-"+toolspec.NewID())
		f, e := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|sysNoFollow, st.Mode().Perm())
		if e != nil {
			return nil, e
		}
		defer root.Remove(tmp)
		_, e = f.WriteString(content)
		if e == nil {
			e = f.Chmod(st.Mode().Perm())
		}
		if e == nil {
			e = f.Sync()
		}
		ce := f.Close()
		if e == nil {
			e = ce
		}
		if e != nil {
			return nil, e
		}
		latest, e := read(p, 256*1024)
		if e != nil || latest != original {
			return nil, fmt.Errorf("file changed during edit; read again")
		}
		if e = ctx.Err(); e != nil {
			return nil, e
		}
		if e = root.Rename(tmp, p); e != nil {
			return nil, e
		}
		d, e := root.Open(path.Dir(p))
		if e != nil {
			return nil, fmt.Errorf("edit result uncertain: %w", e)
		}
		e = d.Sync()
		d.Close()
		if e != nil {
			return nil, fmt.Errorf("edit result uncertain: %w", e)
		}
		return map[string]any{"path": p, "bytes": len(content)}, nil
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
		if e := syncRootDirectory(root, path.Dir(p)); e != nil {
			return nil, fmt.Errorf("write result uncertain: %w", e)
		}
		return map[string]any{"path": p, "bytes": len(s)}, nil
	}
	results := []any{}
	skipped := 0
	type segment struct {
		path       string
		start, end int
	}
	segments := []segment{}
	var searchText strings.Builder
	lineCount := 0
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
		if !validPath(name) || d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if name == p && d.IsDir() {
			return nil
		}
		if d.IsDir() && (path.Base(name) == "node_modules" || path.Base(name) == "vendor" || path.Base(name) == "dist" || path.Base(name) == "build" || path.Base(name) == "__pycache__") && in.Tool != "list" {
			return fs.SkipDir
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
			s, e := read(name, 256*1024)
			if e != nil {
				skipped++
				return nil
			}
			if s == "" {
				return nil
			}
			if searchText.Len()+len(s)+1 > 16*1024*1024 {
				limited = true
				return fs.SkipAll
			}
			if !strings.HasSuffix(s, "\n") {
				s += "\n"
			}
			n := strings.Count(s, "\n")
			segments = append(segments, segment{name, lineCount + 1, lineCount + n})
			lineCount += n
			searchText.WriteString(s)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if in.Tool == "grep" {
		args := []string{"--no-config", "--color=never", "--line-number", "--max-count=100", "--max-columns=300", "--max-columns-preview"}
		if regex, _ := in.Arguments["regex"].(bool); !regex {
			args = append(args, "--fixed-strings")
		}
		args = append(args, "-e", query, "-")
		cmd := exec.CommandContext(ctx, rg, args...)
		cmd.Env = mcpclient.ProcessEnv()
		cmd.Stdin = strings.NewReader(searchText.String())
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		output, e := cmd.Output()
		if e != nil {
			if exit, ok := e.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				return nil, fmt.Errorf("rg failed: %s (%w)", toolspec.Preview(stderr.String(), 500), e)
			}
		}
		scanner := bufio.NewScanner(bytes.NewReader(output))
		scanner.Buffer(make([]byte, 4096), 64*1024)
		for scanner.Scan() {
			number, text, ok := strings.Cut(scanner.Text(), ":")
			if !ok {
				continue
			}
			line, _ := strconv.Atoi(number)
			for _, segment := range segments {
				if line >= segment.start && line <= segment.end {
					results = append(results, map[string]any{"path": segment.path, "line": line - segment.start + 1, "text": text})
					break
				}
			}
		}
		if scanner.Err() != nil {
			return nil, scanner.Err()
		}
		if len(results) >= 100 {
			limited = true
		}
	}
	return map[string]any{"results": results, "scanned": scanned, "skipped": skipped, "limited": limited}, nil
}

func syncRootDirectory(root *os.Root, p string) error {
	d, e := root.Open(p)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
