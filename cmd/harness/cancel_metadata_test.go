package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

func TestMySQLCLICancelWithoutInputContent(t *testing.T) {
	dsn := os.Getenv("TASKDB_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires a disposable MySQL database")
	}
	t.Setenv("HARNESS_MYSQL_DSN", dsn)
	t.Setenv("HARNESS_TEST_CLI_PROCESS", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	config := filepath.Join(t.TempDir(), "service.json")
	if err := os.WriteFile(config, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HARNESS_CONFIG", config)
	db, err := taskdb.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := fmt.Sprintf("cli-cancel-%d", time.Now().UnixNano())
	if _, _, err := db.Submit(taskdb.DefaultProjectID, "", id, id, "not present on the access node"); err != nil {
		t.Fatal(err)
	}
	row, err := db.TaskMetadata(id)
	if err != nil {
		t.Fatal(err)
	}
	workspace, cold := t.TempDir(), t.TempDir()
	call := func(project string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHierarchyCLIProcess$", "--", "--workspace", workspace, "--home", cold, "cancel", id, "--project", project, "--session", row.SessionID).CombinedOutput()
	}
	if out, err := call("wrong-project"); err == nil {
		t.Fatalf("cancel accepted wrong project: %s", out)
	}
	if cancelled, err := db.Cancelled(id); err != nil || cancelled {
		t.Fatal(cancelled, err)
	}
	if out, err := call(row.ProjectID); err != nil {
		t.Fatalf("metadata-only cancel failed: %v %s", err, out)
	}
	if cancelled, err := db.Cancelled(id); err != nil || !cancelled {
		t.Fatal(cancelled, err)
	}
}
