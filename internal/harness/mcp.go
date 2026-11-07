package harness

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"io"
	"log/slog"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A peer belongs to one task. No reconnect/replay after a failed tools/call.
type mcpPeer struct {
	plugin  Plugin
	session *mcp.ClientSession
	tools   map[string]Tool
	cmd     *exec.Cmd
	input   io.WriteCloser
	output  io.ReadCloser
	cancel  context.CancelFunc
	done    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	failure error
	exitErr error
}

func (p *mcpPeer) fail(err error) {
	p.mu.Lock()
	if p.failure == nil {
		p.failure = err
	}
	p.mu.Unlock()
	p.cancel()
}
func (p *mcpPeer) error() error { p.mu.Lock(); defer p.mu.Unlock(); return p.failure }
func (p *mcpPeer) Close() {
	p.once.Do(func() {
		if p.input != nil {
			_ = p.input.Close()
		}
		select {
		case <-p.done:
		case <-time.After(150 * time.Millisecond):
		}
		p.cancel() // includes process-group cleanup, even if leader already exited
		if p.cmd.Process != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
		if p.output != nil {
			_ = p.output.Close()
		}
		if p.session != nil {
			_ = p.session.Close()
		}
		select {
		case <-p.done:
		case <-time.After(time.Second):
		}
	})
}

// Validate and bound complete JSON-RPC lines before the SDK decodes them.
type mcpReader struct {
	io.ReadCloser
	scan    *bufio.Scanner
	pending []byte
	total   int
	fail    func(error)
}

