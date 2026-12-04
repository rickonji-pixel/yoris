// The SQLite schema is upgraded in place. MySQL operates on the database named in
// HARNESS_MYSQL_DSN; creating the database and choosing credentials belong to the operator.
package taskdb

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/archive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"github.com/go-sql-driver/mysql"
	"modernc.org/sqlite"
)

type DB struct {
	*sql.DB
	mysql   bool
	reader  ArchiveReader
	content ContentStore
	logs    LogStore
}

func (d *DB) IsMySQL() bool { return d.mysql }

func Open(home string) (*DB, error) {
	if dsn := os.Getenv("HARNESS_MYSQL_DSN"); dsn != "" {
		d, err := openMySQL(dsn, home)
		if err != nil {
			return nil, err
		}
		cfg, err := serviceconfig.Load()
		if err != nil {
			d.Close()
			return nil, err
		}
		cloud, err := archive.New(cfg.COS)
		if err != nil {
			d.Close()
			return nil, err
		}
		if cloud != nil {
			d.SetArchiveReader(&sessionarchive.Files{Root: home, Prefix: cfg.COS.Prefix, Store: cloud})
		}
		return d, nil
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(filepath.Join(home, "runtime.sqlite"))
	if err != nil {
		return nil, err
	}
	// SQLite expects file:///C:/... on Windows, not percent-encoded backslashes.
	path = filepath.ToSlash(path)
	if len(path) >= 2 && path[1] == ':' {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path}
	raw, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	raw.SetMaxOpenConns(1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = initSQLite(raw)
		var busy *sqlite.Error
		if !errors.As(err, &busy) || busy.Code()&255 != 5 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		raw.Close()
		return nil, err
	}
	return &DB{DB: raw}, nil
}

const sqliteSchemaVersion = 1

func initSQLite(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == sqliteSchemaVersion {
		return nil
	}
	if version > sqliteSchemaVersion {
		return fmt.Errorf("unsupported SQLite task schema version %d", version)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == sqliteSchemaVersion {
		return tx.Commit()
	}
	if version > sqliteSchemaVersion {
		return fmt.Errorf("unsupported SQLite task schema version %d", version)
	}
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS projects(id TEXT PRIMARY KEY, title TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sessions(id TEXT PRIMARY KEY,title TEXT NOT NULL,created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS tasks(id TEXT PRIMARY KEY,session_id TEXT NOT NULL,goal TEXT NOT NULL,status TEXT NOT NULL,pause_reason TEXT NOT NULL DEFAULT '',step INTEGER NOT NULL DEFAULT 0,phase TEXT NOT NULL DEFAULT '',owner TEXT NOT NULL DEFAULT '',reported_revision INTEGER NOT NULL DEFAULT 0,archive_key TEXT NOT NULL DEFAULT '',archived_revision INTEGER NOT NULL DEFAULT 0,archive_hash TEXT NOT NULL DEFAULT '',archive_status TEXT NOT NULL DEFAULT 'local',upload_revision INTEGER NOT NULL DEFAULT 0,upload_hash TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS control_requests(id TEXT PRIMARY KEY,task_id TEXT NOT NULL,kind TEXT NOT NULL,binding TEXT NOT NULL,step_no INTEGER NOT NULL DEFAULT 0,payload TEXT NOT NULL,decision TEXT NOT NULL DEFAULT '',applied INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS task_submissions(id TEXT PRIMARY KEY,project_id TEXT NOT NULL,requested_session TEXT NOT NULL,goal TEXT NOT NULL,task_id TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS control_task ON control_requests(task_id,kind,applied);
CREATE INDEX IF NOT EXISTS tasks_session ON tasks(session_id,updated_at);`)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO projects(id,title,created_at) VALUES(?,?,?) ON CONFLICT(id) DO NOTHING`, DefaultProjectID, defaultProjectTitle, now()); err != nil {
		return err
	}
	for _, field := range []struct{ table, name, typ string }{
		{"control_requests", "step_no", "INTEGER NOT NULL DEFAULT 0"},
		{"sessions", "project_id", "TEXT NOT NULL DEFAULT 'default'"},
		{"tasks", "created_at", "TEXT NOT NULL DEFAULT ''"},
		{"tasks", "session_seq", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var count int
		if err = tx.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", field.table, field.name).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err = tx.Exec("ALTER TABLE " + field.table + " ADD COLUMN " + field.name + " " + field.typ); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(`UPDATE tasks SET session_seq=rowid, created_at=updated_at WHERE session_seq=0;
CREATE INDEX IF NOT EXISTS tasks_created ON tasks(created_at,id);
CREATE UNIQUE INDEX IF NOT EXISTS task_sequence ON tasks(session_id,session_seq);
CREATE INDEX IF NOT EXISTS session_project ON sessions(project_id,created_at);
PRAGMA user_version=1;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func openMySQL(dsn, home string) (*DB, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("HARNESS_MYSQL_DSN must specify a valid MySQL connection and database")
	}
	// Optimistic guards expect matched rows, including idempotent updates.
	cfg.ClientFoundRows = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, errors.New("invalid MySQL connection settings")
	}
	raw := sql.OpenDB(connector)
	if err = initMySQL(raw); err != nil {
		raw.Close()
		return nil, err
	}
	db := &DB{DB: raw, mysql: true}
	db.SetArchiveReader(&sessionarchive.Files{Root: home})
	return db, nil
}

// MySQL v6 schema: exactly 9 tables. Conversation bodies live in local session
// WAL/segments and COS; discrete handoff objects live in objects/<sha[:2]>/<sha>.
var mysqlTables = []string{
	`CREATE TABLE IF NOT EXISTS taskdb_schema(id TINYINT PRIMARY KEY,version INT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS projects(id VARCHAR(128) PRIMARY KEY,title TEXT NOT NULL,created_at VARCHAR(32) NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sessions(
		id VARCHAR(128) PRIMARY KEY,
		project_id VARCHAR(128) NOT NULL,
		title TEXT NOT NULL,
		created_at VARCHAR(32) NOT NULL,
		committed_seq BIGINT NOT NULL DEFAULT 0,
		archived_seq BIGINT NOT NULL DEFAULT 0,
		summary_version INT NOT NULL DEFAULT 0,
		summary_covered_seq BIGINT NOT NULL DEFAULT 0,
		summary_ref CHAR(64) NOT NULL DEFAULT '',
		memory_ref CHAR(64) NOT NULL DEFAULT '',
		snapshot_task_id VARCHAR(128) NOT NULL DEFAULT '',
		snapshot_task_seq BIGINT NOT NULL DEFAULT 0,
		snapshot_revision BIGINT NOT NULL DEFAULT 0,
		snapshot_through_seq BIGINT NOT NULL DEFAULT 0,
		snapshot_key TEXT NOT NULL DEFAULT (''),
		snapshot_sha CHAR(64) NOT NULL DEFAULT '',
		snapshot_bytes BIGINT NOT NULL DEFAULT 0,
		snapshot_last BIGINT NOT NULL DEFAULT 0,
		INDEX session_project(project_id,created_at),
		FOREIGN KEY(project_id) REFERENCES projects(id)
	)`,
	`CREATE TABLE IF NOT EXISTS tasks(
		id VARCHAR(128) PRIMARY KEY,
		session_id VARCHAR(128) NOT NULL,
		session_seq BIGINT NOT NULL,
		goal VARCHAR(71) NOT NULL,
		final_answer_ref VARCHAR(71) NOT NULL DEFAULT '',
		status VARCHAR(32) NOT NULL,
		pause_reason TEXT NOT NULL DEFAULT (''),
		step BIGINT NOT NULL DEFAULT 0,
		phase VARCHAR(64) NOT NULL DEFAULT '',
		owner VARCHAR(255) NOT NULL DEFAULT '',
		lease_epoch BIGINT NOT NULL DEFAULT 0,
		lease_until DATETIME(6) NULL,
		reported_revision BIGINT NOT NULL DEFAULT 0,
		first_seq BIGINT NOT NULL DEFAULT 0,
		last_seq BIGINT NOT NULL DEFAULT 0,
		closed_step INT NOT NULL DEFAULT 0,
		gap_max_seq BIGINT NOT NULL DEFAULT 0,
		error LONGTEXT NOT NULL DEFAULT (''),
		created_at VARCHAR(32) NOT NULL,
		updated_at VARCHAR(32) NOT NULL,
		INDEX task_queue(status,lease_until,created_at,id),
		UNIQUE KEY task_sequence(session_id,session_seq),
		INDEX tasks_updated(updated_at),
		INDEX tasks_created(created_at,id),
		FOREIGN KEY(session_id) REFERENCES sessions(id)
	)`,
	`CREATE TABLE IF NOT EXISTS control_requests(
		id VARCHAR(512) PRIMARY KEY,
		task_id VARCHAR(128) NOT NULL,
		kind VARCHAR(32) NOT NULL,
		binding LONGTEXT NOT NULL,
		step_no BIGINT NOT NULL DEFAULT 0,
		payload JSON NOT NULL,
		decision VARCHAR(32) NOT NULL DEFAULT '',
		applied TINYINT NOT NULL DEFAULT 0,
		applied_seq BIGINT NOT NULL DEFAULT 0,
		created_at VARCHAR(32) NOT NULL,
		INDEX control_task(task_id,kind,applied)
	)`,
	`CREATE TABLE IF NOT EXISTS task_submissions(
		id VARCHAR(255) PRIMARY KEY,
		project_id VARCHAR(128) NOT NULL,
		requested_session VARCHAR(128) NOT NULL,
		goal CHAR(64) NOT NULL,
		task_id VARCHAR(128) NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS task_checkpoints(
		task_id VARCHAR(128) PRIMARY KEY,
		revision BIGINT NOT NULL,
		payload LONGBLOB NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS objects(
		task_id VARCHAR(128) NOT NULL,
		object_id CHAR(64) NOT NULL,
		kind VARCHAR(32) NOT NULL,
		step_no INT NOT NULL DEFAULT 0,
		byte_size BIGINT NOT NULL,
		body_sha CHAR(64) NOT NULL,
		archived TINYINT NOT NULL DEFAULT 0,
		KEY pending_body(task_id,archived,body_sha),
		PRIMARY KEY(task_id,object_id)
	)`,
	`CREATE TABLE IF NOT EXISTS session_segments(
		session_id VARCHAR(128) NOT NULL,
		first_seq BIGINT NOT NULL,
		last_seq BIGINT NOT NULL,
		object_key TEXT NOT NULL,
		sha CHAR(64) NOT NULL,
		byte_size BIGINT NOT NULL,
		PRIMARY KEY(session_id,first_seq),
		UNIQUE KEY end_seq(session_id,last_seq)
	)`,
}
