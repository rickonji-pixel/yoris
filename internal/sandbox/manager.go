package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type sandboxPermissions struct {
	Reason     string         `json:"reason"`
	MCPServer  string         `json:"mcp_server,omitempty"`
	Filesystem []sandboxMount `json:"filesystem"`
	Network    []string       `json:"network"`
	Scope      string         `json:"scope"`
	TTL        int            `json:"ttl_seconds"`
}
type sandboxMount struct {
	Path   string `json:"path"`
	Access string `json:"access"`
}
type environment struct {
	id, proxy, volume string
	job               string
	shared            bool
	mounts            []sandboxMount
	network           []string
	expires           time.Time
	scope             string
	used              bool
}
type sandboxSession struct {
	plugins     string
	stagedBytes int
	mu          sync.Mutex
	id          string
	base        *environment
	grants      map[string]*environment
	peers       map[string]*managedMCP
	mcpGrants   map[string]string
	executions  map[string]*environment
	closed      bool
}
type manager struct {
	mu                                sync.Mutex
	binary, image, workspace, plugins string
	sessions                          map[string]*sandboxSession
	cpus, memory, pids                string
	closed                            bool
	base                              *environment
}

func within(parent, child string) bool {
	r, e := filepath.Rel(parent, child)
	return e == nil && (r == "." || r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator)))
}
func checkMount(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("symlink mount denied")
	}
	count := 0
	return filepath.WalkDir(path, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		count++
		if count > 100000 {
			return fmt.Errorf("mount admission exceeds 100000 entries")
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("special files/sockets cannot be exposed to sandbox: %s", p)
		}
		if info.Mode().IsRegular() {
			if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
				return fmt.Errorf("shared hardlink requires an independent workspace: %s", p)
			}
		}
		return nil
	})
}
func newManager(ctx context.Context, workspace, image, cpus, memory string) (*manager, error) {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return nil, fmt.Errorf("docker runtime unavailable; no host fallback")
	}
	if os.Getuid() == 0 {
		return nil, fmt.Errorf("run the sandbox manager as a non-root account that owns the workspace")
	}
	if strings.ContainsAny(workspace, ",\n\r") {
		return nil, fmt.Errorf("workspace path contains unsupported mount delimiter")
	}
	if err = checkMount(workspace); err != nil {
		return nil, err
	}
	plugins, err := os.MkdirTemp("", "harness-sandbox-plugins-")
	if err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(plugins)
	if err != nil {
		os.RemoveAll(plugins)
		return nil, err
	}
	plugins = canonical
	if within(workspace, plugins) {
		os.RemoveAll(plugins)
		return nil, fmt.Errorf("executor scratch directory must be outside workspace; set TMPDIR accordingly")
	}
	d := &manager{binary: bin, workspace: workspace, plugins: plugins, sessions: map[string]*sandboxSession{}, cpus: "2", memory: "4g", pids: "256"}
	if cpus != "" {
		d.cpus = cpus
	}
	if memory != "" {
		d.memory = memory
	}
	output, err := d.run(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		os.RemoveAll(plugins)
		return nil, fmt.Errorf("sandbox image missing; build sandbox image first: %w", err)
	}
	d.image = strings.TrimSpace(string(output))
	if !strings.HasPrefix(d.image, "sha256:") {
		os.RemoveAll(plugins)
		return nil, fmt.Errorf("invalid image identity")
	}
	empty := filepath.Join(plugins, "empty")
	if err = os.Mkdir(empty, 0755); err == nil {
		d.base, err = d.create(ctx, nil, nil, empty)
	}
	if err != nil {
		os.RemoveAll(plugins)
		return nil, err
	}
	d.base.shared = true
	return d, nil
}
func (d *manager) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, d.binary, args...)
	cmd.Env = mcpclient.ProcessEnv()
	for _, key := range []string{"HOME", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	cmd.WaitDelay = time.Second
	return cmd
}

