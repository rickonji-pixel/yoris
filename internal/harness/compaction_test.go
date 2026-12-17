package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

func TestTaskCompactionResumeAndArchiveDependencies(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	checkCompactionResume(t, false)
}

func TestMySQLCompactionResumeAndRecords(t *testing.T) {
	requireTestMySQL(t)
	checkCompactionResume(t, true)
}

func requireTestMySQL(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set TASKDB_TEST_MYSQL_DSN to a disposable MySQL database")
	}
	t.Setenv("HARNESS_MYSQL_DSN", dsn)
	configPath := filepath.Join(t.TempDir(), "synthetic.json")
	if err := os.WriteFile(configPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_CONFIG", configPath)
}

func checkCompactionResume(t *testing.T, mysql bool) {
	taskID := fmt.Sprintf("compact-%d", time.Now().UnixNano())
	session := taskID + "-chat"
	var requests [][]byte
	s, _ := NewStore(t.TempDir(), "")
	executions, summaries := 0, 0
	interrupted := false
	cfg := contextmgr.Config{InputBudget: 10000, Trigger: .75, Target: .45, SummaryTokens: 1000, ToolResultBytes: 64 * 1024}
	newRunner := func() *Runner {
		return &Runner{Store: s, builtins: map[string]builtinTool{"produce": {Approval: ApprovalAuto, Tool: Tool{Name: "produce", Effect: EffectWrite, Description: "synthetic non-idempotent work", InputSchema: ToolSchema(`{"type":"object","properties":{"payload":{"type":"object"}},"additionalProperties":false}`)}, Execute: func(_ context.Context, in Invocation) Response {
			executions++
			data, _ := json.Marshal(map[string]any{"number": executions, "text": strings.Repeat("data-record ", 700), "artifacts": []any{map[string]any{"location": fmt.Sprintf("cos://synthetic/data-%d.csv", executions), "description": "source data"}}})
			return Response{ProtocolVersion: 1, CallID: in.CallID, OK: true, Result: data, Source: "builtin"}
		}}}}
	}
	prior := &Agent{TaskID: taskID + "-previous", SessionID: session, Runner: newRunner(), Client: &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { reviewFinal(w, "six") }))}}
	if _, err := prior.Run(context.Background(), "how many batches?"); err != nil {
		t.Fatal(err)
	}
	const firstArgs = `{ "payload": {"number": 9007199254740993, "text": "<表>\n\"一\""} }`
	client := &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct {
			Messages   []Message
			Tools      []any
			ToolChoice string `json:"tool_choice"`
		}
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		requests = append(requests, raw)
		if err = json.Unmarshal(raw, &input); err != nil {
			t.Fatal(err)
		}
		if contextmgr.IsSummaryRequest(input.Messages) {
			summaries++
			if len(input.Tools) != 0 && input.ToolChoice != "none" {
				t.Error("summary received executable tools without tool_choice=none")
			}
			reviewFinal(w, "已完成旧步骤，按目标继续；此摘要故意省略文件位置。")
			return
		}
		if (!mysql || summaries == 0) && (len(input.Messages) < 4 || *input.Messages[1].Content != "how many batches?" || *input.Messages[2].Content != "six" || *input.Messages[3].Content != "process six batches") {
			t.Fatal("prior conversation or current goal lost before/after compaction")
		}
		if mysql && summaries > 0 {
			found := false
			for _, m := range input.Messages {
				if m.Role == "user" && m.Content != nil && *m.Content == "process six batches" {
					found = true
				}
			}
			if !found {
				t.Fatal("current goal lost after session compression")
			}
		}
		if executions >= 2 && !interrupted {
			interrupted = true
			w.WriteHeader(503)
			return
		}
		if executions == 6 {
			reviewFinal(w, "done")
			return
		}
		call := ToolCall{ID: fmt.Sprintf("call%d", executions+1), Type: "function", Function: FunctionCall{Name: "builtin__produce", Arguments: "{}"}}
		if executions == 0 {
			call.Function.Arguments = firstArgs
		}
		if executions == 4 {
			last := call
			last.ID = "call6"
			reviewCalls(w, call, last)
			return
		}
		reviewCalls(w, call)
	}))}
	_, err := (&Agent{TaskID: taskID, SessionID: session, Runner: newRunner(), Client: client, MaxTurns: 30, ContextConfig: &cfg}).Run(context.Background(), "process six batches")
	if err == nil || !interrupted {
		t.Fatal("expected model interruption", err)
	}
	if mysql {
		// v5 reopens the durable volume. Cold-node recovery requires a published
		// COS archive and is covered separately by sessionpersist's takeover tests.
		s, _ = NewStore(s.Workspace, s.Home)
	}
	st, err := LoadTaskState(s, taskID)
	if err != nil || st.Context == nil || (st.Context.Compactions == 0 && st.Context.SessionVersion == 0) || st.CompletedSteps != 2 {
		t.Fatalf("before resume: steps=%d context=%+v error=%v", st.CompletedSteps, st.Context, err)
	}
	answer, err := (&Agent{TaskID: taskID, Resume: true, Runner: newRunner(), Client: client, MaxTurns: 30, ContextConfig: &cfg}).Run(context.Background(), "ignored")
	if err != nil || answer != "done" || executions != 6 {
		t.Fatal(answer, err, executions)
	}
	d, err := OpenTask(s, taskID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if (d.State.Context.Compactions < 2 && d.State.Context.SessionVersion < 2) || d.State.Context.SummaryCalls != summaries || len(d.State.Memory.Artifacts) != 6 || d.State.CompletedSteps != 6 || d.State.CurrentStep != nil {
		t.Fatalf("bad state: %+v", d.State.Context)
	}
	var frozenMemory string
	if mysql {
		frozenMemory = d.State.Context.SessionSummary
	} else {
		frozenMemory = *d.State.Messages[d.State.PrefixSize()].Content
	}
	if !strings.Contains(frozenMemory, "data-1.csv") {
		t.Fatal("file omitted from summary also lost from memory")
	}
	for _, h := range d.State.History {
		b, e := d.readObject(context.Background(), h.ObjectID)
		var block taskstate.HistoryBlock
		if e != nil || json.Unmarshal(b, &block) != nil || block.FirstStep != h.FirstStep || block.LastStep != h.LastStep {
			t.Fatal("history lost", e)
		}
		if _, e = contextmgr.Groups(block.Messages, 0); e != nil {
			t.Fatal("broken archived tool pairs", e)
		}
	}
	if mysql {
		for _, check := range []struct {
			q string
			n int
		}{
			{"SELECT COUNT(*) FROM tasks WHERE id=? AND step=6 AND phase='' AND status='completed'", 1},
			{"SELECT last_seq - first_seq + 1 FROM tasks WHERE id=?", 13},                                       // goal, six assistants, six tool replies
			{"SELECT committed_seq FROM sessions WHERE id=(SELECT session_id FROM tasks WHERE id=?)", 15},      // prior task (2) + current task (13)
			{"SELECT COUNT(*) FROM sessions WHERE id=(SELECT session_id FROM tasks WHERE id=?) AND summary_version>=2 AND summary_covered_seq>0", 1},
		} {
			var count int
			if err = d.DB.QueryRow(check.q, taskID).Scan(&count); err != nil || count != check.n {
				t.Fatal(check.q, count, check.n, err)
			}
		}
		// Original input is still complete in session log after compaction.
		var logBuf bytes.Buffer
		if err = d.DB.WriteSessionLog(context.Background(), taskdb.DefaultProjectID, d.State.SessionID, 1, 0, &logBuf); err != nil {
			t.Fatal(err)
		}
		foundFirstArgs := false
		for _, line := range bytes.Split(bytes.TrimSpace(logBuf.Bytes()), []byte("\n")) {
			var rec struct {
				Message taskstate.Message `json:"message"`
			}
			if err := json.Unmarshal(line, &rec); err != nil {
				t.Fatal(err)
			}
			for _, tc := range rec.Message.ToolCalls {
				if tc.Function.Arguments == firstArgs {
					foundFirstArgs = true
				}
			}
		}
		if !foundFirstArgs {
			t.Fatal("original model arguments missing from session log")
		}
		var checkpointBytes int
		if e := d.DB.QueryRow("SELECT OCTET_LENGTH(payload) FROM task_checkpoints WHERE task_id=?", taskID).Scan(&checkpointBytes); e != nil {
			t.Fatal(e)
		}
		var requestBytes int
		for _, request := range requests {
			requestBytes += len(request)
		}
		t.Logf("requests=%d wire=%d final_checkpoint=%d", len(requests), requestBytes, checkpointBytes)
		return
	}
	cloud := &memoryArchive{}
	d.Archive, d.prefix = cloud, "synthetic-context"
	if err = d.ArchiveNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	row, _ := d.DB.Task(d.State.ID)
	if len(cloud.data) != len(d.State.Objects)+1 {
		t.Fatal("state uploaded without all dependencies")
	}
	for _, object := range d.State.Objects {
		os.Remove(filepath.Join(d.dir, "objects", object.ID+".json"))
	}
	os.Remove(filepath.Join(d.dir, "state.json"))
	restored, err := loadTask(s, taskID, d.DB, cloud, true)
	if err != nil || restored.Revision != row.ArchivedRevision {
		t.Fatal("cloud state restore", err)
	}
	d.State = restored
	if _, err = d.readObject(context.Background(), restored.History[0].ObjectID); err != nil {
		t.Fatal("lazy history download", err)
	}
	if _, err = d.readObject(context.Background(), "../../state"); err == nil {
		t.Fatal("history tool accepted arbitrary path")
	}
}

