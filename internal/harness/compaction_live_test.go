package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/modelconfig"
)

// Opt-in: only generated fixtures and model-created files from this temporary
// directory are sent to the configured model/COS. No repository data is uploaded.
func TestLiveContextCompactionCoding(t *testing.T) {
	if os.Getenv("HARNESS_CONTEXT_LIVE") != "1" {
		t.Skip("opt-in synthetic compaction/model/COS acceptance")
	}
	cfg, err := modelconfig.Load()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	testExecutor(t, workspace, true)
	s, _ := NewStore(t.TempDir(), "")
	runner := &Runner{Store: s, Reviewer: fixtureReview, Timeout: 30 * time.Second}
	runner.builtinRegistry()
	for i := 1; i <= 3; i++ {
		os.WriteFile(filepath.Join(workspace, fmt.Sprintf("source-%d.txt", i)), []byte(fmt.Sprint(i*7)), 0600)
	}
	seen := map[int]int{}
	runner.builtins["fixture_read"] = builtinTool{Approval: ApprovalAuto, Tool: Tool{Name: "fixture_read", Description: "合成验收数据：输入n=1/2/3返回对应value和参考文件。每批含大量无关日志，用于验证自动上下文压缩。", Effect: EffectRead, InputSchema: ToolSchema(`{"type":"object","properties":{"n":{"type":"integer","minimum":1,"maximum":3}},"required":["n"],"additionalProperties":false}`)}, Execute: func(_ context.Context, in Invocation) Response {
		var args struct {
			N int `json:"n"`
		}
		decodeTaskArgs(in, &args)
		seen[args.N]++
		payload := map[string]any{"n": args.N, "value": args.N * 7, "irrelevant_log": strings.Repeat("synthetic-log-entry-ignore ", 850), "artifacts": []any{map[string]any{"location": fmt.Sprintf("workspace:source-%d.txt", args.N), "description": fmt.Sprintf("第%d批原始数值", args.N)}}}
		data, _ := json.Marshal(payload)
		return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Result: data, Source: "builtin"}
	}}
	compactions := 0
	runner.Emit = func(e Event) {
		if e.Type == "context_compacted" {
			compactions++
			t.Log(e.Message)
		}
		if e.Type == "tool_result" {
			t.Logf("tool=%s ok=%v", e.Tool, e.Response.OK)
		}
		if e.Type == "model_usage" {
			t.Log(e.Message)
		}
	}
	budget := contextmgr.Config{InputBudget: 24000, Trigger: .70, Target: .45, SummaryTokens: 2048, ToolResultBytes: 64 * 1024}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	id := fmt.Sprintf("live-context-%d", time.Now().UnixNano())
	answer, err := (&Agent{TaskID: id, Runner: runner, Client: &ModelClient{Key: cfg.Key, Model: cfg.Model, BaseURL: cfg.BaseURL}, ContextConfig: &budget, MaxTurns: 24, MaxCalls: 16}).Run(ctx, "这是合成验收任务。先依次调用builtin__fixture_read(n=1)、(n=2)、(n=3)，每批单独一步，不要重复读取，不要把无关日志写进笔记。然后在工作区创建verify.py：用Python读取source-1.txt、source-2.txt、source-3.txt，把三个整数累加，assert总和等于42，打印PASS 42。运行python3 verify.py并检查退出码。最后简短报告结果。不要修改源文件，不用其它环境、网络或安装依赖。")
	if err != nil {
		t.Fatal("live task", err)
	}
	if answer == "" || compactions < 1 {
		t.Fatal("no final answer/compaction", compactions)
	}
	for i := 1; i <= 3; i++ {
		if seen[i] != 1 {
			t.Fatal("fixture was omitted or replayed", seen)
		}
	}
	cmd := exec.Command("python3", "verify.py")
	cmd.Dir = workspace
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "PASS 42") {
		t.Fatal("independent artifact validation", string(output), err)
	}
	d, err := OpenTask(s, id, true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.State.Status != "completed" || len(d.State.Memory.Artifacts) < 4 {
		t.Fatal("task state/artifacts incomplete")
	}
	if d.Archive == nil {
		t.Fatal("live COS configuration missing")
	}
	if err = d.ArchiveNow(ctx); err != nil {
		t.Fatal("archive dependency upload", err)
	}
	for _, object := range d.State.Objects {
		os.Remove(filepath.Join(d.dir, "objects", object.ID+".json"))
	}
	os.Remove(filepath.Join(d.dir, "state.json"))
	restored, err := loadTask(s, id, d.DB, d.Archive, true)
	if err != nil {
		t.Fatal("COS state restore", err)
	}
	d.State = restored
	for _, history := range restored.History {
		if _, err = d.readObject(ctx, history.ObjectID); err != nil {
			t.Fatal("COS history restore", err)
		}
	}
	t.Logf("PASS: compactions=%d steps=%d model_requests=%d summaries=%d artifacts=%d; actual Python verification and COS state/history round-trip", compactions, restored.CompletedSteps, restored.ModelCalls, restored.Context.SummaryCalls, len(restored.Memory.Artifacts))
}
