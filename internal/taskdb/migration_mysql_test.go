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
	const marker = "SELECT version FROM taskdb_schema WHERE id=1"
	checkCurrent := func() {
		t.Helper()
		checkInt(marker, mysqlSchemaVersion)
		checkInt(tables, 9)
		checkInt(tables+" AND table_name IN ('entries','model_attempts','context_views','session_snapshots','steps')", 0)
		checkInt(columns+" AND table_name='objects' AND column_name IN ('body','storage_key')", 0)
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
	// Refuse v1-v5 schemas without modifying source data.
	exec("CREATE TABLE entries(id INT PRIMARY KEY, content LONGTEXT)")
	exec("INSERT INTO entries(id,content) VALUES(1,'original')")
	for _, v := range []int{1, 2, 3, 4, 5} {
		exec("UPDATE taskdb_schema SET version=?", v)
		if err := initMySQL(raw); err == nil || !strings.Contains(err.Error(), "offline migration") {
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
	exec("INSERT INTO taskdb_schema(id,version) VALUES(1,7)")
	if err := initMySQL(raw); err == nil || !strings.Contains(err.Error(), "unsupported MySQL task schema version 7") {
		t.Fatalf("future schema accepted: %v", err)
	}
}
