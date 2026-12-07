package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

const (
	readFileDefaultLines = 250
	readFileMaxLines     = 500
	readFileMaxBytes     = 16 * 1024
	searchMaxBytes       = 12 * 1024
	grepDefaultResults   = 50
	grepMaxResults       = 200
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

func runFile(ctx context.Context, in toolspec.Invocation, root *os.Root, rootPath, rg string) (any, error) {
	return runFilePolicy(ctx, in, root, rootPath, rg, false)
}

func runFilePolicy(ctx context.Context, in toolspec.Invocation, root *os.Root, rootPath, rg string, allowHidden bool) (any, error) {
	validPath := safeLocalPath
	if allowHidden {
		validPath = fs.ValidPath
	}

	p, _ := in.Arguments["path"].(string)
	if p == "" && in.Tool == "grep" {
		p = "."
	}
	if !validPath(p) {
		return nil, fmt.Errorf("path is outside allowed workspace or hidden/sensitive")
	}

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
		maxLines := toolspec.IntegerArg(in.Arguments, "max_lines", readFileDefaultLines)
		if maxLines > readFileMaxLines {
			maxLines = readFileMaxLines
		}
		if start > len(lines)+1 {
			return nil, fmt.Errorf("start_line exceeds file length")
		}
		var content strings.Builder
		end := start - 1
		truncatedLine := false
		for end < len(lines) && end < start-1+maxLines {
			if content.Len()+len(lines[end]) > readFileMaxBytes {
				if end == start-1 {
					content.WriteString(truncateUTF8(lines[end], readFileMaxBytes))
					end++
					truncatedLine = true
				}
				break
			}
			content.WriteString(lines[end])
			end++
		}
		limited := end < len(lines) || truncatedLine
		out := map[string]any{
			"path":        p,
			"content":     content.String(),
			"start_line":  start,
			"end_line":    end,
			"total_lines": len(lines),
			"limited":     limited,
		}
		if end < len(lines) {
			out["next_start_line"] = end + 1
		}
		return out, nil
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
	case "grep":
		return runNativeGrep(ctx, in, rootPath, p, rg, allowHidden, validPath)
	}

	results := []any{}
	resultBytes := 0
	scanned := 0
	limited := false
	query, _ := in.Arguments["query"].(string)
	if in.Tool == "find" && query == "" {
		return nil, fmt.Errorf("query must not be empty")
	}
	err := fs.WalkDir(root.FS(), p, func(name string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		scanned++
		if scanned > 5000 || len(results) >= 100 || resultBytes >= searchMaxBytes {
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
			item := map[string]any{"path": name, "directory": d.IsDir()}
			resultBytes += len(name) + 32
			results = append(results, item)
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if in.Tool == "find" && strings.Contains(path.Base(name), query) {
			item := map[string]any{"path": name, "directory": d.IsDir()}
			resultBytes += len(name) + 32
			results = append(results, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"results": results, "scanned": scanned, "limited": limited}, nil
}

func runNativeGrep(ctx context.Context, in toolspec.Invocation, rootPath, target, rg string, allowHidden bool, validPath func(string) bool) (any, error) {
	query, _ := in.Arguments["query"].(string)
	if query == "" {
		return nil, fmt.Errorf("query must not be empty")
	}
	mode, _ := in.Arguments["output_mode"].(string)
	if mode == "" {
		mode = "content"
	}
	if mode != "content" && mode != "files_with_matches" && mode != "count" {
		return nil, fmt.Errorf("unsupported output_mode %q", mode)
	}
	globPattern, _ := in.Arguments["glob"].(string)
	if len(globPattern) > 256 || strings.ContainsRune(globPattern, 0) {
		return nil, fmt.Errorf("invalid glob pattern")
	}
	maxResults := toolspec.IntegerArg(in.Arguments, "max_results", grepDefaultResults)
	if maxResults > grepMaxResults {
		maxResults = grepMaxResults
	}
	contextLines := toolspec.IntegerArg(in.Arguments, "context_lines", 0)
	if contextLines > 5 {
		contextLines = 5
	}

	args := []string{
		"--no-config",
		"--color=never",
		"--no-follow",
		"--max-filesize=256K",
		"--max-columns=300",
		"--max-columns-preview",
	}
	if allowHidden {
		args = append(args, "--hidden")
	} else {
		args = append(args, "--glob=!**/*.pem", "--glob=!**/id_rsa", "--glob=!**/id_ed25519")
	}
	if target != ".git" && !strings.HasPrefix(target, ".git/") {
		args = append(args, "--glob=!.git/**")
	}
	for _, skip := range []string{"node_modules", "vendor", "dist", "build", "__pycache__"} {
		if target != skip && !strings.HasPrefix(target, skip+"/") {
			args = append(args, "--glob=!**/"+skip+"/**")
		}
	}
	if globPattern != "" {
		args = append(args, "--glob="+globPattern)
	}
	if regex, _ := in.Arguments["regex"].(bool); !regex {
		args = append(args, "--fixed-strings")
	}
	if ignoreCase, _ := in.Arguments["ignore_case"].(bool); ignoreCase {
		args = append(args, "--ignore-case")
	}
	switch mode {
	case "files_with_matches":
		args = append(args, "--files-with-matches")
	case "count":
		args = append(args, "--count", "--with-filename")
	default:
		args = append(args, "--json")
		if contextLines > 0 {
			args = append(args, fmt.Sprintf("--context=%d", contextLines))
		}
	}
	args = append(args, "-e", query, "--", filepath.FromSlash(target))

	rgCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(rgCtx, rg, args...)
	cmd.Dir = rootPath
	cmd.Env = mcpclient.ProcessEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	normalizePath := func(raw string) (string, bool) {
		rel := path.Clean(strings.TrimPrefix(filepath.ToSlash(raw), "./"))
		if !validPath(rel) {
			return "", false
		}
		return rel, true
	}

	results := []any{}
	resultBytes := 0
	limited := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 8*1024), 512*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		switch mode {
		case "files_with_matches":
			rel, ok := normalizePath(string(line))
			if !ok {
				continue
			}
			if len(results) >= maxResults || resultBytes+len(rel)+4 > searchMaxBytes {
				limited = true
				cancel()
				break
			}
			results = append(results, rel)
			resultBytes += len(rel) + 4
		case "count":
			idx := bytes.LastIndexByte(line, ':')
			if idx <= 0 {
				continue
			}
			rel, ok := normalizePath(string(line[:idx]))
			if !ok {
				continue
			}
			cnt, e := strconv.Atoi(strings.TrimSpace(string(line[idx+1:])))
			if e != nil {
				continue
			}
			if len(results) >= maxResults || resultBytes+len(rel)+24 > searchMaxBytes {
				limited = true
				cancel()
				break
			}
			results = append(results, map[string]any{"path": rel, "count": cnt})
			resultBytes += len(rel) + 24
		default:
			var ev struct {
				Type string `json:"type"`
				Data struct {
					Path       *struct{ Text string `json:"text"` } `json:"path"`
					Lines      *struct{ Text string `json:"text"` } `json:"lines"`
					LineNumber int                                   `json:"line_number"`
				} `json:"data"`
			}
			if json.Unmarshal(line, &ev) != nil || (ev.Type != "match" && ev.Type != "context") {
				continue
			}
			if ev.Data.Path == nil || ev.Data.Lines == nil {
				continue
			}
			rel, ok := normalizePath(ev.Data.Path.Text)
			if !ok {
				continue
			}
			text := strings.TrimRight(ev.Data.Lines.Text, "\r\n")
			entryCost := len(rel) + len(text) + 48
			if len(results) >= maxResults || resultBytes+entryCost > searchMaxBytes {
				limited = true
				cancel()
				break
			}
			item := map[string]any{"path": rel, "line": ev.Data.LineNumber, "text": text}
			if ev.Type == "context" {
				item["context"] = true
			}
			results = append(results, item)
			resultBytes += entryCost
		}
		if limited {
			break
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if !limited {
		if scanErr != nil {
			return nil, scanErr
		}
		if waitErr != nil {
			if exit, ok := waitErr.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				return nil, fmt.Errorf("rg failed: %s (%w)", toolspec.Preview(stderr.String(), 500), waitErr)
			}
		}
	}
	return map[string]any{
		"mode":    mode,
		"results": results,
		"count":   len(results),
		"limited": limited,
	}, nil
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func syncRootDirectory(root *os.Root, p string) error {
	d, e := root.Open(p)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
