package sandbox

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type Info struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Identity  string `json:"identity"`
	Instance  string `json:"instance"`
	Commands  bool   `json:"commands"`
	Backend   string `json:"backend"`
}
type Config struct {
	Workspace, ID, Token string
	AllowCommands        bool
	Backend, Image       string
	CPUs, Memory         string
}
type Server struct {
	sandbox *manager
	info    Info
	token   string
	root    *os.Root
	rg      string
	mu      sync.Mutex
	closed  bool
	filesMu sync.Mutex
	seen    map[string]bool
	jobs    map[string]*commandJob
	slots   chan struct{}
}
type CallRequest struct {
	Session   string         `json:"session,omitempty"`
	Version   int            `json:"version"`
	RequestID string         `json:"request_id"`
	Identity  string         `json:"identity"`
	Instance  string         `json:"instance"`
	CallID    string         `json:"call_id"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

func NewServer(c Config) (*Server, error) {
	if len(c.Token) < 32 || !taskIdentifier.MatchString(c.ID) {
		return nil, fmt.Errorf("executor needs an ID and token of at least 32 bytes")
	}
	p, err := filepath.Abs(c.Workspace)
	if err != nil {
		return nil, err
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(p)
	if err != nil {
		return nil, err
	}
	st, err := root.Stat(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	stat := st.Sys().(*syscall.Stat_t)
	rg, err := exec.LookPath("rg")
	if err != nil {
		root.Close()
		return nil, fmt.Errorf("install ripgrep (rg) on the executor: %w", err)
	}
	backend := c.Backend
	if backend == "" {
		backend = "docker"
	}
	if backend != "trusted-host" && backend != "docker" {
		root.Close()
		return nil, fmt.Errorf("unknown execution backend")
	}
	info := Info{Backend: backend, ID: c.ID, Workspace: p, Identity: signature([]any{c.ID, p, stat.Dev, stat.Ino, c.AllowCommands, backend}), Instance: toolspec.NewID(), Commands: c.AllowCommands}
	e := &Server{info: info, token: c.Token, root: root, rg: rg, seen: map[string]bool{}, jobs: map[string]*commandJob{}, slots: make(chan struct{}, 8)}
	if backend == "docker" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		image := c.Image
		if image == "" {
			image = "localharness-sandbox:dev"
		}
		e.sandbox, err = newManager(ctx, p, image, c.CPUs, c.Memory)
		if err != nil {
			root.Close()
			return nil, err
		}
	}
	return e, nil
}
func (e *Server) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	for _, j := range e.jobs {
		j.cancel()
	}
	e.mu.Unlock()
	e.mu.Lock()
	jobs := make([]*commandJob, 0, len(e.jobs))
	for _, j := range e.jobs {
		jobs = append(jobs, j)
	}
	e.mu.Unlock()
	for _, j := range jobs {
		<-j.done
	}
	if e.sandbox != nil {
		e.sandbox.Close()
	}
	e.filesMu.Lock()
	e.root.Close()
	e.filesMu.Unlock()
}
func (e *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+e.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/v1/info" {
		json.NewEncoder(w).Encode(e.info)
		return
	}
	if e.sandbox != nil && r.Method == "POST" && r.URL.Path == "/v1/session" {
		e.sandboxSessionHTTP(w, r)
		return
	}
	if e.sandbox != nil && r.Method == "POST" && r.URL.Path == "/v1/mcp" {
		e.sandboxMCPHTTP(w, r)
		return
	}
	if r.Method != "POST" || r.URL.Path != "/v1/call" {
		http.NotFound(w, r)
		return
	}
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	default:
		http.Error(w, "busy", 429)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 512*1024))
	if err != nil {
		http.Error(w, "request too large", 413)
		return
	}
	var q CallRequest
	if err = toolspec.DecodeStrict(data, &q); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	reply := func(v toolspec.Response) {
		b, err := json.Marshal(v)
		if err != nil || len(b) > 1024*1024 {
			v = toolspec.Failure(q.CallID, "OUTPUT_LIMIT", "executor response exceeds 1MiB")
			v.EffectsUnknown = true
			b, _ = json.Marshal(v)
		}
		w.Write(b)
	}
	reject := func(code, msg string) { v := toolspec.Failure(q.CallID, code, msg); v.Source = "executor"; reply(v) }
	if q.Version != 1 || q.Identity != e.info.Identity || q.Instance != e.info.Instance {
		reject("EXECUTOR_CHANGED", "executor/workspace binding changed")
		return
	}
	if !taskIdentifier.MatchString(q.RequestID) || len(q.CallID) > 256 || q.CallID == "" {
		reject("INVALID_ARGUMENTS", "invalid request/call ID")
		return
	}
	definition, ok := toolspec.Definitions(e.sandbox != nil)[q.Tool]
	if !ok {
		reject("UNKNOWN_TOOL", "unknown executor tool")
		return
	}
	if err = definition.Tool.InputSchema.Validate(q.Arguments, true); err != nil {
		reject("INVALID_ARGUMENTS", err.Error())
		return
	}
	if strings.HasSuffix(q.Tool, "command") && !e.info.Commands {
		reject("COMMANDS_DISABLED", "executor administrator has not enabled commands")
		return
	}
	e.mu.Lock()
	duplicate, full := e.seen[q.RequestID], len(e.seen) >= 100000
	if !duplicate && !full {
		e.seen[q.RequestID] = true
	}
	e.mu.Unlock()
	if duplicate {
		reject("DUPLICATE_REQUEST", "request already dispatched; inspect original result, do not replay")
		return
	}
	if full {
		reject("REQUEST_LIMIT", "executor request ledger full; restart only after reconciling active tasks")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	in := toolspec.Invocation{ProtocolVersion: 1, CallID: q.CallID, Tool: q.Tool, Arguments: q.Arguments, Workspace: e.info.Workspace}
	var result any
	if e.sandbox != nil {
		if q.Tool == "request_permissions" {
			result, err = e.sandbox.grant(ctx, q.Session, q.Arguments)
		} else {
			in.Config = map[string]any{"sandbox_session": q.Session}
			if q.Tool == "poll_command" || q.Tool == "stop_command" {
				result, err = e.command(ctx, in)
			} else {
				permission, _ := q.Arguments["permission_id"].(string)
				env, e2 := e.sandbox.environment(q.Session, permission, true)
				if e2 != nil {
					reject("PERMISSION_UNAVAILABLE", e2.Error())
					return
				}
				if q.Tool == "exec_command" {
					in.Config["sandbox_env"] = env
					result, err = e.command(ctx, in)
				} else {
					v := e.sandbox.file(ctx, q.Session, env, in)
					if env.scope == "call" {
						if err := e.sandbox.release(q.Session, env); err != nil {
							v = toolspec.Failure(q.CallID, "PERMISSION_CLEANUP_FAILED", err.Error())
							v.EffectsUnknown = true
						}
					}
					reply(v)
					return
				}
			}
		}
	} else if strings.HasSuffix(q.Tool, "command") {
		result, err = e.command(ctx, in)
	} else {
		// Serialize mutations and reads through this executor; another OS process is outside this lock.
		e.filesMu.Lock()
		result, err = runFile(ctx, in, e.root, e.info.Workspace, e.rg)
		e.filesMu.Unlock()
	}
	v := toolspec.Response{ProtocolVersion: 1, CallID: q.CallID, Source: "executor", OK: err == nil}
	if err != nil {
		v.Error = &toolspec.ToolError{Code: "EXECUTION_ERROR", Message: err.Error()}
		v.EffectsUnknown = strings.Contains(err.Error(), "result uncertain")
	} else {
		v.Result, err = json.Marshal(result)
		if err != nil {
			v = toolspec.Failure(q.CallID, "PROTOCOL_ERROR", err.Error())
		}
	}
	reply(v)
}

func (e *Server) Info() Info { return e.info }

func NewRequestID() string { return toolspec.NewID() }
