package main

import (
	"bufio"
	"context"
	"encoding/json"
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

	"localharness/internal/harness"
	"localharness/internal/sandbox"
	"localharness/internal/taskdb"
	"localharness/internal/webapp"
)

// help 是 CLI 唯一的用法说明，避免文档与参数解析逻辑各说一套。
const help = `Local Plugin Agent Harness
Usage (run from the project directory):
  harness install <plugin-directory> [--trust]
  harness list
  harness show <plugin-id>
  harness config <plugin-id> <key> <json-value>
  harness enable|disable <plugin-id>
  harness tools
  harness call <plugin-id> <tool-name> <json-object>
  harness run '<natural-language goal>' [--trace <jsonl-file>]
  harness resolve <task-id> <step:call-id> <verified-result-json>
  harness resume <task-id>
  harness tasks
  harness controls <task-id>
  harness decide <task-id> <request-id> approve|reject|retry|skip
  harness cancel <task-id>
  harness archive <task-id>
  harness run '<goal>' --task-id <id>
  harness start --home <outside-workspace> [--sandbox-cpus 4] [--sandbox-memory 8g]
  harness serve [--addr 127.0.0.1:8763]
  harness executor --workspace <directory> --id <id> [--addr 127.0.0.1:8770] [--allow-commands]
  harness help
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
	taskID                                   string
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
		case "--sandbox-cpus", "--sandbox-memory", "--sandbox-image", "--task-id", "--home", "--workspace", "--trace", "--max-turns", "--max-calls", "--timeout", "--addr":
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
			case "--task-id":
				o.taskID = args[i]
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
func execute(ctx context.Context, args []string) error {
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

	if args[0] == "tasks" || args[0] == "controls" || args[0] == "decide" || args[0] == "cancel" {
		db, e := taskdb.Open(store.Home)
		if e != nil {
			return e
		}
		defer db.Close()
		switch args[0] {
		case "tasks":
			if len(args) != 1 {
				return fmt.Errorf("usage: harness tasks")
			}
			rows, e := db.Tasks()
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
			if _, e = db.Task(args[1]); e != nil {
				return e
			}
			return db.Cancel(args[1])
		}
	}
	if args[0] == "archive" {
		if len(args) != 2 {
			return fmt.Errorf("usage: harness archive <task-id>")
		}
		t, e := harness.OpenTask(store, args[1], true)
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
	if args[0] == "resume" {
		if len(args) != 2 {
			return fmt.Errorf("usage: harness resume <task-id>")
		}
		state, e := harness.LoadTaskState(store, args[1])
		if e != nil {
			return e
		}
		o.taskID = args[1]
		o.resume = true
		args = []string{"run", state.Goal}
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
	if o.taskID == "" {
		o.taskID = fmt.Sprintf("task-%d", time.Now().UnixNano())
	}
	fmt.Fprintln(os.Stderr, "Task ID:", o.taskID, "(resume with: harness resume", o.taskID+")")
	_, err = (&harness.Agent{TaskID: o.taskID, Resume: o.resume, Recover: true, Client: client, Runner: runner, MaxTurns: o.maxTurns, MaxCalls: o.maxCalls}).Run(runCtx, args[1])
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
