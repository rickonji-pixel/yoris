package mcpclient

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func TestAnnotationHintsAreNotAnAutomaticAllow(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		h *mcp.ToolAnnotations
		e toolspec.Effect
	}{
		{nil, toolspec.EffectUnknown}, {&mcp.ToolAnnotations{}, toolspec.EffectUnknown},
		{&mcp.ToolAnnotations{ReadOnlyHint: true}, toolspec.EffectRead},
		{&mcp.ToolAnnotations{DestructiveHint: &no}, toolspec.EffectWrite},
		{&mcp.ToolAnnotations{DestructiveHint: &yes}, toolspec.EffectDestructive},
		{&mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &yes}, toolspec.EffectDestructive},
	} {
		if EffectFromAnnotations(tc.h) != tc.e {
			t.Fatal(tc)
		}
	}
}

// Opt-in: sends only these synthetic examples, never repository content.
