package harness

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sandbox"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type mcpPeer struct {
	local    *mcpclient.Peer
	remote   *executorClient
	remoteID string
	plugin   Plugin
	tools    map[string]Tool
	once     sync.Once
}

func startMCP(ctx context.Context, store *Store, plugin Plugin) (*mcpPeer, error) {
	p, err := mcpclient.Start(ctx, plugin, store.PluginDir(plugin.Manifest.ID), store.Workspace, nil)
	if err != nil {
		return nil, err
	}
	return &mcpPeer{local: p, plugin: plugin, tools: p.Tools()}, nil
}
func (p *mcpPeer) Close() {
	if p.remote != nil {
		p.once.Do(func() {
			c := p.remote
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var out map[string]any
			c.request(ctx, "POST", "/v1/mcp", sandbox.MCPRequest{Action: "close", Session: c.session, Identity: c.info.Identity, Instance: c.info.Instance, PeerID: p.remoteID}, &out)
		})
		return
	}
	p.local.Close()
}
func (r *Runner) Discover(ctx context.Context) (map[string]Binding, error) {
	if r.peers != nil {
		return nil, fmt.Errorf("runner already has a discovery session")
	}
	if err := r.connectExecutor(ctx); err != nil {
		return nil, err
	}
	r.peers = map[string]*mcpPeer{}
	bindings := map[string]Binding{}
	for _, native := range r.builtinRegistry() {
		if _, remote := toolspec.Definitions(r.executor != nil && r.executor.info.Backend == "docker")[native.Tool.Name]; remote && (r.executor == nil || (strings.HasSuffix(native.Tool.Name, "command") && !r.executor.info.Commands)) {
			continue
		}
		bindings[mcpclient.ModelToolName(builtinID, native.Tool.Name)] = Binding{PluginID: builtinID, Tool: native.Tool}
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
		peer, e := r.startPeer(ctx, p)
		if e != nil {
			r.Close()
			return nil, fmt.Errorf("MCP %s: %w", id, e)
		}
		r.peers[id] = peer
		for _, tool := range peer.tools {
			name := mcpclient.ModelToolName(id, tool.Name)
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
	if r.cleanupCommands && r.executor != nil {
		for id := range r.commandJobs {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			result := r.executeRemote(ctx, Invocation{CallID: "cleanup-" + id, Tool: "stop_command", Arguments: map[string]any{"job_id": id}})
			cancel()
			if !result.OK {
				r.event(Event{Type: "cleanup_warning", Message: "无法确认命令已停止；执行器仍会在最大运行时间到达后清理", Response: &result})
			}
		}
		r.commandJobs = nil
	}
	if r.executor != nil {
		if r.executor.session != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			var result map[string]any
			if err := r.executor.request(ctx, "POST", "/v1/session", map[string]string{"action": "close", "session": r.executor.session, "identity": r.executor.info.Identity, "instance": r.executor.info.Instance}, &result); err != nil {
				r.event(Event{Type: "cleanup_warning", Message: "沙盒停止尚未确认，Runtime需继续核查"})
			}
			cancel()
			r.executor.session = ""
		}
		r.executor.http.CloseIdleConnections()
	}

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
	peer, err := r.startPeer(ctx, p)
	return peer, true, err
}
func (r *Runner) startPeer(ctx context.Context, p Plugin) (*mcpPeer, error) {
	if r.executor != nil && r.executor.info.Backend == "docker" {
		return r.startSandboxMCP(ctx, p)
	}
	return startMCP(ctx, r.Store, p)
}
func (p *mcpPeer) call(ctx context.Context, name string, args map[string]any, id string) Response {
	if p.remote != nil {
		c := p.remote
		var out Response
		err := c.request(ctx, "POST", "/v1/mcp", sandbox.MCPRequest{Action: "call", Session: c.session, Identity: c.info.Identity, Instance: c.info.Instance, PeerID: p.remoteID, Tool: name, Arguments: args, CallID: id}, &out)
		if err != nil {
			return Failure(id, "MCP_TRANSPORT", err.Error())
		}
		if out.ProtocolVersion != 1 || out.CallID != id || !out.OK && out.Error == nil {
			return Failure(id, "MCP_PROTOCOL", "invalid remote response")
		}
		return out
	}

	return p.local.Call(ctx, name, args, id)
}
