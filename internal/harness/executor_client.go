package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sandbox"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

// Plain HTTP is limited to numeric loopback endpoints. Use TLS or an SSH tunnel across machines.
func validExecutorURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Host == "" {
		return fmt.Errorf("invalid executor URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "http" || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("executor requires HTTPS or HTTP on numeric loopback (SSH tunnel allowed)")
	}
	return nil
}

type executorClient struct {
	endpoint, token, expected string
	info                      sandbox.Info
	session                   string
	http                      *http.Client
	permissions               map[string]json.RawMessage
	mcpPermissions            map[string]string
}

func executorFromEnv() (*executorClient, error) {
	endpoint, token, id := os.Getenv("HARNESS_EXECUTOR_URL"), os.Getenv("HARNESS_EXECUTOR_TOKEN"), os.Getenv("HARNESS_EXECUTOR_ID")
	if endpoint == "" && token == "" && id == "" {
		return nil, nil
	}
	if err := validExecutorURL(endpoint); err != nil {
		return nil, err
	}
	if len(token) < 32 || !taskIdentifier.MatchString(id) {
		return nil, fmt.Errorf("configure HARNESS_EXECUTOR_ID and HARNESS_EXECUTOR_TOKEN (at least 32 bytes)")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &executorClient{endpoint: strings.TrimRight(endpoint, "/"), token: token, expected: id, http: &http.Client{Transport: transport, Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return fmt.Errorf("executor redirects prohibited") }}}, nil
}
func (c *executorClient) request(ctx context.Context, method, path string, body any, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("executor transport unavailable")
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1024*1024+1))
	if err != nil {
		return fmt.Errorf("executor response interrupted")
	}
	if len(b) > 1024*1024 {
		return fmt.Errorf("executor output exceeds 1MiB")
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("executor HTTP status %d: %s", res.StatusCode, toolspec.Preview(string(b), 500))
	}
	return DecodeStrict(b, out)
}
func (r *Runner) connectExecutor(ctx context.Context) error {
	if r.executor != nil {
		return nil
	}
	c, err := executorFromEnv()
	if err != nil || c == nil {
		return err
	}
	if err = c.request(ctx, "GET", "/v1/info", nil, &c.info); err != nil {
		return err
	}
	if c.info.ID != c.expected || c.info.Identity == "" || c.info.Instance == "" || c.info.Workspace == "" {
		return fmt.Errorf("unexpected executor identity")
	}
	if c.info.Backend == "docker" {
		if sandbox.Within(c.info.Workspace, r.Store.Home) {
			return fmt.Errorf("Runtime home must be outside sandbox workspace; set --home to a control directory")
		}
		var opened struct {
			Session string `json:"session"`
		}
		if err = c.request(ctx, "POST", "/v1/session", map[string]string{"action": "open", "identity": c.info.Identity, "instance": c.info.Instance}, &opened); err != nil {
			return err
		}
		if opened.Session == "" {
			return fmt.Errorf("empty sandbox session")
		}
		c.session = opened.Session
	}
	r.executor = c
	return nil
}
func (r *Runner) executorBinding() any {
	if r.executor == nil {
		return nil
	}
	return []any{r.executor.endpoint, r.executor.info}
}
func (r *Runner) executeRemote(ctx context.Context, in Invocation) Response {
	if r.executor == nil {
		return Failure(in.CallID, "EXECUTOR_UNAVAILABLE", "configure an independent executor; local fallback is disabled")
	}
	c := r.executor
	q := sandbox.CallRequest{Session: c.session, Version: 1, RequestID: sandbox.NewRequestID(), Identity: c.info.Identity, Instance: c.info.Instance, CallID: in.CallID, Tool: in.Tool, Arguments: in.Arguments}
	var v Response
	if err := c.request(ctx, "POST", "/v1/call", q, &v); err != nil {
		return Failure(in.CallID, "EXECUTOR_TRANSPORT", err.Error())
	}
	if v.ProtocolVersion != 1 || v.CallID != in.CallID || (v.OK && (len(v.Result) == 0 || v.Error != nil)) || (!v.OK && (v.Error == nil || v.Error.Code == "")) {
		return Failure(in.CallID, "EXECUTOR_PROTOCOL", "invalid executor response")
	}
	// A duplicate can represent a previous execution whose result was lost.
	if !v.OK && v.Error.Code == "DUPLICATE_REQUEST" {
		return Failure(in.CallID, "EXECUTOR_DUPLICATE", v.Error.Message)
	}
	if v.OK && in.Tool == "request_permissions" {
		var grant struct {
			ID string `json:"permission_id"`
		}
		if err := json.Unmarshal(v.Result, &grant); err != nil || grant.ID == "" {
			return Failure(in.CallID, "EXECUTOR_PROTOCOL", "missing applied permission ID")
		}
		if c.permissions == nil {
			c.permissions = map[string]json.RawMessage{}
			c.mcpPermissions = map[string]string{}
		}
		c.permissions[grant.ID] = append(json.RawMessage(nil), v.Result...)
		if server, _ := in.Arguments["mcp_server"].(string); server != "" {
			c.mcpPermissions[server] = grant.ID
			if peer := r.peers[server]; peer != nil {
				peer.Close()
				delete(r.peers, server)
			}
		}
	}
	v.Source = "executor"
	v.UnsafeToRetry = v.EffectsUnknown
	if v.OK && in.Tool == "exec_command" {
		var result struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(v.Result, &result)
		if result.JobID != "" {
			if r.commandJobs == nil {
				r.commandJobs = map[string]bool{}
			}
			r.commandJobs[result.JobID] = true
		}
	}
	return v
}
