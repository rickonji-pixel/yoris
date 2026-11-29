package taskdb

import (
	"context"
	"database/sql"
)

// Called under the single schema migration lock with old writers stopped.
// Every DDL boundary can be retried after interruption.
func hasColumn(ctx context.Context, conn *sql.Conn, table, column string) (bool, error) {
	var n int
	err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?", table, column).Scan(&n)
	return n != 0, err
}
