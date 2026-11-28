// Package webapp is a small local HTTP adapter for the existing harness.
package webapp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/liveevents"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/modelconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

//go:embed static
var assets embed.FS

const DefaultAddress = "127.0.0.1:8763"

// Config 是 web 适配层的启动参数；Client 为 nil 表示模型不可用，但插件管理仍可工作。
type Config struct {
	Reviewer           harness.ReviewFunc
	Store              *harness.Store
	Client             *harness.ModelClient
	ModelError         string
	Address            string
	MaxTurns, MaxCalls int
	Timeout            time.Duration
}

func (c Config) modelName() string {
	if c.Client == nil {
		return ""
	}
	if c.Client.Model == "" {
		return harness.DefaultModel
	}
	return c.Client.Model
}

// Server 持有本地 HTTP 状态：token 每次启动随机生成，runs/previews 只在内存中。
type Server struct {
	db         *taskdb.DB
	live       *liveevents.Store
	config     Config
	ctx        context.Context
	token      string
	mu         sync.Mutex
	runs       map[string]*run
	order      []string
	closed     bool
	workers    sync.WaitGroup
	previews   map[string]preview
	checkSlots chan struct{}
}

// randomID 生成 16 字节的 OS 随机 ID；随机源不可用时直接 panic，安全令牌不能降级。
func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("OS random source unavailable")
	}
	return hex.EncodeToString(b[:])
}