func (r *mcpReader) Read(b []byte) (int, error) {
	if len(r.pending) == 0 {
		if !r.scan.Scan() {
			if err := r.scan.Err(); err != nil {
				r.fail(fmt.Errorf("MCP output limit/read error: %w", err))
				return 0, err
			}
			return 0, io.EOF
		}
		line := r.scan.Bytes()
		r.total += len(line)
		if r.total > 16*1024*1024 {
			err := fmt.Errorf("MCP session output exceeds 16 MiB")
			r.fail(err)
			return 0, err
		}
		var v map[string]any
		if err := DecodeStrict(line, &v); err != nil || v == nil {
			err = fmt.Errorf("invalid MCP JSON-RPC frame")
			r.fail(err)
			return 0, err
		}
		r.pending = append(append([]byte{}, line...), '\n')
	}
	n := copy(b, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

type mcpLog struct {
	mu   sync.Mutex
	n    int
	fail func(error)
}

func (l *mcpLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n += len(b)
	if l.n > 16*1024 {
		err := fmt.Errorf("MCP stderr exceeds 16 KiB")
		l.fail(err)
		return 0, err
	}
	return len(b), nil
}

func effectFromAnnotations(a *mcp.ToolAnnotations) Effect {
	if a == nil {
		return EffectUnknown
	}
	if a.DestructiveHint != nil && *a.DestructiveHint {
		return EffectDestructive
	}
	if a.ReadOnlyHint {
		return EffectRead
	}
	if a.DestructiveHint == nil {
		return EffectUnknown
	}
	if *a.DestructiveHint {
		return EffectDestructive
	}
	return EffectWrite
}
func startMCP(ctx context.Context, store *Store, plugin Plugin) (p *mcpPeer, err error) {
	if plugin.Manifest.Transport != "stdio" {
		return nil, fmt.Errorf("plugin is not MCP stdio")
	}
	processCtx, cancel := context.WithCancel(ctx)
	p = &mcpPeer{plugin: plugin, cancel: cancel, done: make(chan struct{}), tools: map[string]Tool{}}
	cmd := exec.CommandContext(processCtx, plugin.Manifest.Entry[0], plugin.Manifest.Entry[1:]...)
	p.cmd = cmd
	cmd.Dir = store.PluginDir(plugin.Manifest.ID)
	config, _ := json.Marshal(plugin.Config)
	cmd.Env = append(pluginEnv(), "HARNESS_WORKSPACE="+store.Workspace, "HARNESS_PLUGIN_CONFIG="+string(config))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 300 * time.Millisecond
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.Stderr = &mcpLog{fail: p.fail}
	p.input, err = cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	p.output, err = cmd.StdoutPipe()
	if err != nil {
		p.input.Close()
		cancel()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		p.input.Close()
		p.output.Close()
		cancel()
		return nil, err
	}
	peer := p
	go func() { e := cmd.Wait(); peer.mu.Lock(); peer.exitErr = e; peer.mu.Unlock(); close(peer.done) }()
	defer func() {
		if err != nil {
			peer.Close()
		}
	}()
	scanner := bufio.NewScanner(p.output)
	scanner.Buffer(make([]byte, 4096), 1024*1024+1)
	reader := &mcpReader{ReadCloser: p.output, scan: scanner, fail: p.fail}
	client := mcp.NewClient(&mcp.Implementation{Name: "local-harness", Version: "0.2.0"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	connectCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	p.session, err = client.Connect(connectCtx, &mcp.IOTransport{Reader: reader, Writer: p.input}, nil)
	if err != nil {
		return nil, fmt.Errorf("MCP initialize: %w", err)
	}
	if p.session.InitializeResult().Capabilities.Tools == nil {
		return nil, fmt.Errorf("MCP server does not provide tools capability")
	}
	cursor := ""
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page >= 32 {
			return nil, fmt.Errorf("MCP tools/list exceeds page limit")
		}
		result, e := p.session.ListTools(connectCtx, &mcp.ListToolsParams{Cursor: cursor})
		if e != nil {
			return nil, e
		}
		for _, tool := range result.Tools {
			if tool == nil || tool.Name == "" || len(tool.Name) > 256 {
				return nil, fmt.Errorf("unsupported MCP tool name")
			}
			if _, exists := p.tools[tool.Name]; exists {
				return nil, fmt.Errorf("duplicate MCP tool %s", tool.Name)
			}
			if len(p.tools) >= 256 {
				return nil, fmt.Errorf("MCP server exceeds 256 tools")
			}
			schema := toolSchema(tool.InputSchema)
			if e = schema.Check(); e != nil {
				return nil, fmt.Errorf("MCP tool schema %s: %w", tool.Name, e)
			}
			definition := Tool{Name: tool.Name, Description: tool.Description, InputSchema: schema, Effect: effectFromAnnotations(tool.Annotations), Annotations: tool.Annotations}
			if tool.OutputSchema != nil {
				definition.OutputSchema = toolSchema(tool.OutputSchema)
				if e = definition.OutputSchema.Check(); e != nil {
					return nil, fmt.Errorf("MCP output schema %s: %w", tool.Name, e)
				}
			}
			p.tools[tool.Name] = definition
		}
		if result.NextCursor == "" {
			break
		}
		if seen[result.NextCursor] {
			return nil, fmt.Errorf("MCP repeated cursor")
		}
		seen[result.NextCursor] = true
		cursor = result.NextCursor
	}
	return p, nil
}

func (r *Runner) Discover(ctx context.Context) (map[string]Binding, error) {
	if r.peers != nil {
		return nil, fmt.Errorf("runner already has a discovery session")
	}
	r.peers = map[string]*mcpPeer{}
	bindings := map[string]Binding{}
	for _, native := range r.builtinRegistry() {
		bindings[ModelToolName(builtinID, native.Tool.Name)] = Binding{PluginID: builtinID, Tool: native.Tool}
	}
	reg, err := r.Store.load()
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for id, p := range reg.Plugins {
		if p.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		p, e := r.Store.Get(id)
		if e != nil {
			r.Close()
			return nil, fmt.Errorf("MCP %s: %w", id, e)
		}
		if e = p.Manifest.ConfigSchema.Validate(p.Config, true); e != nil {
			r.Close()
			return nil, e
		}
		peer, e := startMCP(ctx, r.Store, p)
		if e != nil {
			r.Close()
			return nil, fmt.Errorf("MCP %s: %w", id, e)
		}
		r.peers[id] = peer
		for _, tool := range peer.tools {
			name := ModelToolName(id, tool.Name)
			if _, exists := bindings[name]; exists {
				r.Close()
				return nil, fmt.Errorf("MCP model tool name collision: %s", name)
			}
			bindings[name] = Binding{PluginID: id, Tool: tool}
		}
	}
	return bindings, nil
}
func (r *Runner) Close() {
	for _, p := range r.peers {
		p.Close()
	}
	r.peers = nil
}
func (r *Runner) peer(ctx context.Context, p Plugin) (*mcpPeer, bool, error) {
	if peer := r.peers[p.Manifest.ID]; peer != nil {
		if !reflect.DeepEqual(peer.plugin, p) {
			return nil, false, fmt.Errorf("MCP server configuration changed; start a new task")
		}
		return peer, false, nil
	}
	peer, err := startMCP(ctx, r.Store, p)
	return peer, true, err
}
func (p *mcpPeer) call(ctx context.Context, name string, args map[string]any, id string) Response {
	result, err := p.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		code := "PROTOCOL_ERROR"
		if ctx.Err() != nil {
			code = "TOOL_TIMEOUT"
		}
		if e := p.error(); e != nil {
			err = e
			if strings.Contains(e.Error(), "exceeds") || strings.Contains(e.Error(), "token too long") {
				code = "OUTPUT_LIMIT"
			}
		}
		if p.error() == nil && ctx.Err() == nil {
			select {
			case <-p.done:
			case <-time.After(50 * time.Millisecond):
			}
		}
		p.mu.Lock()
		exitErr := p.exitErr
		p.mu.Unlock()
		if exitErr != nil && p.error() == nil && code == "PROTOCOL_ERROR" {
			code = "PROCESS_EXIT"
		}
		p.Close()
		return Failure(id, code, preview(err.Error(), 500))
	}
	data, err := json.Marshal(result.StructuredContent)
	if result.StructuredContent == nil {
		data, err = json.Marshal(map[string]any{"content": result.Content})
	}
	if err != nil {
		return Failure(id, "PROTOCOL_ERROR", "invalid MCP result")
	}
	if !result.IsError && len(p.tools[name].OutputSchema) > 0 {
		var object map[string]any
		if result.StructuredContent == nil || DecodeStrict(data, &object) != nil || p.tools[name].OutputSchema.Validate(object, true) != nil {
			return Failure(id, "PROTOCOL_ERROR", "MCP structured result does not match output schema")
		}
	}
	if result.IsError {
		toolErr := ToolError{Code: "TOOL_ERROR", Message: "MCP tool reported an error"}
		var object struct {
			Error *ToolError `json:"error"`
		}
		_ = json.Unmarshal(data, &object)
		if object.Error != nil && object.Error.Code != "" && object.Error.Message != "" {
			toolErr = *object.Error
		} else {
			for _, c := range result.Content {
				if t, ok := c.(*mcp.TextContent); ok {
					toolErr.Message = preview(t.Text, 500)
					break
				}
			}
		}
		return Response{ProtocolVersion: 1, CallID: id, Error: &toolErr, Source: "plugin"}
	}
	if result.StructuredContent != nil {
		for _, content := range result.Content {
			if _, text := content.(*mcp.TextContent); !text {
				data, _ = json.Marshal(map[string]any{"structuredContent": result.StructuredContent, "content": result.Content})
				break
			}
		}
	}
	return Response{ProtocolVersion: 1, CallID: id, OK: true, Result: data, Source: "plugin"}
}

// Keep provider function names valid without changing the server's tool name.
var providerToolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func ModelToolName(plugin, tool string) string {
	name := plugin + "__" + tool
	if providerToolName.MatchString(name) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	if len(plugin) > 20 {
		plugin = plugin[:20]
	}
	return fmt.Sprintf("%s__mcp_%x", plugin, sum[:16])
}
