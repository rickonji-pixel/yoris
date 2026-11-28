package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type managedMCP struct {
	*mcpclient.Peer
	executionID string
}

func (e *Server) sandboxMCPHTTP(w http.ResponseWriter, r *http.Request) {
	var q MCPRequest
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 6*1024*1024))
	if err != nil || toolspec.DecodeStrict(data, &q) != nil || q.Identity != e.info.Identity || q.Instance != e.info.Instance {
		http.Error(w, "invalid MCP request/binding", 400)
		return
	}
	s, err := e.sandbox.session(q.Session)
	if err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		http.Error(w, "session closed", 409)
		return
	}
	if q.Action == "open" {
		if q.Plugin == nil || q.Plugin.Manifest.Transport != "stdio" || len(s.peers) >= 16 || s.stagedBytes > 64*1024*1024 || len(q.Files) > 256 {
			http.Error(w, "invalid plugin/capacity", 400)
			return
		}
		if err = q.Plugin.Manifest.ConfigSchema.Validate(q.Plugin.Config, true); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		// A private immutable bundle is mounted read-only into the already running task.
		hash := fmt.Sprintf("%x", sha256.Sum256(append(data, []byte(toolspec.NewID())...)))
		dir := filepath.Join(s.plugins, hash)
		if err = os.Mkdir(dir, 0755); err != nil {
			http.Error(w, "plugin staging failed", 500)
			return
		}
		ok := false
		defer func() {
			if !ok {
				os.RemoveAll(dir)
			}
		}()
		total := 0
		seen := map[string]bool{}
		for _, f := range q.Files {
			if !fs.ValidPath(f.Path) || f.Path == "." || seen[f.Path] || f.Path == "launch.json" {
				http.Error(w, "invalid package path", 400)
				return
			}
			seen[f.Path] = true
			total += len(f.Data)
			if total > 4*1024*1024 {
				http.Error(w, "package limit", 413)
				return
			}
			target := filepath.Join(dir, filepath.FromSlash(f.Path))
			if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				http.Error(w, "staging error", 500)
				return
			}
			mode := os.FileMode(0444)
			if f.Executable {
				mode = 0555
			}
			if err = os.WriteFile(target, f.Data, mode); err != nil {
				http.Error(w, "staging error", 500)
				return
			}
		}
		p := *q.Plugin
		p.Enabled = true
		env := s.base
		if grant := s.mcpGrants[p.Manifest.ID]; grant != "" {
			env = s.grants[grant]
			if env == nil || time.Now().After(env.expires) {
				http.Error(w, "MCP permission expired", 403)
				return
			}
		}
		config := map[string]any{}
		for k, v := range p.Config {
			config[k] = v
		}
		if root, ok := config["root"].(string); ok && filepath.IsAbs(root) {
			if strings.HasPrefix(root, "/extra/") { /* kernel mounts enforce approved permission */
			} else if !within(e.info.Workspace, root) {
				mapped := false
				for i, mount := range env.mounts {
					if within(mount.Path, root) {
						rel, _ := filepath.Rel(mount.Path, root)
						config["root"] = fmt.Sprintf("/extra/%d/%s", i, filepath.ToSlash(rel))
						mapped = true
						break
					}
				}
				if !mapped {
					http.Error(w, "MCP root outside workspace requires permission", 403)
					return
				}
			}
			if within(e.info.Workspace, root) {
				rel, _ := filepath.Rel(e.info.Workspace, root)
				config["root"] = "/workspace/" + filepath.ToSlash(rel)
			}
		}
		launch := struct {
			Entry  []string       `json:"entry"`
			Config map[string]any `json:"config"`
		}{p.Manifest.Entry, config}
		b, _ := json.Marshal(launch)
		if err = os.WriteFile(filepath.Join(dir, "launch.json"), b, 0444); err != nil {
			http.Error(w, "staging error", 500)
			return
		}

		id := toolspec.NewID()
		env, err = e.sandbox.executionLocked(r.Context(), s, env, dir)
		if err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		owned := false
		defer func() {
			if !owned {
				e.sandbox.remove(env)
				delete(s.executions, env.id)
			}
		}()
		cmd := e.sandbox.command(context.Background(), "exec", "-i", "--workdir", "/plugins", env.id, "/usr/local/bin/harness", "sandbox-mcp", "/plugins/launch.json", "mcp-"+id)
		transport, err := mcpclient.Start(context.Background(), p, "", "", cmd)
		if err != nil {
			http.Error(w, toolspec.Preview(err.Error(), 500), 502)
			return
		}
		peer := &managedMCP{Peer: transport, executionID: env.id}
		transport.SetCloseHook(func() error { return e.sandbox.remove(env) })
		owned = true
		s.peers[id] = peer
		ok = true
		s.stagedBytes += total
		json.NewEncoder(w).Encode(map[string]any{"peer_id": id, "tools": peer.Tools()})
		return
	}
	peer := s.peers[q.PeerID]
	if peer == nil {
		http.Error(w, "MCP peer missing", 404)
		return
	}
	switch q.Action {
	case "call":
		tool, ok := peer.Tools()[q.Tool]
		if !ok {
			http.Error(w, "unknown tool", 400)
			return
		}
		if err = tool.InputSchema.Validate(q.Arguments, true); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		// Do not hold the session lock across plugin code: expiry/close must be
		// able to destroy an unresponsive MCP container while its call is pending.
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		result := peer.Call(ctx, q.Tool, q.Arguments, q.CallID)
		cancel()
		s.mu.Lock()
		stopErr := peer.CloseError()
		if stopErr != nil {
			result = toolspec.Failure(q.CallID, "MCP_STOP_UNCONFIRMED", "stop result uncertain")
			result.EffectsUnknown = true
		}
		json.NewEncoder(w).Encode(result)
	case "close":
		peer.Close()
		stopErr := peer.CloseError()
		if stopErr != nil {
			http.Error(w, "MCP stop not confirmed", 503)
			return
		}
		delete(s.executions, peer.executionID)
		delete(s.peers, q.PeerID)
		json.NewEncoder(w).Encode(map[string]bool{"closed": true})
	default:
		http.Error(w, "invalid MCP action", 400)
	}
}
