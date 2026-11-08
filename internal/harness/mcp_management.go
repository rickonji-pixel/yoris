package harness

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"
)

// Management listing never starts a server. A broken installation remains visible.
type MCPServerView struct {
	ID      string  `json:"id"`
	Enabled bool    `json:"enabled"`
	Plugin  *Plugin `json:"plugin,omitempty"`
	Error   string  `json:"error,omitempty"`
}

func (s *Store) MCPServers() ([]MCPServerView, error) {
	registry, err := s.load()
	if err != nil {
		return nil, err
	}
	out := []MCPServerView{}
	for id, installed := range registry.Plugins {
		view := MCPServerView{ID: id, Enabled: installed.Enabled}
		p, e := s.Get(id)
		if e != nil {
			view.Error = e.Error()
		} else {
			view.Plugin = &p
		}
		out = append(out, view)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type MCPProbe struct {
	ProtocolVersion string    `json:"protocol_version"`
	Tools           []Tool    `json:"tools"`
	CheckedAt       time.Time `json:"checked_at"`
	Milliseconds    int64     `json:"milliseconds"`
}

// Probe only initializes and lists tools; it does not enable or call a tool.
// Explicit checks may inspect disabled servers after validating their config.
func (s *Store) ProbeMCP(ctx context.Context, id string) (MCPProbe, error) {
	start := time.Now()
	p, e := s.Get(id)
	if e != nil {
		return MCPProbe{}, e
	}
	if e = p.Manifest.ConfigSchema.Validate(p.Config, true); e != nil {
		return MCPProbe{}, e
	}
	runner := &Runner{Store: s}
	defer runner.Close()
	if e = runner.connectExecutor(ctx); e != nil {
		return MCPProbe{}, e
	}
	peer, e := runner.startPeer(ctx, p)
	if e != nil {
		return MCPProbe{}, e
	}
	defer peer.Close()
	current, e := s.Get(id)
	if e != nil {
		return MCPProbe{}, e
	}
	if !reflect.DeepEqual(current, p) {
		return MCPProbe{}, fmt.Errorf("service changed during check; check again")
	}
	protocol := "remote-stdio"
	if peer.local != nil {
		protocol = peer.local.ProtocolVersion()
	}
	result := MCPProbe{ProtocolVersion: protocol, Tools: []Tool{}, CheckedAt: time.Now().UTC(), Milliseconds: time.Since(start).Milliseconds()}
	for _, tool := range peer.tools {
		result.Tools = append(result.Tools, tool)
	}
	sort.Slice(result.Tools, func(i, j int) bool { return result.Tools[i].Name < result.Tools[j].Name })
	return result, nil
}
