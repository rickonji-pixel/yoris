package taskdb

import (
	"database/sql"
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
		checkInt(marker, mysqlSchemaVersion)
		checkInt(tables, 13)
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
	checkInt(columns+" AND (table_name='entries' AND column_name IN ('content','protocol_json') OR table_name='objects' AND column_name='body')", 0)
	exec("ALTER TABLE entries ADD content LONGTEXT")
	exec("INSERT INTO entries(session_id,context_seq,message_hash,task_id,step_no,position_no,role,byte_size,content) VALUES('old',1,REPEAT('a',64),'legacy',0,0,'user',8,'original')")
	for _, v := range []int{1, 2, 3, 4} {
		exec("UPDATE taskdb_schema SET version=?", v)
		if err := initMySQL(raw); err == nil || !strings.Contains(err.Error(), "offline externalization") {
			t.Fatalf("v%d accepted: %v", v, err)
		}
		checkInt(marker, v)
		checkInt("SELECT COUNT(*) FROM entries WHERE content='original'", 1)
	}
	exec("DELETE FROM taskdb_schema")
	if err := initMySQL(raw); err == nil || !strings.Contains(err.Error(), "legacy unversioned") {
		t.Fatal("unmarked legacy install accepted", err)
	}
	checkInt("SELECT COUNT(*) FROM entries WHERE content='original'", 1)
	exec("INSERT INTO taskdb_schema(id,version) VALUES(1,6)")
	if err := initMySQL(raw); err == nil || !strings.Contains(err.Error(), "unsupported MySQL task schema version 6") {
		t.Fatalf("future schema accepted: %v", err)
	}
}
