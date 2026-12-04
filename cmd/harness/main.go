package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sandbox"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/webapp"
)

// help 是 CLI 唯一的用法说明，避免文档与参数解析逻辑各说一套。
const help = `yoris
Usage (run from the project directory):
  yoris install <plugin-directory> [--trust]
  yoris list
  yoris show <plugin-id>
  yoris config <plugin-id> <key> <json-value>
  yoris enable|disable <plugin-id>
  yoris tools
  yoris call <plugin-id> <tool-name> <json-object>
  yoris resolve <task-id> <step:call-id> <verified-result-json>
  yoris resume <task-id>
  yoris projects
  yoris project-create '<title>'
  yoris sessions [--project <id>]
  yoris session-create '<title>' [--project <id>]
  yoris tasks [--project <id>] [--session <id>]
  yoris run '<goal>' [--project <id>] [--session <id>] [--request-id <id>] [--task-id <id>]
  yoris controls <task-id>
  yoris decide <task-id> <request-id> approve|reject|retry|skip
  yoris cancel <task-id>
  yoris archive <task-id>
  yoris session-log --project <id> --session <id> [first-seq last-seq]
  yoris start --home <outside-workspace> [--sandbox-cpus 4] [--sandbox-memory 8g]
  yoris worker [--id NAME] [--slots 2] [--lease 30s] [--poll 250ms]
  yoris serve [--addr 127.0.0.1:8763]
  yoris executor --workspace <directory> --id <id> [--addr 127.0.0.1:8770] [--allow-commands]
  yoris help
Options may appear before or after positional arguments.
  --home <directory>      Registry/installed plugins (default .harness)
  --workspace <directory> Base for plugin relative paths (default cwd)
  --trace <file>          Explicitly save tool arguments/results; use non-sensitive data
  --max-turns <integer>   Run model-request limit (default 12, positive)
  --max-calls <integer>   Run tool-call limit (default 24, positive)
  --timeout <duration>    Run total time including approval (default 5m, e.g. 10m)
  --addr <host:port>      Serve address, 127.0.0.1 only (default 127.0.0.1:8763)
Executor defaults to Docker isolation; --backend trusted-host explicitly disables it.
Without an executor, local MCP plugins run as trusted host code. Agent sends tool data to the configured model provider.
`

// options 汇总所有子命令共享的全局参数；未显式指定时由 parseOptions 或下游补默认值。
type options struct {
	sandboxCPUs, sandboxMemory, sandboxImage string
	trust                                    bool
	resume                                   bool
	taskID, project, session, requestID      string
	home, workspace, trace, addr             string
	maxTurns, maxCalls                       int
	timeout                                  time.Duration
}

// parseOptions 解析可出现在位置参数前后的全局选项，返回选项和剩余的位置参数。
// 未识别的 "--xxx" 会落入 rest，交给各子命令的参数个数校验报错，不会被静默忽略。
func parseOptions(args []string) (options, []string, error) {
	// home 为空时由 NewStore 回落到 <workspace>/.harness；workspace 为空则取当前目录。
	o := options{home: os.Getenv("HARNESS_HOME"), workspace: os.Getenv("HARNESS_WORKSPACE"), maxTurns: harness.DefaultMaxTurns, maxCalls: harness.DefaultMaxCalls, timeout: 5 * time.Minute, sandboxCPUs: "4", sandboxMemory: "4g", sandboxImage: "localharness-sandbox:dev"}
	rest := []string{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--trust":
			o.trust = true
		case "--approve-writes", "--policy":
			return o, nil, fmt.Errorf("%s was removed; host-registered Auto tools bypass review; other tools use model review with human fallback", args[i])
		case "--project", "--session", "--request-id", "--sandbox-cpus", "--sandbox-memory", "--sandbox-image", "--task-id", "--home", "--workspace", "--trace", "--max-turns", "--max-calls", "--timeout", "--addr":
			key := args[i]
			i++
			if i >= len(args) {
				return o, nil, fmt.Errorf("%s needs a value", key)
			}

			switch key {
			case "--sandbox-cpus":
				o.sandboxCPUs = args[i]
			case "--sandbox-memory":
				o.sandboxMemory = args[i]
			case "--sandbox-image":
				o.sandboxImage = args[i]
			case "--project", "--session", "--request-id", "--task-id":
				if !taskstate.ValidID.MatchString(args[i]) {
					return o, nil, fmt.Errorf("invalid %s", key)
				}
				switch key {
				case "--project":
					o.project = args[i]
				case "--session":
					o.session = args[i]
				case "--request-id":
					o.requestID = args[i]
				case "--task-id":
					o.taskID = args[i]
				}
			case "--home":
				o.home = args[i]
			case "--workspace":
				o.workspace = args[i]
			case "--trace":
				o.trace = args[i]
			case "--addr":
				o.addr = args[i]
			case "--max-turns", "--max-calls":
				// 预算必须是正整数：0 会被下游当成“使用默认值”，所以这里直接拒绝。
				value, err := strconv.Atoi(args[i])
				if err != nil || value < 1 {
					return o, nil, fmt.Errorf("%s needs a positive integer", key)
				}
				if key == "--max-turns" {
					o.maxTurns = value
				} else {
					o.maxCalls = value
				}
			case "--timeout":
				// 超时覆盖模型请求、工具执行和审批等待，必须是正 duration（如 5m）。
				value, err := time.ParseDuration(args[i])
				if err != nil || value <= 0 {
					return o, nil, fmt.Errorf("%s needs a positive duration (e.g. 5m)", key)
				}
				o.timeout = value
			}
		default:
			rest = append(rest, args[i])
		}
	}
	return o, rest, nil
}