type boundedBuffer struct {
	bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, fmt.Errorf("output limit")
	}
	return b.Buffer.Write(p)
}
func (d *manager) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := d.command(ctx, args...)
	out := &boundedBuffer{max: 1024 * 1024}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker %s: %s (%w)", args[0], toolspec.Preview(out.String(), 500), err)
	}
	return out.Bytes(), nil
}
func (d *manager) remove(env *environment) error {
	if env == nil {
		return nil
	}
	if env.shared {
		if env.job == "" {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := d.run(ctx, "exec", env.id, "/usr/local/bin/harness", "sandbox-worker", "stop", env.job)
		if err == nil {
			time.AfterFunc(time.Minute, func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				base := jobControlDir + "/" + env.job
				_, _ = d.run(ctx, "exec", env.id, "rm", "-f", base+".done", base+".cancel", base+".sock")
			})
		}
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var problems []error
	for _, id := range []string{env.id, env.proxy} {
		if id != "" {
			if _, err := d.run(ctx, "rm", "-f", id); err != nil && !strings.Contains(err.Error(), "No such container") {
				problems = append(problems, err)
			}
		}
	}
	if env.volume != "" {
		if _, err := d.run(ctx, "volume", "rm", env.volume); err != nil && !strings.Contains(err.Error(), "no such volume") {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

func (d *manager) create(ctx context.Context, mounts []sandboxMount, network []string, pluginDir string) (env *environment, err error) {
	env = &environment{id: "harness-task-" + toolspec.NewID(), mounts: mounts, network: network}
	created := env
	defer func() {
		if err != nil {
			d.remove(created)
		}
	}()
	// The workload has no external network even when a destination grant exists.
	args := []string{"create", "--name", env.id, "--init", "--read-only", "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges=true", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--cpus", d.cpus, "--memory", d.memory, "--memory-swap", d.memory, "--pids-limit", d.pids, "--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=536870912,mode=1777", "--workdir", "/workspace", "--mount", "type=bind,src=" + d.workspace + ",dst=/workspace,bind-recursive=disabled", "--mount", "type=bind,src=" + pluginDir + ",dst=/plugins,readonly,bind-recursive=disabled", "--label", "localharness.sandbox=true"}
	for i, m := range mounts {
		mount := "type=bind,src=" + m.Path + ",dst=/extra/" + fmt.Sprint(i) + ",bind-recursive=disabled"
		if m.Access == "read" {
			mount += ",readonly"
		}
		args = append(args, "--mount", mount)
	}
	if len(network) > 0 {
		env.volume = "harness-egress-" + toolspec.NewID()
		if _, err = d.run(ctx, "volume", "create", env.volume); err != nil {
			return nil, err
		}
		env.proxy = "harness-egress-" + toolspec.NewID()
		proxyArgs := []string{"create", "--name", env.proxy, "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges=true", "--user", "0:0", "--memory", "128m", "--memory-swap", "128m", "--pids-limit", "32", "--cpus", "0.25", "--mount", "type=volume,src=" + env.volume + ",dst=/egress", "--label", "localharness.sandbox=true", d.image, "/usr/local/bin/harness", "sandbox-proxy"}
		proxyArgs = append(proxyArgs, network...)
		var out []byte
		out, err = d.run(ctx, proxyArgs...)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(out)) == "" {
			return nil, fmt.Errorf("empty proxy container result")
		}
		if _, err = d.run(ctx, "start", env.proxy); err != nil {
			return nil, err
		}
		// Readiness must be verified before starting the task-side relay.
		if _, err = d.run(ctx, "exec", env.proxy, "/bin/sh", "-c", "i=0; while [ ! -S /egress/proxy.sock ]; do i=$((i+1)); [ $i -lt 50 ] || exit 1; sleep .1; done"); err != nil {
			return nil, err
		}
		args = append(args, "--mount", "type=volume,src="+env.volume+",dst=/egress,readonly", "--env", "HTTP_PROXY=http://127.0.0.1:18080", "--env", "HTTPS_PROXY=http://127.0.0.1:18080", "--env", "http_proxy=http://127.0.0.1:18080", "--env", "https_proxy=http://127.0.0.1:18080", "--env", "NO_PROXY=127.0.0.1,localhost")
	}
	args = append(args, d.image)
	var out []byte
	out, err = d.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil, fmt.Errorf("empty task container result")
	}
	if _, err = d.run(ctx, "start", env.id); err != nil {
		return nil, err
	}
	if _, err = d.run(ctx, "exec", env.id, "/bin/sh", "-c", "test -w /workspace && test -x /usr/local/bin/harness && test -x /usr/bin/rg"); err != nil {
		return nil, err
	}
	return env, nil
}
func (d *manager) open(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return "", fmt.Errorf("executor closing")
	}
	pluginDir, err := os.MkdirTemp(d.plugins, "session-")
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(pluginDir, "empty"), 0755); err != nil {
		os.RemoveAll(pluginDir)
		return "", err
	}
	base := d.base
	id := toolspec.NewID()
	d.sessions[id] = &sandboxSession{id: id, base: base, plugins: pluginDir, grants: map[string]*environment{}, peers: map[string]*managedMCP{}, mcpGrants: map[string]string{}, executions: map[string]*environment{}}
	return id, nil
}
func (d *manager) session(id string) (*sandboxSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessions[id]
	if s == nil {
		return nil, fmt.Errorf("sandbox session unavailable; Runtime must decide what to do")
	}
	return s, nil
}
func (d *manager) closeSession(id string) error {
	d.mu.Lock()
	s := d.sessions[id]
	d.mu.Unlock()
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, p := range s.peers {
		p.Close()
	}
	var problems []error
	for _, e := range s.executions {
		if err := d.remove(e); err != nil {
			problems = append(problems, err)
		}
	}
	for _, e := range s.grants {
		if err := d.remove(e); err != nil {
			problems = append(problems, err)
		}
	}
	if err := d.remove(s.base); err != nil {
		problems = append(problems, err)
	}
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	d.mu.Lock()
	delete(d.sessions, id)
	d.mu.Unlock()
	return os.RemoveAll(s.plugins)
}
func (d *manager) Close() {
	d.mu.Lock()
	d.closed = true
	ids := []string{}
	for id := range d.sessions {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	clean := true
	for _, id := range ids {
		if err := d.closeSession(id); err != nil {
			clean = false
			fmt.Fprintln(os.Stderr, "sandbox cleanup not confirmed:", err)
		}
	}
	base := *d.base
	base.shared = false
	if err := d.remove(&base); err != nil {
		clean = false
		fmt.Fprintln(os.Stderr, "base sandbox cleanup not confirmed:", err)
	}
	if clean {
		os.RemoveAll(d.plugins)
	}
}

// Caller holds s.mu. MCP and elevated commands keep a dedicated container;
// ordinary commands use supervised process families in the shared base.
func (d *manager) executionLocked(ctx context.Context, s *sandboxSession, parent *environment, bundle string) (*environment, error) {
	if s.closed || len(s.executions) >= 8 || !parent.expires.IsZero() && time.Now().After(parent.expires) {
		return nil, fmt.Errorf("execution capacity/permission unavailable")
	}
	env, err := d.create(ctx, parent.mounts, parent.network, bundle)
	if err != nil {
		return nil, err
	}
	env.expires = parent.expires
	s.executions[env.id] = env
	if !env.expires.IsZero() {
		time.AfterFunc(time.Until(env.expires), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.executions[env.id] == env && d.remove(env) == nil {
				delete(s.executions, env.id)
			}
		})
	}
	return env, nil
}
func (d *manager) execution(ctx context.Context, session string, parent *environment, job string) (*environment, error) {
	s, err := d.session(session)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("session closed")
	}
	if parent.shared {
		env := &environment{id: parent.id, shared: true, job: job}
		s.executions[job] = env
		return env, nil
	}
	return d.executionLocked(ctx, s, parent, filepath.Join(s.plugins, "empty"))
}
func (d *manager) finishExecution(session string, env *environment) error {
	s, err := d.session(session)
	if err != nil {
		return d.remove(env)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := d.remove(env); err != nil {
		return err
	}
	key := env.id
	if env.shared {
		key = env.job
	}
	delete(s.executions, key)
	return nil
}
func (d *manager) grant(ctx context.Context, session string, args map[string]any) (any, error) {
	var p sandboxPermissions
	b, _ := json.Marshal(args)
	if err := toolspec.DecodeStrict(b, &p); err != nil {
		return nil, err
	}
	if p.MCPServer != "" && (p.Scope != "task" || !toolspec.ValidName(p.MCPServer)) {
		return nil, fmt.Errorf("MCP permissions require a valid mcp_server and scope=task")
	}
	if len(p.Filesystem)+len(p.Network) == 0 {
		return nil, fmt.Errorf("request at least one permission")
	}
	for i, m := range p.Filesystem {
		if !filepath.IsAbs(m.Path) || strings.ContainsAny(m.Path, ",\n\r") {
			return nil, fmt.Errorf("absolute path without comma/newline required")
		}
		real, err := filepath.EvalSymlinks(m.Path)
		if err != nil {
			return nil, err
		}
		if real != filepath.Clean(m.Path) {
			return nil, fmt.Errorf("request the canonical path, not a symlink: %s", real)
		}
		if real == "/" || within(real, d.plugins) || within(d.plugins, real) || within("/dev", real) || within("/proc", real) || within("/sys", real) || within("/var/run", real) {
			return nil, fmt.Errorf("protected control/system path cannot be granted")
		}
		if err = checkMount(real); err != nil {
			return nil, err
		}
		p.Filesystem[i].Path = real
	}
	for _, n := range p.Network {
		if err := validNetworkDestination(n); err != nil {
			return nil, err
		}
	}
	s, err := d.session(session)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(s.grants) >= 8 {
		return nil, fmt.Errorf("permission environment limit or closed session")
	}
	env, err := d.create(ctx, p.Filesystem, p.Network, filepath.Join(s.plugins, "empty"))
	if err != nil {
		return nil, err
	}
	ttl := p.TTL
	if ttl == 0 {
		ttl = 600
	}
	env.expires = time.Now().Add(time.Duration(ttl) * time.Second)
	env.scope = p.Scope
	if env.scope == "" {
		env.scope = "call"
	}
	id := toolspec.NewID()
	s.grants[id] = env
	if p.MCPServer != "" {
		s.mcpGrants[p.MCPServer] = id
	}
	// Expiry is execution cleanup only; no task persistence or recovery is implemented here.
	time.AfterFunc(time.Duration(ttl)*time.Second, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closed && s.grants[id] == env {
			if d.remove(env) == nil {
				delete(s.grants, id)
			}
		}
	})
	granted := []any{}
	for i, m := range p.Filesystem {
		granted = append(granted, map[string]string{"path": m.Path, "sandbox_path": fmt.Sprintf("/extra/%d", i), "access": m.Access})
	}
	return map[string]any{"permission_id": id, "filesystem": granted, "network": p.Network, "mcp_server": p.MCPServer, "scope": env.scope, "expires_at": env.expires.UTC().Format(time.RFC3339)}, nil
}
func (d *manager) environment(session, grant string, consume bool) (*environment, error) {
	s, err := d.session(session)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("session closed")
	}
	if grant == "" {
		return s.base, nil
	}
	env := s.grants[grant]
	if env == nil || time.Now().After(env.expires) || env.scope == "call" && env.used {
		return nil, fmt.Errorf("permission unavailable, expired or already used")
	}
	if consume && env.scope == "call" {
		env.used = true
	}
	return env, nil
}
func (d *manager) file(ctx context.Context, session string, env *environment, in toolspec.Invocation) (response toolspec.Response) {
	job := toolspec.NewID()
	worker, err := d.execution(ctx, session, &environment{id: env.id, shared: true}, job)
	if err != nil {
		return toolspec.Failure(in.CallID, "SANDBOX_EXECUTION", err.Error())
	}
	defer func() {
		if err := d.finishExecution(session, worker); err != nil {
			response = toolspec.Failure(in.CallID, "SANDBOX_STOP_UNCONFIRMED", err.Error())
			response.EffectsUnknown = true
		}
	}()
	cmd := d.command(ctx, "exec", "-i", env.id, "/usr/local/bin/harness", "sandbox-worker", "invoke", job)
	cmd.Cancel = func() error {
		if err := d.remove(worker); err != nil {
			return err
		}
		return cmd.Process.Kill()
	}
	data, _ := json.Marshal(in)
	cmd.Stdin = bytes.NewReader(data)
	out := &boundedBuffer{max: 1024 * 1024}
	errout := &boundedBuffer{max: 16384}
	cmd.Stdout = out
	cmd.Stderr = errout
	runErr := cmd.Run()

	if runErr != nil {
		v := toolspec.Failure(in.CallID, "SANDBOX_EXECUTION", toolspec.Preview(errout.String(), 500)+": "+runErr.Error())
		v.EffectsUnknown = true
		return v
	}
	var v toolspec.Response
	if err := toolspec.DecodeStrict(out.Bytes(), &v); err != nil {
		return toolspec.Failure(in.CallID, "SANDBOX_PROTOCOL", err.Error())
	}
	return v
}
func (d *manager) release(session string, env *environment) error {
	if env.scope != "call" {
		return nil
	}
	s, err := d.session(session)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = d.remove(env); err != nil {
		return err
	}
	for id, v := range s.grants {
		if v == env {
			delete(s.grants, id)
		}
	}
	return nil
}

func Within(parent, child string) bool { return within(parent, child) }
