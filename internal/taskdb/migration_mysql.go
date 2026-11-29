// MySQL DDL commits implicitly. Keep every install/migration statement on the
// connection holding the database lock, and publish the version only at the end.
package taskdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"
)

const mysqlSchemaVersion = 5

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
	if version != 0 {
		return fmt.Errorf("MySQL v%d keeps message bodies in SQL; offline externalization required before v5; source data has not been modified", version)
	}
	// A previous installation may have left tables without a published version.
	// Refuse old shapes before running any v5 DDL.
	for _, v := range [][2]string{{"entries", "content"}, {"objects", "body"}, {"model_attempts", "request_body"}, {"tasks", "archive_status"}} {
		existing, e := hasColumn(ctx, conn, v[0], v[1])
		if e != nil {
			return e
		}
		if existing {
			return fmt.Errorf("legacy unversioned MySQL data requires offline migration")
		}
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
	if err = migrateSessionArchive(ctx, conn); err != nil {
		return fmt.Errorf("install session archive: %w", err)
	}
	_, err = conn.ExecContext(ctx, "INSERT INTO taskdb_schema(id,version) VALUES(1,?) ON DUPLICATE KEY UPDATE version=?", mysqlSchemaVersion, mysqlSchemaVersion)
	return err
}