// New 校验监听地址与预算参数，并生成进程内 API token。
func New(ctx context.Context, c Config) (*Server, error) {
	if c.Store == nil {
		return nil, fmt.Errorf("store required")
	}
	if c.Address == "" {
		c.Address = DefaultAddress
	}

	// 只允许回环地址：这个服务没有任何远程认证能力，绑定 0.0.0.0 会直接暴露给局域网。
	host, port, err := net.SplitHostPort(c.Address)
	n, e := strconv.Atoi(port)
	if err != nil || host != "127.0.0.1" || e != nil || n < 0 || n > 65535 {
		return nil, fmt.Errorf("serve address must be 127.0.0.1:<port>")
	}

	if c.MaxTurns == 0 {
		c.MaxTurns = harness.DefaultMaxTurns
	}
	if c.MaxCalls == 0 {
		c.MaxCalls = harness.DefaultMaxCalls
	}
	if c.Timeout == 0 {
		c.Timeout = 5 * time.Minute
	}
	if c.MaxTurns < 1 || c.MaxCalls < 1 || c.Timeout < 0 {
		return nil, fmt.Errorf("positive budgets required")
	}
	db, err := taskdb.Open(c.Store.Home)
	if err != nil {
		return nil, err
	}
	var live *liveevents.Store
	if db.IsMySQL() {
		live, err = liveevents.Open()
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Server{db: db, live: live, config: c, ctx: ctx, token: randomID(), runs: map[string]*run{}, previews: map[string]preview{}, checkSlots: make(chan struct{}, 3)}, nil
}

// Serve 启动监听直到 ctx 取消；关闭顺序是“先取消 run，再关闭 HTTP”，避免 handler 卡在审批上。
func Serve(ctx context.Context, c Config) error {
	app, err := New(ctx, c)
	if err != nil {
		return err
	}

	defer app.Close()
	if !app.db.IsMySQL() {
		archiveCtx, stopArchive := context.WithCancel(ctx)
		archiveDone := make(chan struct{})
		go func() {
			defer close(archiveDone)
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-archiveCtx.Done():
					return
				case <-ticker.C:
					if e := harness.RetryArchives(archiveCtx, c.Store); e != nil && archiveCtx.Err() == nil {
						fmt.Fprintln(os.Stderr, "Archive retry:", e)
					}
				}
			}
		}()
		defer func() { stopArchive(); <-archiveDone }()
	}

	if os.Getenv("HARNESS_EXECUTOR_URL") != "" {
		runner := &harness.Runner{Store: c.Store}
		bindings, discoveryErr := runner.Discover(ctx)
		runner.Close()
		if discoveryErr != nil {
			return fmt.Errorf("startup tool discovery: %w", discoveryErr)
		}
		fmt.Fprintf(os.Stderr, "Startup tool discovery: %d tools ready; task MCP sessions remain independent\n", len(bindings))
	}
	listener, err := net.Listen("tcp", app.config.Address)
	if err != nil {
		return fmt.Errorf("local web listener: %w", err)
	}
	// 端口传 0 时回填真实地址，Host 校验必须用实际监听地址。
	app.config.Address = listener.Addr().String()
	// 各项超时限制慢速请求；MaxHeaderBytes 防止超大头部耗尽内存。
	server := &http.Server{Handler: app, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
	go func() {
		<-ctx.Done()
		app.cancelAll()

		// 给已有连接 5 秒收尾时间，仍不退出则强制关闭。
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(stop)
	}()

	fmt.Fprintf(os.Stderr, "Local web: http://%s\nModel: %s (configured=%t); execution mode follows configured executor; see executor startup log.\n", app.config.Address, c.modelName(), c.Client != nil)
	err = server.Serve(listener)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// ServeHTTP 是所有路由的统一入口：先做安全头与 Host/Origin/token 校验，再分发请求。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 静态资源与 API 共用同一套安全头；CSP 限制脚本/样式来源，frame-ancestors 防点击劫持。
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Cache-Control", "no-store")

	// 校验 Host 防止 DNS rebinding：恶意域名解析到 127.0.0.1 也不能访问本服务。
	if r.Host != s.config.Address {
		apiError(w, 403, "invalid local Host")
		return
	}
	// 允许空 Origin（curl、同源导航），但任何其它 Origin 都视为跨站访问。
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+s.config.Address {
		apiError(w, 403, "cross-origin access denied")
		return
	}

	// bootstrap 不要求 token：页面首次加载时还没有 token，只能依赖 Host/Origin 防护。
	if r.URL.Path == "/api/bootstrap" {
		if !method(w, r, http.MethodGet) {
			return
		}
		reply(w, 200, map[string]any{"token": s.token, "workspace": s.config.Store.Workspace, "model": s.config.modelName(), "model_ready": s.config.Client != nil, "queued_workers": s.db.IsMySQL(), "model_error": s.config.ModelError, "max_turns": s.config.MaxTurns, "max_calls": s.config.MaxCalls, "timeout": s.config.Timeout.String()})
		return
	}

	// 其余 /api/ 一律要求 token；常量时间比较避免通过响应时间逐字节猜测。
	if strings.HasPrefix(r.URL.Path, "/api/") {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Harness-Token")), []byte(s.token)) != 1 {
			apiError(w, 403, "same-origin API token required")
			return
		}

		switch r.URL.Path {
		case "/api/mcp/servers":
			s.listMCP(w, r)
		case "/api/mcp/check":
			s.checkMCP(w, r)
		case "/api/plugins":
			if !method(w, r, "GET") {
				return
			}
			p, err := s.config.Store.List()
			if err != nil {
				apiError(w, 500, err.Error())
				return
			}
			discovered, err := s.config.Store.Tools()
			if err != nil {
				apiError(w, 500, err.Error())
				return
			}
			for i := range p {
				if !p[i].Enabled {
					continue
				}
				p[i].Manifest.Tools = []harness.Tool{}
				for _, binding := range discovered {
					if binding.PluginID == p[i].Manifest.ID {
						p[i].Manifest.Tools = append(p[i].Manifest.Tools, binding.Tool)
					}
				}
				sort.Slice(p[i].Manifest.Tools, func(a, b int) bool { return p[i].Manifest.Tools[a].Name < p[i].Manifest.Tools[b].Name })
			}
			reply(w, 200, p)
		case "/api/plugins/config":
			if !method(w, r, "POST") {
				return
			}
			var a struct {
				PluginID string `json:"plugin_id"`
				Key      string `json:"key"`
				Value    any    `json:"value"`
			}
			if !body(w, r, &a) {
				return
			}
			if err := s.config.Store.Configure(a.PluginID, a.Key, a.Value); err != nil {
				apiError(w, 400, err.Error())
				return
			}
			reply(w, 200, map[string]bool{"ok": true})
		case "/api/plugins/enable":
			if !method(w, r, "POST") {
				return
			}
			var a struct {
				PluginID string `json:"plugin_id"`
				Enabled  *bool  `json:"enabled"`
			}
			if !body(w, r, &a) {
				return
			}
			// 用指针区分“没传 enabled”与“显式传 false”，避免误禁用。
			if a.Enabled == nil {
				apiError(w, 400, "enabled boolean required")
				return
			}
			if err := s.config.Store.Enable(a.PluginID, *a.Enabled); err != nil {
				apiError(w, 400, err.Error())
				return
			}
			reply(w, 200, map[string]bool{"ok": true})
		case "/api/plugins/preview":
			s.previewZIP(w, r)
		case "/api/plugins/install":
			s.installPreview(w, r)
		case "/api/task-controls":
			s.taskControls(w, r)
		case "/api/projects":
			s.projects(w, r)
		case "/api/sessions":
			s.sessions(w, r)
		case "/api/drain":
			s.drain(w, r)
		case "/api/tasks":
			s.savedTasks(w, r)
		case "/api/runs":
			if r.Method == http.MethodGet {
				s.listRuns(w, r)
			} else {
				s.startRun(w, r)
			}
		default:
			if strings.HasPrefix(r.URL.Path, "/api/runs/") {
				s.runRoute(w, r)
			} else {
				apiError(w, 404, "unknown API")
			}
		}
		return
	}

	// 非 API 路径只提供静态页面，且只允许 GET。
	if !method(w, r, "GET") {
		return
	}
	if r.URL.Path == "/manus-routes.json" {
		reply(w, 200, map[string]any{"routes": []any{map[string]string{"path": "/", "title": "yoris"}}})
		return
	}
	if r.URL.Path == "/" || r.URL.Path == "/mcp" {
		page := "static/index.html"
		if r.URL.Path == "/mcp" {
			page = "static/mcp.html"
		}
		b, err := assets.ReadFile(page)
		if err != nil {
			apiError(w, 500, "UI unavailable")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/static/") {
		sub, _ := fs.Sub(assets, "static")
		http.StripPrefix("/static/", http.FileServer(http.FS(sub))).ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// method 校验 HTTP 方法，失败时返回 405 并带上 Allow 头。
func method(w http.ResponseWriter, r *http.Request, want string) bool {
	if r.Method == want {
		return true
	}
	w.Header().Set("Allow", want)
	apiError(w, 405, "method must be "+want)
	return false
}

// body 校验 Content-Type 与体积，再用严格解码把 JSON 读入 dst。
func body(w http.ResponseWriter, r *http.Request, dst any) bool {
	// 只接受 application/json：这同时阻止浏览器用表单发起简单请求绕过预检。
	if strings.Split(r.Header.Get("Content-Type"), ";")[0] != "application/json" {
		apiError(w, 415, "application/json required")
		return false
	}

	r.Body = http.MaxBytesReader(w, r.Body, 512*1024)
	data, err := io.ReadAll(r.Body)
	if err == nil {
		err = harness.DecodeStrict(data, dst)
	}
	if err != nil {
		apiError(w, 400, "invalid JSON request: "+err.Error())
		return false
	}
	return true
}

// reply 统一输出 JSON 响应并设置内容类型。
func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// apiError 用统一的 {"error": ...} 结构返回失败。
func apiError(w http.ResponseWriter, status int, message string) {
	reply(w, status, map[string]string{"error": message})
}

// cancelAll 取消所有已登记的 run；关服与收到取消信号时调用，重复取消是幂等的。
func (s *Server) cancelAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		r.cancel()
	}
}

// Close 取消所有 run 并清理尚未安装的预览目录，进程退出时不留下临时文件。
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancelAll()
	s.workers.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.previews {
		_ = os.RemoveAll(p.dir)
	}
	s.previews = map[string]preview{}
	s.live.Close()
	s.db.Close()
}

// ModelFromEnv uses the same provider configuration as CLI and approval.
func ModelFromEnv() (*harness.ModelClient, error) {
	c, err := modelconfig.Load()
	if err != nil {
		return nil, err
	}
	return &harness.ModelClient{Key: c.Key, Model: c.Model, BaseURL: c.BaseURL}, nil
}