func TestLargeResultSavedBeforeContextReplacement(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, err := OpenTask(s, "big", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.contextConfig.ToolResultBytes = 1024
	d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", Calls: []taskstate.Call{{ID: "large", Tool: "remote__data", Status: "inflight"}}}
	raw := json.RawMessage(`{"rows":"` + strings.Repeat("r", 5000) + `","artifacts":[{"location":"cos://synthetic/raw.csv","description":"raw data"}]}`)
	r := Response{ProtocolVersion: 1, CallID: "large", OK: true, Result: raw}
	if err = d.CompleteCall("large", r); err != nil {
		t.Fatal(err)
	}
	if len(d.State.Objects) != 1 || len(d.State.Memory.Artifacts) != 2 || len(*d.State.Messages[0].Content) >= len(raw) {
		t.Fatal("large output not externalized")
	}
	b, err := d.readObject(context.Background(), d.State.Objects[0].ID)
	var recovered Response
	if err != nil || json.Unmarshal(b, &recovered) != nil || string(recovered.Result) != string(raw) {
		t.Fatal("full output lost", err)
	}
	if string(d.State.Call("large").Result.Result) != string(raw) {
		t.Fatal("execution journal was summarized")
	}
	// A write failure must leave the original intent unresolved.
	d.State.CurrentStep.Calls = append(d.State.CurrentStep.Calls, taskstate.Call{ID: "fail", Tool: "remote__data", Status: "inflight"})
	d.dir = filepath.Join(d.dir, "blocked")
	os.WriteFile(d.dir, []byte("file"), 0600)
	if err = d.CompleteCall("fail", r); err == nil || d.State.Call("fail").Status != "inflight" {
		t.Fatal("lost output marked completed")
	}
}

func TestHistoricalReadPagesAreNotExternalizedAgain(t *testing.T) {
	for _, name := range []string{"history_read", "session_files", "read_file", "list", "find", "grep"} {
		t.Run(name, func(t *testing.T) {
			store := TaskStore{contextConfig: contextmgr.Config{ToolResultBytes: 1024}, dir: t.TempDir()}
			result, _ := json.Marshal(map[string]any{"text": strings.Repeat("原文", 700), "next_offset": 1400})
			page := Response{CallID: "read", OK: true, Result: result}
			view, err := store.contextResult(&taskstate.Call{Tool: "builtin__" + name}, page)
			if err != nil || !bytes.Equal(view.Result, page.Result) || len(store.State.Objects) != 0 {
				t.Fatal("lost original page or created another object", err)
			}
		})
	}
}

func TestExternalizedOutputKeepsHeadAndTailPreview(t *testing.T) {
	store := TaskStore{contextConfig: contextmgr.Config{ToolResultBytes: 12 * 1024}, dir: t.TempDir()}
	bigLog := "BUILD_START_HEADER\n" + strings.Repeat("compiling module ok\n", 1000) + "FATAL_TAIL_ERROR: assertion failed at line 42\n"
	resBytes, _ := json.Marshal(map[string]any{"exit_code": 1, "output": bigLog})
	view, err := store.contextResult(&taskstate.Call{ID: "cmd-1", Tool: "builtin__exec_command"}, Response{CallID: "cmd-1", OK: true, Result: resBytes})
	if err != nil || len(store.State.Objects) != 1 {
		t.Fatalf("expected exec_command > 12KiB to spill to objects: err=%v objs=%d", err, len(store.State.Objects))
	}
	var ref map[string]any
	if err := json.Unmarshal(view.Result, &ref); err != nil {
		t.Fatal(err)
	}
	preview, _ := ref["preview"].(string)
	if !strings.Contains(preview, "BUILD_START_HEADER") || !strings.Contains(preview, "FATAL_TAIL_ERROR: assertion failed at line 42") {
		t.Fatalf("preview missing head or tail error: %s", preview)
	}
}

func TestUsageObserverEstimateScaleDecaysAfterOutlier(t *testing.T) {
	a := &Agent{Runner: &Runner{}}
	d := &TaskStore{State: taskstate.State{ID: "ema"}}
	msgs := []Message{textMessage("user", strings.Repeat("hello world ", 100))}
	est := contextmgr.Estimate(msgs, nil, 1)

	// One outlier turn with 3x actual tokens raises EstimateScale promptly.
	a.usageObserver(d, msgs, nil)(ModelUsage{PromptTokens: est * 3})
	spiked := d.State.Context.EstimateScale
	if spiked < 2.0 {
		t.Fatalf("expected prompt upward adjustment, got %.2f", spiked)
	}
	// Several normal 1x turns smoothly decay EstimateScale back down (not permanently stuck).
	for i := 0; i < 6; i++ {
		a.usageObserver(d, msgs, nil)(ModelUsage{PromptTokens: est})
	}
	if d.State.Context.EstimateScale >= spiked*0.6 {
		t.Fatalf("expected EstimateScale to decay after normal turns: spiked=%.2f now=%.2f", spiked, d.State.Context.EstimateScale)
	}
}

func TestUsageObserverCalibratesDownwardForChinese(t *testing.T) {
	a := &Agent{Runner: &Runner{}}
	d := &TaskStore{State: taskstate.State{ID: "zh-cal"}}
	msgs := []Message{textMessage("user", strings.Repeat("中文对话上下文压缩校准测试内容。", 80))}
	rawEst := contextmgr.Estimate(msgs, nil, 1)
	// Simulate real tokenizer where Chinese averages ~1 token/char instead of 2 tokens/char.
	actualPrompt := rawEst / 2
	a.usageObserver(d, msgs, nil)(ModelUsage{PromptTokens: actualPrompt})
	scale := d.State.Context.EstimateScale
	if scale >= 0.70 || scale < 0.35 {
		t.Fatalf("expected downward calibration in [0.35, 0.70), got %.3f", scale)
	}
	calibrated := contextmgr.Estimate(msgs, nil, scale)
	if calibrated >= int(float64(rawEst)*0.70) {
		t.Fatalf("Estimate ignored downward scale %.3f: raw=%d calibrated=%d", scale, rawEst, calibrated)
	}
}

func TestKnownReceiptSurvivesArtifactRegistrationFailure(t *testing.T) {
	t.Setenv("HARNESS_MYSQL_DSN", "")
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full-registry-%t", full), func(t *testing.T) {
			store, err := NewStore(t.TempDir(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			d, err := OpenTask(store, "receipt", false)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			d.contextConfig.ToolResultBytes = 1024
			if full {
				for i := 0; i < taskstate.MaxArtifacts; i++ {
					d.State.Memory.Artifacts = append(d.State.Memory.Artifacts, taskstate.Artifact{ID: fmt.Sprintf("file-%d", i)})
				}
			}
			d.State.CurrentStep = &taskstate.Step{Number: 1, Phase: "tools", Calls: []taskstate.Call{{ID: "sent", Tool: "mail__send", Status: "inflight"}}}
			result, _ := json.Marshal(map[string]any{"outcome": "sent", "artifacts": []map[string]string{
				{"location": "bad-description", "description": strings.Repeat("x", 2100)},
				{"location": "workspace:receipt.pdf"},
			}})
			receipt := Response{CallID: "sent", OK: true, Result: result}
			if err := d.CompleteCall("sent", receipt); err != nil || d.State.Call("sent").Status != "done" {
				t.Fatal("known outcome left pending", err)
			}
			if !full && (len(d.State.Memory.Artifacts) != 2 || d.State.Memory.Artifacts[0].Location != "workspace:receipt.pdf") {
				t.Fatal("valid reference lost")
			}
			var ref struct {
				Result struct {
					ID string `json:"object_id"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(*d.State.Messages[0].Content), &ref); err != nil || ref.Result.ID == "" {
				t.Fatal("missing durable object reference", err)
			}
			raw, err := d.readObject(context.Background(), ref.Result.ID)
			want, _ := json.Marshal(receipt)
			if err != nil || !bytes.Equal(raw, want) {
				t.Fatal("complete tool receipt lost", err)
			}
		})
	}
}

func TestTaskMemoryUpdateDoesNotRewritePrefix(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, err := OpenTask(s, "memory", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.State.Messages = []Message{textMessage("system", "stable"), textMessage("user", "goal")}
	r := &Runner{Store: s, checkpoint: d}
	tool := r.taskTools()["task_memory_update"]
	v := tool.Execute(context.Background(), Invocation{CallID: "notes", Arguments: map[string]any{"notes": "latest fact", "artifacts": []any{map[string]any{"location": "cos://synthetic/raw.csv", "description": "facts"}}}})
	if !v.OK || d.State.Memory.Notes != "latest fact" || len(d.State.Messages) != 2 || *d.State.Messages[0].Content != "stable" {
		t.Fatal(v)
	}
	tool.Execute(context.Background(), Invocation{CallID: "notes", Arguments: map[string]any{"notes": "latest fact", "artifacts": []any{map[string]any{"location": "cos://synthetic/raw.csv", "description": "facts"}}}})
	if len(d.State.Memory.Artifacts) != 1 {
		t.Fatal("idempotent update duplicated reference")
	}
}

func TestCompactionFailureAndCancellationKeepDurableHistory(t *testing.T) {
	for _, mode := range []string{"model_failure", "cancel_after_summary", "history_write_failure"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := NewStore(t.TempDir(), "")
			d, err := OpenTask(s, "failure", false)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			d.contextConfig, _ = (contextmgr.Config{InputBudget: 6000, SummaryTokens: 500}).Defaults()
			d.State.Goal = "finish synthetic task"
			d.State.Messages = []Message{textMessage("system", "stable rules"), textMessage("user", d.State.Goal)}
			for i := 0; i < 3; i++ {
				d.State.Messages = append(d.State.Messages, textMessage("assistant", strings.Repeat("fact ", 1300)))
			}
			d.State.CompletedSteps = 3
			d.State.Denied["denied-call"] = true
			d.State.Memory.Notes = "unit: yuan"
			if err = d.Save(); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(d.State.Messages)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			requests := 0
			a := &Agent{Runner: &Runner{Store: s}, Client: &ModelClient{Key: "test", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests++
				if mode == "model_failure" {
					w.WriteHeader(503)
					return
				}
				reviewFinal(w, "旧步骤已完成。")
				if mode == "cancel_after_summary" {
					cancel()
				}
			}))}}
			if mode == "history_write_failure" {
				if err = os.WriteFile(filepath.Join(d.dir, "objects"), []byte("blocked"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err = a.compactContext(ctx, d, nil, 20); err == nil {
				t.Fatal("expected failure")
			}
			if err = d.Save(); err != nil {
				t.Fatal(err)
			}
			state, err := LoadTaskState(s, "failure")
			after, _ := json.Marshal(state.Messages)
			if err != nil || string(before) != string(after) || len(state.History) != 0 || state.CompletedSteps != 3 || !state.Denied["denied-call"] || state.Memory.Notes != "unit: yuan" {
				t.Fatal("failed summary damaged saved task", err)
			}
			if state.ModelCalls != requests || state.Context.SummaryCalls != requests || requests == 0 {
				t.Fatal("failed requests escaped budget", state.ModelCalls, requests)
			}
		})
	}
}

func TestCompactionArchiveFailureKeepsPreviousCloudState(t *testing.T) {
	s, _ := NewStore(t.TempDir(), "")
	d, err := OpenTask(s, "dependencies", false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cloud := &memoryArchive{}
	d.Archive = cloud
	if err = d.Save(); err != nil {
		t.Fatal(err)
	}
	if err = d.ArchiveNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	row, _ := d.DB.Task(d.State.ID)
	old := append([]byte(nil), cloud.data[row.Key]...)
	object, err := d.writeObject("tool_result", []byte(`{"source":"synthetic"}`))
	if err != nil {
		t.Fatal(err)
	}
	d.State.AddObject(object)
	if err = d.Save(); err != nil {
		t.Fatal(err)
	}
	cloud.fail = true // Dependency reached the provider, but the upload reply was lost.
	if err = d.ArchiveNow(context.Background()); err == nil {
		t.Fatal("dependency failure ignored")
	}
	next, _ := d.DB.Task(d.State.ID)
	if string(old) != string(cloud.data[row.Key]) || next.ArchivedRevision != row.ArchivedRevision || next.ArchiveStatus == "archived" {
		t.Fatal("incomplete archive advertised as current", next.ArchiveStatus)
	}
	cloud.fail = false
	if err = d.ArchiveNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(d.dir, "objects", object.ID+".json"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = d.readObject(context.Background(), object.ID); err == nil {
		t.Fatal("corrupt history accepted")
	}
}

func TestV2TaskMigrationPreservesEnvironmentChecks(t *testing.T) {
	for _, changedModel := range []bool{false, true} {
		t.Run(fmt.Sprint(changedModel), func(t *testing.T) {
			s, _ := NewStore(t.TempDir(), "")
			d, err := OpenTask(s, "legacy", false)
			if err != nil {
				t.Fatal(err)
			}
			r := &Runner{Store: s, builtins: map[string]builtinTool{}}
			plugins, err := s.List()
			if err != nil {
				t.Fatal(err)
			}
			d.State.Version = 2
			d.State.Goal = "legacy goal"
			d.State.Status = "paused"
			d.State.Messages = []Message{textMessage("system", "legacy rules"), textMessage("user", "legacy goal")}
			d.State.Signature = signature([]any{s.Workspace, r.recoveryBinding(), "old-model", "", DefaultMaxTurns, DefaultMaxCalls, []any{}, plugins})
			if err = d.Save(); err != nil {
				t.Fatal(err)
			}
			d.Close()
			requests := 0
			client := &ModelClient{Key: "test", Model: "old-model", HTTP: testHTTP(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests++
				var input struct {
					Messages []Message
					Tools    []any
				}
				json.NewDecoder(req.Body).Decode(&input)
				if len(input.Tools) != 3 || *input.Messages[0].Content != "legacy rules" {
					t.Error("migration changed history or omitted task tools")
				}
				reviewFinal(w, "done")
			}))}
			if changedModel {
				client.Model = "different-model"
			}
			_, err = (&Agent{TaskID: "legacy", Resume: true, Runner: r, Client: client}).Run(context.Background(), "ignored")
			state, readErr := LoadTaskState(s, "legacy")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if changedModel {
				if err == nil || !strings.Contains(err.Error(), "changed") || requests != 0 || state.Version != 2 {
					t.Fatal("migration bypassed environment binding", err)
				}
			} else if err != nil || requests != 1 || state.Version != 3 || state.Status != "completed" {
				t.Fatal("valid v2 task did not migrate", err, state.Version, state.Status)
			}
		})
	}
}
