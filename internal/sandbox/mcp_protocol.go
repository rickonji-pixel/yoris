package sandbox

import (
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type PluginFile struct {
	Path       string `json:"path"`
	Data       []byte `json:"data"`
	Executable bool   `json:"executable"`
}
type MCPRequest struct {
	Action    string           `json:"action"`
	Session   string           `json:"session"`
	Identity  string           `json:"identity"`
	Instance  string           `json:"instance"`
	PeerID    string           `json:"peer_id,omitempty"`
	Plugin    *toolspec.Plugin `json:"plugin,omitempty"`
	Files     []PluginFile     `json:"files,omitempty"`
	Tool      string           `json:"tool,omitempty"`
	Arguments map[string]any   `json:"arguments,omitempty"`
	CallID    string           `json:"call_id,omitempty"`
}
