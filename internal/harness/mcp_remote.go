package harness

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sandbox"
)

func (r *Runner) startSandboxMCP(ctx context.Context, p Plugin) (*mcpPeer, error) {
	c := r.executor
	q := sandbox.MCPRequest{Action: "open", Session: c.session, Identity: c.info.Identity, Instance: c.info.Instance, Plugin: &p}
	root := r.Store.PluginDir(p.Manifest.ID)
	total := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("plugin symlinks forbidden")
		}
		if d.IsDir() {
			if d.Name() == "__pycache__" {
				return fs.SkipDir
			}
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("plugin special file forbidden")
		}
		if st.Size() > 4*1024*1024 {
			return fmt.Errorf("plugin file too large")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		total += len(b)
		if total > 4*1024*1024 || len(q.Files) >= 256 {
			return fmt.Errorf("plugin package limit")
		}
		rel, _ := filepath.Rel(root, path)
		q.Files = append(q.Files, sandbox.PluginFile{Path: filepath.ToSlash(rel), Data: b, Executable: st.Mode()&0100 != 0})
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		PeerID string          `json:"peer_id"`
		Tools  map[string]Tool `json:"tools"`
	}
	if err = c.request(ctx, "POST", "/v1/mcp", q, &out); err != nil {
		return nil, err
	}
	if out.PeerID == "" || out.Tools == nil {
		return nil, fmt.Errorf("invalid remote MCP discovery")
	}
	return &mcpPeer{plugin: p, tools: out.Tools, remote: c, remoteID: out.PeerID}, nil
}
