package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func MCPWorker(ctx context.Context, args []string) error {
	if len(args) != 2 || !strings.HasPrefix(args[0], "/plugins/") || !taskIdentifier.MatchString(args[1]) {
		return fmt.Errorf("invalid launch configuration")
	}
	b, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	var launch struct {
		Entry  []string       `json:"entry"`
		Config map[string]any `json:"config"`
	}
	if err = toolspec.DecodeStrict(b, &launch); err != nil {
		return err
	}
	if len(launch.Entry) == 0 {
		return fmt.Errorf("empty plugin entry")
	}
	config, _ := json.Marshal(launch.Config)
	env := append(mcpclient.ProcessEnv(), "HOME=/tmp/home", "HARNESS_WORKSPACE=/workspace", "HARNESS_PLUGIN_CONFIG="+string(config))
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return execSandboxMCP(ctx, args[1], launch.Entry, env)
}