// printJSON 以两空格缩进、保留可读字符的方式输出 JSON，方便 CLI 直接阅读。
func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// shorten 按 rune 截断终端输出；按字节切会切坏 UTF-8 多字节字符。
func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// jsonText 把值压成单行 JSON 仅用于日志展示；序列化失败时返回空串。
func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }

// confirm 实现“默认拒绝”的终端确认：只有 y/yes 才返回 true。
func confirm(ctx context.Context, reader *bufio.Reader, prompt string) bool {
	fmt.Fprint(os.Stderr, prompt+" [y/N] ")

	// 读取 stdin 放进 goroutine：调用方被 ctx 取消时可以立即返回 false，而不是卡在终端输入上。
	answer := make(chan string, 1)
	go func() {
		s, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			s = ""
		}
		answer <- s
	}()

	select {
	case <-ctx.Done():
		return false
	case s := <-answer:
		s = strings.ToLower(strings.TrimSpace(s))
		return s == "y" || s == "yes"
	}
}

// execute 是 CLI 的唯一入口：解析选项、按子命令分发，并为 call/run 装配模型与审批。
func execute(ctx context.Context, args []string) (runErr error) {
	if len(args) > 0 && args[0] == "worker" {
		return workerCommand(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "sandbox-mcp" {
		return sandbox.MCPWorker(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "sandbox-worker" {
		return sandbox.Worker(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "sandbox-proxy" {
		return sandbox.Proxy(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "executor" {
		return sandbox.Serve(ctx, args[1:])
	}
	o, args, err := parseOptions(args)
	if err != nil {
		return err
	}

	// 无子命令或 help 只打印用法，不触碰 registry。
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Print(help)
		return nil
	}

	// workspace 是所有插件相对路径的基准，未显式指定时取当前目录。
	if o.workspace == "" {
		o.workspace, err = os.Getwd()
		if err != nil {
			return err
		}
	}

	store, err := harness.NewStore(o.workspace, o.home)
	if err != nil {
		return err
	}

	project := o.project
	if project == "" {
		project = taskdb.DefaultProjectID
	}
	var db *taskdb.DB
	switch args[0] {
	case "projects", "sessions", "project-create", "session-create", "session-log", "tasks", "controls", "decide", "cancel", "archive", "resolve", "resume", "run":
		db, err = taskdb.Open(store.Home)
		if err != nil {
			return err
		}
		defer db.Close()
	}
	if o.project == "" && o.session != "" && (args[0] == "tasks" || args[0] == "run") {
		session, err := db.GetSession(o.session)
		if err != nil {
			return err
		}
		project = session.ProjectID
	}
	// Validate an explicit scope before exposing task records or changing controls.
	switch args[0] {
	case "controls", "decide", "cancel", "archive", "resolve", "resume":
		if len(args) > 1 && (o.project != "" || o.session != "") {
			task, err := db.TaskMetadata(args[1])
			if err != nil {
				return err
			}
			if o.project != "" && task.ProjectID != o.project || o.session != "" && task.SessionID != o.session {
				return sql.ErrNoRows
			}
		}
	}
	switch args[0] {
	case "session-log":
		if o.project == "" || o.session == "" || (len(args) != 1 && len(args) != 3) {
			return fmt.Errorf("usage: yoris session-log --project <id> --session <id> [first-seq last-seq]")
		}
		first, last := int64(1), int64(0)
		if len(args) == 3 {
			var err error
			if first, err = strconv.ParseInt(args[1], 10, 64); err != nil {
				return err
			}
			if last, err = strconv.ParseInt(args[2], 10, 64); err != nil {
				return err
			}
		}
		return db.WriteSessionLog(ctx, o.project, o.session, first, last, os.Stdout)
	case "projects", "sessions":
		if len(args) != 1 {
			return fmt.Errorf("usage: harness %s", args[0])
		}
		if args[0] == "projects" {
			rows, e := db.ListProjects()
			if e != nil {
				return e
			}
			return printJSON(rows)
		}
		rows, e := db.ListSessions(project)
		if e != nil {
			return e
		}
		return printJSON(rows)
	case "project-create", "session-create":
		if len(args) != 2 {
			return fmt.Errorf("usage: harness %s <title>", args[0])
		}
		title := strings.TrimSpace(args[1])
		if title == "" || len([]rune(title)) > 100 {
			return fmt.Errorf("provide a title between 1 and 100 characters")
		}
		id := strings.ToLower(rand.Text())
		if args[0] == "project-create" {
			if e := db.CreateProject(id, title); e != nil {
				return e
			}
			return printJSON(taskdb.Project{ID: id, Title: title})
		}
		if e := db.CreateSession(project, id, title); e != nil {
			return e
		}
		session, err := db.GetSession(id)
		if err != nil {
			return err
		}
		return printJSON(session)
	case "tasks":
		if len(args) != 1 {
			return fmt.Errorf("usage: harness tasks")
		}
		var rows []taskdb.Task
		var e error
		if o.project != "" || o.session != "" {
			rows, e = db.ListSessionTasks(project, o.session)
		} else {
			rows, e = db.Tasks()
		}
		if e != nil {
			return e
		}
		return printJSON(rows)
	case "controls":
		if len(args) != 2 {
			return fmt.Errorf("usage: harness controls <task-id>")
		}
		rows, e := db.Controls(args[1])
		if e != nil {
			return e
		}
		return printJSON(rows)
	case "decide":
		if len(args) != 4 {
			return fmt.Errorf("usage: harness decide <task-id> <request-id> approve|reject|retry|skip")
		}
		return db.Decide(args[2], args[1], args[3])
	case "cancel":
		if len(args) != 2 {
			return fmt.Errorf("usage: harness cancel <task-id>")
		}
		if _, e := db.TaskMetadata(args[1]); e != nil {
			return e
		}
		return db.Cancel(args[1])
	}
	if args[0] == "archive" {
		if len(args) != 2 {
			return fmt.Errorf("usage: harness archive <task-id>")
		}
		if db.IsMySQL() {
			return harness.ArchiveSessionForTask(ctx, store, db, args[1])
		}
		t, e := harness.OpenArchiveTask(store, args[1])
		if e != nil {
			return e
		}
		defer t.Close()
		return t.ArchiveNow(ctx)
	}
	if args[0] == "resolve" {
		if len(args) != 4 {
			return fmt.Errorf("usage: harness resolve <task-id> <step:call-id> '<verified Response JSON>'")
		}
		var result harness.Response
		if e := harness.DecodeStrict([]byte(args[3]), &result); e != nil {
			return e
		}
		return harness.ResolveTask(store, args[1], args[2], result)
	}
	queuedResume := false
	if args[0] == "resume" {
		if len(args) != 2 {
			return fmt.Errorf("usage: harness resume <task-id>")
		}
		task, err := db.Task(args[1])
		if errors.Is(err, sql.ErrNoRows) && !db.IsMySQL() {
			// Older local checkpoints may predate the SQL task registry.
			state, err := harness.LoadTaskState(store, args[1])
			if err != nil {
				return err
			}
			task = taskdb.Task{ID: state.ID, SessionID: state.SessionID, Goal: state.Goal, Status: state.Status, Revision: state.Revision}
		} else if err != nil {
			return err
		} else {
			queuedResume = task.Status == "queued" && task.Revision == 0
		}
		if task.Status == "cancelled" {
			return fmt.Errorf("task has been cancelled")
		}
		if db.IsMySQL() {
			if task.Status != "completed" {
				if err := db.EnqueueResume(task.ID); err != nil {
					return err
				}
			}
			return printJSON(map[string]any{"task_id": task.ID, "session_id": task.SessionID})
		}
		o.session, o.taskID = task.SessionID, task.ID
		o.resume = !queuedResume
		args = []string{"run", task.Goal}
	}
	reader := bufio.NewReader(os.Stdin)
	// expect 按子命令校验位置参数个数，错误信息统一引导到 help。
	expect := func(n int) error {
		if len(args) != n {
			return fmt.Errorf("invalid arguments for %s; run harness help", args[0])
		}
		return nil
	}

	switch args[0] {
	case "start", "serve":
		if err = expect(1); err != nil {
			return err
		}

		if args[0] == "start" {
			runCtx, cleanup, err := startExecutor(ctx, store, o)
			if err != nil {
				return err
			}
			defer cleanup()
			ctx = runCtx
			if os.Getenv("HARNESS_MYSQL_DSN") != "" {
				// Local all-in-one launcher. Ingress still only enqueues tasks.
				wctx, stop := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() {
					done <- workerCommand(wctx, []string{"--home", store.Home, "--workspace", store.Workspace, "--timeout", o.timeout.String(), "--max-turns", strconv.Itoa(o.maxTurns), "--max-calls", strconv.Itoa(o.maxCalls)})
					stop()
				}()
				defer func() {
					stop()
					if e := <-done; e != nil && runErr == nil {
						runErr = e
					}
				}()
				ctx = wctx
			}
		}

		// 模型不可用不阻塞启动：Web 界面仍可管理插件，run 时再把原因回显给用户。
		client, modelErr := webapp.ModelFromEnv()
		message := ""
		if modelErr != nil {
			message = modelErr.Error()
		}
		return webapp.Serve(ctx, webapp.Config{Store: store, Reviewer: harness.ReviewerFromEnv(), Client: client, ModelError: message, Address: o.addr, MaxTurns: o.maxTurns, MaxCalls: o.maxCalls, Timeout: o.timeout})
	case "install":
		if err = expect(2); err != nil {
			return err
		}

		// 安装前先读 manifest 并展示声明的权限：插件以当前用户身份执行本地代码，不是沙箱。
		m, err := harness.ReadManifest(args[1])
		if err != nil {
			return err
		}
		fmt.Printf("Installing %s %s; declared permissions=%v\n", m.ID, m.Version, m.Permissions)

		// 非 --trust 必须交互确认；安装完成后仍是 disabled，需要人工配置并显式 enable。
		if !o.trust && !confirm(ctx, reader, "This plugin runs local code as your user, without a sandbox. Trust it?") {
			return fmt.Errorf("installation not approved")
		}
		id, err := store.Install(args[1])
		if err != nil {
			return err
		}
		fmt.Printf("Installed %s (disabled). Review/configure, then enable.\n", id)
		return nil
	case "list":
		if err = expect(1); err != nil {
			return err
		}
		plugins, err := store.List()
		if err != nil {
			return err
		}
		if len(plugins) == 0 {
			fmt.Println("No plugins installed. Use harness install <directory>.")
		}
		for _, p := range plugins {
			state := "disabled"
			if p.Enabled {
				state = "enabled"
			}
			fmt.Printf("%-14s %-8s %-9s %s\n", p.Manifest.ID, p.Manifest.Version, state, p.Manifest.Description)
		}
		return nil
	case "show":
		if err = expect(2); err != nil {
			return err
		}
		p, err := store.Get(args[1])
		if err != nil {
			return err
		}
		return printJSON(p)
	case "config":
		if err = expect(4); err != nil {
			return err
		}

		// 配置值必须是合法 JSON：字符串需要引号，避免 "5" 与 5 之类的歧义。
		var value any
		if err = harness.DecodeStrict([]byte(args[3]), &value); err != nil {
			return fmt.Errorf("config value must be JSON (strings need quotes): %w", err)
		}
		if err = store.Configure(args[1], args[2], value); err != nil {
			return err
		}

		// 回显完整配置，便于确认逐字段设置后的最终状态。
		p, err := store.Get(args[1])
		if err != nil {
			return err
		}
		return printJSON(p.Config)
	case "enable", "disable":
		if err = expect(2); err != nil {
			return err
		}
		// Enable 内部做 requireAll 校验，缺必填配置的插件无法直接启用。
		if err = store.Enable(args[1], args[0] == "enable"); err != nil {
			return err
		}
		fmt.Printf("%s: %s\n", args[1], args[0])
		return nil
	case "tools":
		if err = expect(1); err != nil {
			return err
		}
		tools, err := store.Tools()
		if err != nil {
			return err
		}

		// 名称排序保证输出稳定，便于 diff 和脚本处理。
		names := []string{}
		for name := range tools {
			names = append(names, name)
		}
		sort.Strings(names)
		result := []any{}
		for _, name := range names {
			b := tools[name]
			result = append(result, map[string]any{"name": name, "description": b.Tool.Description, "effect": b.Tool.Effect, "input_schema": b.Tool.InputSchema})
		}
		return printJSON(result)
	case "call", "run":
		// 这两个子命令要先装配 Runner，因此延后到 switch 之后统一处理。
		if args[0] == "call" {
			if err = expect(4); err != nil {
				return err
			}
		} else {
			if err = expect(2); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown command %s; run harness help", args[0])
	}

	if args[0] == "run" && !o.resume && !queuedResume {
		if strings.TrimSpace(args[1]) == "" {
			return fmt.Errorf("goal is empty")
		}
		if o.taskID == "" {
			o.taskID = "task-" + strings.ToLower(rand.Text())
		}
		if db.IsMySQL() {
			if o.requestID == "" {
				o.requestID = o.taskID
			}
			id, replay, err := db.SubmitOrSteer(project, o.session, o.taskID, o.requestID, args[1])
			if err != nil {
				return err
			}
			row, err := db.Task(id)
			if err != nil {
				return err
			}
			return printJSON(map[string]any{"task_id": id, "project_id": row.ProjectID, "session_id": row.SessionID, "status": row.Status, "replay": replay})
		}
		id, replay, err := db.Submit(project, o.session, o.taskID, o.requestID, args[1])
		if err != nil {
			return err
		}
		// Register cleanup before trace or model setup can fail. A worker may
		// already have claimed this task by the time this process handles an error.
		if !replay {
			defer func() {
				if runErr != nil {
					if err := db.FailQueued(id, runErr.Error()); err != nil && !errors.Is(err, taskdb.ErrConflict) {
						runErr = fmt.Errorf("%w (finalize submission: %v)", runErr, err)
					}
				}
			}()
		}
		task, err := db.Task(id)
		if err != nil {
			return err
		}
		if replay {
			return printJSON(map[string]any{"task_id": id, "session_id": task.SessionID, "project_id": task.ProjectID, "status": task.Status, "replay": true})
		}
		o.session = task.SessionID
		fmt.Fprintln(os.Stderr, "Project:", task.ProjectID, "Session:", o.session)
	}

	// trace 用 O_EXCL 打开，绝不覆盖已有文件；文件包含工具参数与结果，可能需要自行脱敏。
	var trace *os.File
	if o.trace != "" {
		if err = os.MkdirAll(filepath.Dir(o.trace), 0700); err != nil {
			return err
		}
		trace, err = os.OpenFile(o.trace, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return fmt.Errorf("trace (never overwrites): %w", err)
		}
		defer trace.Close()
		fmt.Fprintln(os.Stderr, "Trace enabled: arguments/results may contain local data. No internal reasoning is recorded.")
	}

	// emit 把 Runner 事件同时写入 trace 与终端；终端内容给人工阅读，长文本会截断。
	streamingText := false
	emit := func(e harness.Event) {
		if trace != nil {
			if err := json.NewEncoder(trace).Encode(e); err != nil {
				fmt.Fprintln(os.Stderr, "trace write failed:", err)
			}
		}

		if streamingText && e.Type != "assistant_delta" {
			fmt.Fprintln(os.Stderr)
			streamingText = false
		}
		switch e.Type {
		case "assistant_delta":
			if !streamingText {
				fmt.Fprint(os.Stderr, "[generating] ")
				streamingText = true
			}
			fmt.Fprint(os.Stderr, e.Message)
		case "assistant_incomplete":
			fmt.Fprintln(os.Stderr, "[incomplete] Generation interrupted; partial text is not a completed answer.")
		case "model_request":
			fmt.Fprintln(os.Stderr, "[model]", e.Message)
		case "assistant":
			fmt.Fprintln(os.Stderr, "[plan]", e.Message)
		case "tool_start":
			fmt.Fprintf(os.Stderr, "[tool] %s %s\n", e.Tool, shorten(jsonText(e.Arguments), 500))
		case "approval_required":
			// 审批必须展示完整参数：用户要据此决定是否真的执行。
			fmt.Fprintf(os.Stderr, "[approval context] %s\n", jsonText(e.Approval))
			fmt.Fprintf(os.Stderr, "[approval] %s full arguments:\n%s\n", e.Tool, jsonText(e.Arguments))
		case "approval_decision":
			fmt.Fprintf(os.Stderr, "[approval decision] %s %s\n", e.Tool, jsonText(e.Decision))
		case "approved":
			fmt.Fprintln(os.Stderr, "[approved]", e.Tool)
		case "tool_result", "tool_rejected":
			fmt.Fprintf(os.Stderr, "[result] %s (%d ms) %s\n", e.Tool, e.Milliseconds, shorten(jsonText(e.Response), 1200))
		case "final":
			fmt.Println("\n--- Final answer ---\n" + e.Message)
		case "aborted":
			fmt.Fprintln(os.Stderr, "[aborted]", e.Message)
		}
	}

	runner := &harness.Runner{Store: store, Reviewer: harness.ReviewerFromEnv(), Goal: strings.Join(args[1:], " "), Emit: emit, Approve: func(ctx context.Context, request harness.ApprovalRequest) bool {
		return confirm(ctx, reader, "Approve this operation?")
	}}

	defer runner.Close()
	if args[0] == "call" {
		// 直接调用没有模型侧 id，固定用 "direct-1"，以便与回包 call_id 对照。
		var input map[string]any
		if err = harness.DecodeStrict([]byte(args[3]), &input); err != nil {
			return err
		}

		tools, err := runner.Discover(ctx)
		if err != nil {
			return err
		}
		binding, ok := tools[harness.ModelToolName(args[1], args[2])]
		if !ok {
			return fmt.Errorf("tool unavailable (missing or disabled): %s__%s", args[1], args[2])
		}

		response := runner.Call(ctx, binding, input, "direct-1")
		if err = printJSON(response); err != nil {
			return err
		}
		if !response.OK {
			return fmt.Errorf("%s: %s", response.Error.Code, response.Error.Message)
		}
		return nil
	}

	// run 子命令：API key、模型与 base URL 都必须显式匹配预期，不做静默回退。
	client, err := webapp.ModelFromEnv()
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "[budget] max-turns=%d, max-calls=%d, total-timeout=%s (includes approval wait)\n", o.maxTurns, o.maxCalls, o.timeout)

	// 总超时覆盖模型请求、工具执行与审批等待，到期后整轮 run 一起取消。
	runCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	fmt.Fprintln(os.Stderr, "Task ID:", o.taskID, "(resume with: harness resume", o.taskID+")")
	_, err = (&harness.Agent{TaskID: o.taskID, SessionID: o.session, Reserved: !o.resume, Resume: o.resume, Recover: true, Client: client, Runner: runner, MaxTurns: o.maxTurns, MaxCalls: o.maxCalls}).Run(runCtx, args[1])
	return err
}

// main 把 SIGINT/SIGTERM 转成 ctx 取消，使审批等待与子进程随之中断，并以非零码报告失败。
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		if status, ok := err.(*sandbox.SandboxExitError); ok && status.Code > 0 && status.Code < 256 {
			os.Exit(status.Code)
		}
		os.Exit(1)
	}
}
