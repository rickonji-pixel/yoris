package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

// Run the CLI's real main, including its exit code and stdout/stderr contract.
func TestHierarchyCLIProcess(t *testing.T) {
	if os.Getenv("HARNESS_TEST_CLI_PROCESS") != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 {
		t.Fatal("missing test subprocess separator")
	}
	os.Args = append([]string{"harness"}, os.Args[i+1:]...)
	main()
	os.Exit(0)
}

func TestHierarchyCLI(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	t.Run("SQLite", func(t *testing.T) { t.Setenv("HARNESS_MYSQL_DSN", ""); checkHierarchyCLI(t) })
	if dsn != "" {
		t.Run("MySQL", func(t *testing.T) { t.Setenv("HARNESS_MYSQL_DSN", dsn); checkHierarchyCLI(t) })
	}
}

func checkHierarchyCLI(t *testing.T) {
	workspace, home := t.TempDir(), t.TempDir()
	config := filepath.Join(home, "test-config.json")
	if err := os.WriteFile(config, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_CONFIG", config)
	t.Setenv("HARNESS_EXECUTOR_URL", "")
	t.Setenv("HARNESS_TEST_CLI_PROCESS", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"CLI_TEST_ANSWER"}}]}`)
	}))
	defer model.Close()
	t.Setenv("HARNESS_MODEL_API_KEY", "fixture-only")
	t.Setenv("HARNESS_MODEL_BASE_URL", model.URL)
	t.Setenv("HARNESS_MODEL", "fixture-model")
	call := func(success bool, parts ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		args := append([]string{"-test.run=^TestHierarchyCLIProcess$", "--", "--workspace", workspace, "--home", home}, parts...)
		cmd := exec.CommandContext(ctx, os.Args[0], args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if (err == nil) != success {
			t.Fatalf("harness %v: %v stdout=%s stderr=%s", parts, err, out, stderr.String())
		}
		return out
	}
	var p taskdb.Project
	if err := json.Unmarshal(call(true, "project-create", "项目"), &p); err != nil || p.ID == "" {
		t.Fatal(p, err)
	}
	var s taskdb.Session
	if err := json.Unmarshal(call(true, "session-create", "会话", "--project", p.ID), &s); err != nil || s.ID == "" || s.ProjectID != p.ID {
		t.Fatal(s, err)
	}
	key := strings.ToLower(rand.Text())
	task := "cli-" + key
	trace := filepath.Join(home, "run.trace")
	run := []string{"run", "第一轮", "--task-id", task, "--session", s.ID, "--request-id", key, "--trace", trace}
	if !bytes.Contains(call(true, run...), []byte("CLI_TEST_ANSWER")) {
		t.Fatal("missing run answer")
	}
	// A committed replay requires neither another model configuration nor a new trace file.
	t.Setenv("HARNESS_MODEL_BASE_URL", "invalid://fixture")
	var replay struct {
		TaskID string `json:"task_id"`
		Replay bool   `json:"replay"`
	}
	if err := json.Unmarshal(call(true, run...), &replay); err != nil || !replay.Replay || replay.TaskID != task {
		t.Fatal(replay, err)
	}
	t.Setenv("HARNESS_MODEL_BASE_URL", model.URL)
	call(false, "run", "不同请求", "--session", s.ID, "--request-id", key)
	call(false, "run", "错误项目", "--session", s.ID, "--project", taskdb.DefaultProjectID)
	db, err := taskdb.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queued := task + "-queued"
	if _, _, err = db.Submit(p.ID, s.ID, queued, "", "待恢复任务"); err != nil {
		t.Fatal(err)
	}
	call(false, "cancel", queued, "--project", taskdb.DefaultProjectID)
	call(false, "resume", queued, "--project", taskdb.DefaultProjectID)
	if row, err := db.Task(queued); err != nil || row.Status != "queued" || row.Revision != 0 {
		t.Fatal(row, err)
	}
	if !bytes.Contains(call(true, "resume", queued, "--session", s.ID), []byte("CLI_TEST_ANSWER")) {
		t.Fatal("missing resumed answer")
	}
	var tasks []taskdb.Task
	if err = json.Unmarshal(call(true, "tasks", "--session", s.ID), &tasks); err != nil || len(tasks) != 2 || tasks[1].ID != queued || tasks[1].Status != "completed" {
		t.Fatal(tasks, err)
	}
	if db.IsMySQL() {
		if tasks[1].SQLiteArchive != nil {
			t.Fatal("MySQL tasks command exposed SQLite archive fields")
		}
		call(true, "archive", queued, "--session", s.ID)
		call(false, "archive", task+"-missing")
	} else if tasks[1].SQLiteArchive == nil || tasks[1].ArchiveStatus != "local" {
		t.Fatal("SQLite tasks command lost archive status")
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d model requests for two distinct tasks", n)
	}
}
