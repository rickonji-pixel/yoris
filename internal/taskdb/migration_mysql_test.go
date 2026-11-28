package taskdb

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Use a separate opt-in DSN: this account must be able to create a sibling
// disposable database. No tables in the database named by the DSN are changed.
func TestMySQLSchemaMigration(t *testing.T) {
	dsn := os.Getenv("TASKDB_MIGRATION_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set TASKDB_MIGRATION_TEST_MYSQL_DSN for isolated MySQL 8.4 migration tests")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("qa_taskdb_migrate_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	}()
	cfg.DBName = name
	raw, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	db := &DB{DB: raw, mysql: true}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	checkInt := func(query string, want int) {
		t.Helper()
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: got %d, want %d, err=%v", query, n, want, err)
		}
	}
	const schema = " WHERE table_schema=DATABASE()"
	const tables = "SELECT COUNT(*) FROM information_schema.tables" + schema
	const columns = "SELECT COUNT(*) FROM information_schema.columns" + schema
	const legacyColumns = columns + ` AND ((table_name='tasks' AND column_name IN ('archive_key','archived_revision','archive_hash','archive_status','upload_revision','upload_hash')) OR (table_name='tool_calls' AND column_name='arguments_json'))`
	const marker = "SELECT version FROM taskdb_schema WHERE id=1"
	checkCurrent := func() {
		t.Helper()
		checkInt(marker, 3)
		checkInt(tables, 11)
		checkInt(tables+" AND table_name='steps'", 0)
		checkInt(legacyColumns, 0)
	}
	openTogether := func() {
		t.Helper()
		result := make(chan error, 2)
		for i := 0; i < cap(result); i++ {
			go func() { result <- initMySQL(raw) }()
		}
		first, second := <-result, <-result
		if first != nil || second != nil {
			t.Fatalf("concurrent migration: %v, %v", first, second)
		}
	}

	openTogether()
	checkCurrent()
	exec("UPDATE taskdb_schema SET version=1")
	exec(`ALTER TABLE tasks ADD archive_key TEXT NOT NULL DEFAULT (''), ADD archived_revision BIGINT NOT NULL DEFAULT 0,
		ADD archive_hash VARCHAR(128) NOT NULL DEFAULT '', ADD archive_status VARCHAR(32) NOT NULL DEFAULT 'local',
		ADD upload_revision BIGINT NOT NULL DEFAULT 0, ADD upload_hash VARCHAR(128) NOT NULL DEFAULT ''`)
	exec(`CREATE TABLE steps(task_id VARCHAR(128) NOT NULL,step_no INT NOT NULL,phase VARCHAR(16) NOT NULL,PRIMARY KEY(task_id,step_no))`)
	exec(`CREATE TABLE tool_calls(task_id VARCHAR(128), step_no INT,call_key CHAR(64),provider_call_id TEXT,tool_name TEXT,status VARCHAR(16),arguments_json LONGBLOB,call_json LONGBLOB)`)
	if _, _, err := db.Submit(DefaultProjectID, "", "old-task", "req", "旧任务"); err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO steps VALUES('old-task',1,'tools')")
	original := json.RawMessage(`{ "nested": [9007199254740993, "<标签>", "\u4e2d\n\""] }`)
	call, err := json.Marshal(map[string]any{"arguments": original, "call_id": "c", "status": "done"})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO tool_calls(task_id,step_no,call_key,provider_call_id,tool_name,status,arguments_json,call_json)
		VALUES('old-task',1,'key','c','tool','done',?,?)`, strings.Replace(string(original), "9007199254740993", "9007199254740992", 1), call)
	if err := initMySQL(raw); err == nil || !strings.Contains(err.Error(), "arguments_json differs") {
		t.Fatalf("expected conflicting arguments to stop migration, got %v", err)
	}
	checkInt(marker, 1)
	checkInt(legacyColumns, 7)
	checkInt("SELECT COUNT(*) FROM steps", 1)
	exec("UPDATE tool_calls SET arguments_json=?", []byte(original))

	openTogether()
	checkCurrent()
	checkInt(tables+" AND table_name='tool_calls'", 0)
	s, err := db.RuntimeCheckpoint("old-task")
	if err != nil || s.Goal != "旧任务" {
		t.Fatalf("lost checkpoint: goal=%q err=%v", s.Goal, err)
	}
	id, _, err := db.Submit(DefaultProjectID, "", "new-task", "req", "旧任务")
	if err != nil || id != "old-task" {
		t.Fatalf("lost submission: id=%q err=%v", id, err)
	}

	// A v1 upgrade can lose its connection between its ALTERs and the marker.
	exec("UPDATE taskdb_schema SET version=1")
	exec("ALTER TABLE tasks ADD archive_status VARCHAR(32) NOT NULL DEFAULT 'local'")
	if err := initMySQL(raw); err != nil {
		t.Fatal(err)
	}
	checkCurrent()

	// A legacy first install may stop after creating some v1 tables, before
	// creating the remaining runtime tables or inserting its version marker.
	exec("DELETE FROM taskdb_schema")
	exec("ALTER TABLE tasks ADD archive_status VARCHAR(32) NOT NULL DEFAULT 'local'")
	exec("DROP TABLE context_views")
	if err := initMySQL(raw); err != nil {
		t.Fatal(err)
	}
	checkCurrent()
	// Reproduce the real v2 shapes, including data written before message sequence numbers.
	exec("UPDATE taskdb_schema SET version=2")
	exec("ALTER TABLE entries DROP INDEX session_context,DROP INDEX session_message,DROP COLUMN session_id,DROP COLUMN context_seq,DROP COLUMN message_hash")
	exec("DROP TABLE context_views")
	exec("CREATE TABLE context_views(task_id VARCHAR(128),version INT,first_step INT,last_step INT,object_id CHAR(64), summary LONGTEXT,memory_view LONGTEXT,PRIMARY KEY(task_id,version))")
	exec("INSERT INTO context_views VALUES('old-task',1,1,1,'old-history-archive','earlier summary','earlier refs')")
	exec("ALTER TABLE model_attempts CHANGE input_refs request_body LONGBLOB NOT NULL")
	body := []byte(`{"messages":[{"role":"user","content":"旧任务"}],"model":"test","tools":[]}`)
	exec("INSERT INTO model_attempts(task_id,step_no,purpose,revision,request_body,created_at) VALUES('old-task',1,'main',0,?,?)", body, now())
	openTogether()
	checkCurrent()
	checkInt("SELECT COUNT(*) FROM objects WHERE task_id='old-task' AND kind='legacy_view'", 1)
	checkInt("SELECT COUNT(*) FROM context_views", 0)
	checkInt("SELECT COUNT(*) FROM entries WHERE task_id='old-task' AND context_seq=1 AND session_id<>''", 1)
	var aid int64
	if err = db.QueryRow("SELECT id FROM model_attempts WHERE task_id='old-task'").Scan(&aid); err != nil {
		t.Fatal(err)
	}
	replayed, err := db.AttemptBody(aid)
	if err != nil || string(replayed) != string(body) {
		t.Fatal("migration lost model input", string(replayed), err)
	}
	exec("UPDATE taskdb_schema SET version=4")
	if err := initMySQL(raw); err == nil || !strings.Contains(err.Error(), "unsupported MySQL task schema version 4") {
		t.Fatalf("future schema accepted: %v", err)
	}
	checkInt(marker, 4)
}
