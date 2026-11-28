// MySQL DDL commits implicitly. Keep every install/migration statement on the
// connection holding the database lock, and publish the version only at the end.
package taskdb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
)

const mysqlSchemaVersion = 3

func mysqlVersion(ctx context.Context, conn *sql.Conn) (int, error) {
	var version int
	err := conn.QueryRowContext(ctx, "SELECT version FROM taskdb_schema WHERE id=1").Scan(&version)
	var missing *mysql.MySQLError
	if errors.Is(err, sql.ErrNoRows) || errors.As(err, &missing) && missing.Number == 1146 {
		return 0, nil // fresh database or interrupted first install
	}
	if err != nil {
		return 0, err
	}
	if version < 1 || version > mysqlSchemaVersion {
		return 0, fmt.Errorf("unsupported MySQL task schema version %d", version)
	}
	return version, nil
}

func initMySQL(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if version, err := mysqlVersion(ctx, conn); err != nil || version == mysqlSchemaVersion {
		return err
	}
	const lockName = "SHA2(CONCAT('harness.taskdb:',DATABASE()),256)"
	var locked int
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK("+lockName+",30)").Scan(&locked); err != nil {
		return err
	}
	if locked != 1 {
		return errors.New("timed out waiting for MySQL task schema installation")
	}
	defer conn.ExecContext(ctx, "SELECT RELEASE_LOCK("+lockName+")")
	version, err := mysqlVersion(ctx, conn)
	if err != nil || version == mysqlSchemaVersion {
		return err
	}
	if version == 0 {
		for _, stmt := range mysqlTables {
			if _, err = conn.ExecContext(ctx, stmt+" ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"); err != nil {
				return err
			}
		}
		if _, err = conn.ExecContext(ctx, "INSERT INTO projects(id,title,created_at) VALUES(?,?,?) ON DUPLICATE KEY UPDATE id=id", DefaultProjectID, defaultProjectTitle, now()); err != nil {
			return err
		}
		if err = installRuntimeSchema(ctx, conn); err != nil {
			return err
		}
	}
	// A v1 installer may have created old tables without publishing its marker.
	if err = migrateMySQLToV2(ctx, conn); err != nil {
		return fmt.Errorf("migrating MySQL task schema to v2: %w", err)
	}
	if err = migrateWorkerQueue(ctx, conn); err != nil {
		return fmt.Errorf("migrating worker queue: %w", err)
	}
	if err = migrateContext(ctx, conn); err != nil {
		return fmt.Errorf("migrating context: %w", err)
	}
	_, err = conn.ExecContext(ctx, "INSERT INTO taskdb_schema(id,version) VALUES(1,?) ON DUPLICATE KEY UPDATE version=?", mysqlSchemaVersion, mysqlSchemaVersion)
	return err
}

func migrateMySQLToV2(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT TABLE_NAME, COLUMN_NAME FROM information_schema.columns
		WHERE TABLE_SCHEMA=DATABASE() AND (
		 (TABLE_NAME='tasks' AND COLUMN_NAME IN ('archive_key','archived_revision','archive_hash','archive_status','upload_revision','upload_hash'))
		 OR (TABLE_NAME='tool_calls' AND COLUMN_NAME='arguments_json')
		 OR (TABLE_NAME='steps' AND COLUMN_NAME='step_no'))`)
	if err != nil {
		return err
	}
	var taskColumns []string
	var arguments, steps bool
	defer rows.Close()
	for rows.Next() {
		var table, column string
		if err = rows.Scan(&table, &column); err != nil {
			return err
		}
		switch table {
		case "tasks":
			taskColumns = append(taskColumns, "DROP COLUMN "+column)
		case "tool_calls":
			arguments = true
		case "steps":
			steps = true
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if arguments {
		if err = checkLegacyArguments(ctx, conn); err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "ALTER TABLE tool_calls DROP COLUMN arguments_json"); err != nil {
			return err
		}
	}
	if len(taskColumns) > 0 {
		if _, err = conn.ExecContext(ctx, "ALTER TABLE tasks "+strings.Join(taskColumns, ", ")); err != nil {
			return err
		}
	}
	if steps {
		_, err = conn.ExecContext(ctx, "DROP TABLE steps")
	}
	return err
}

// v1 encoded the entire call with json.Marshal and stored the original argument
// bytes separately. Apply that same encoding to compare without floating-point
// conversion, preserving numbers, key order and duplicate keys.
func checkLegacyArguments(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "SELECT task_id,step_no,call_key,arguments_json,call_json FROM tool_calls")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var task, key string
		var step int
		var original, raw []byte
		if err = rows.Scan(&task, &step, &key, &original, &raw); err != nil {
			return err
		}
		var call struct {
			Arguments json.RawMessage `json:"arguments"`
		}
		if err = json.Unmarshal(raw, &call); err != nil || call.Arguments == nil {
			return fmt.Errorf("tool call %s/%d/%s: call_json lacks valid arguments", task, step, key)
		}
		encoded, err := json.Marshal(json.RawMessage(original))
		stored, encodeErr := json.Marshal(call.Arguments)
		if err != nil || encodeErr != nil || !bytes.Equal(encoded, stored) {
			return fmt.Errorf("tool call %s/%d/%s: arguments_json differs from call_json.arguments", task, step, key)
		}
	}
	return rows.Err()
}
