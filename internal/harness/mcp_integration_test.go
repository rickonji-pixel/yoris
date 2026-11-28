package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
)

// Real independent official-SDK server, no plugin helper and no manifest tool definitions.
func TestOfficialMCPServerProcess(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-1] != "mcp-test-server" {
		return
	}
	count := 0
	server := mcp.NewServer(&mcp.Implementation{Name: "official-sdk", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "probe.read", Description: "Nested input echo", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"items": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}}, "required": []string{"items"}, "additionalProperties": false}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		count++
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "probe"}}, StructuredContent: map[string]any{"pid": os.Getpid(), "count": count, "has_reviewer_key": os.Getenv("REVIEWER_API_KEY") != ""}}, nil
	})
	if server.Run(context.Background(), &mcp.StdioTransport{}) != nil {
		os.Exit(2)
	}
	os.Exit(0)
}
func TestOfficialMCPDiscoveryNestedSchemaAndSessionReuse(t *testing.T) {
	t.Setenv("REVIEWER_API_KEY", "must-not-leak")
	root := t.TempDir()
	source := filepath.Join(root, "source")
	os.Mkdir(source, 0700)
	binary, _ := os.Executable()
	script := "exec '" + strings.ReplaceAll(binary, "'", "'\\''") + "' -test.run '^TestOfficialMCPServerProcess$' -- mcp-test-server\n"
	os.WriteFile(filepath.Join(source, "main.sh"), []byte(script), 0600)
	no := false
	manifest := Manifest{ProtocolVersion: 1, Transport: "stdio", ID: "standard", Name: "SDK", Version: "1", Description: "interop", Entry: []string{"sh", "main.sh"}, ConfigSchema: Schema{Type: "object", Properties: map[string]Property{}, AdditionalProperties: &no}, DefaultConfig: map[string]any{}}
	data, _ := json.Marshal(manifest)
	os.WriteFile(filepath.Join(source, "plugin.json"), data, 0600)
	store, _ := NewStore(root, filepath.Join(root, "state"))
	if _, e := store.Install(source); e != nil {
		t.Fatal(e)
	}
	if e := store.Enable("standard", true); e != nil {
		t.Fatal(e)
	}
	runner := &Runner{Store: store, Reviewer: fixtureReview}
	defer runner.Close()
	bindings, e := runner.Discover(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	key := mcpclient.ModelToolName("standard", "probe.read")
	binding, ok := bindings[key]
	if len(bindings) != 2 || !ok || !mcpclient.ProviderToolName.MatchString(key) {
		t.Fatal(bindings)
	}
	r := runner.Call(context.Background(), binding, map[string]any{"items": []any{"bad"}}, "bad")
	requireCode(t, r, "INVALID_ARGUMENTS")
	pid := 0
	for i := 1; i <= 2; i++ {
		r = runner.Call(context.Background(), binding, map[string]any{"items": []any{json.Number("3")}}, fmt.Sprint(i))
		var got struct {
			PID    int  `json:"pid"`
			Count  int  `json:"count"`
			HasKey bool `json:"has_reviewer_key"`
		}
		if !r.OK || json.Unmarshal(r.Result, &got) != nil || got.Count != i || got.HasKey {
			t.Fatalf("response=%+v error=%+v result=%s", r, r.Error, r.Result)
		}
		if pid != 0 && pid != got.PID {
			t.Fatal("server restarted")
		}
		pid = got.PID
	}
	runner.Close()
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatal("server survived task close")
	}
}

func TestMCPDiscoveryCapabilityAndPagination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rewrite func(string) string
		want    int
		failure bool
	}{
		{"missing tools", func(s string) string {
			return strings.Replace(s, "'capabilities':{'tools':{}}", "'capabilities':{}", 1)
		}, 0, true},
		{"paged", func(s string) string {
			return strings.Replace(s, "send(i,{'tools':ts})", `if not msg.get('params',{}).get('cursor'):
   ts[0]['name']='first';send(i,{'tools':ts,'nextCursor':'page2'})
  else:
   ts[0]['name']='second';send(i,{'tools':ts})`, 1)
		}, 2, false},
		{"provider alias collision", func(s string) string {
			alias := strings.TrimPrefix(mcpclient.ModelToolName("fixture", "probe.read"), "fixture__")
			return strings.Replace(s, "send(i,{'tools':ts})", fmt.Sprintf("ts[0]['name']='probe.read'; other=dict(ts[0]);other['name']=%q;send(i,{'tools':[ts[0],other]})", alias), 1)
		}, 0, true},
		{"repeated cursor", func(s string) string {
			return strings.Replace(s, "send(i,{'tools':ts})", "send(i,{'tools':[],'nextCursor':'same'})", 1)
		}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := fixture(t, successfulScript, false)
			file := filepath.Join(store.PluginDir("fixture"), "main.py")
			data, _ := os.ReadFile(file)
			os.WriteFile(file, []byte(tc.rewrite(string(data))), 0600)
			runner := &Runner{Store: store}
			defer runner.Close()
			tools, err := runner.Discover(context.Background())
			if (err != nil) != tc.failure || (!tc.failure && len(tools) != tc.want+1) {
				t.Fatal(len(tools), err)
			}
		})
	}
}
