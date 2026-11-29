package taskdb

import (
	"context"
	"database/sql/driver"
	"errors"
	"time"
)

// WithArchiveScanLock skips a periodic sweep when another process is already
// scanning this database. Direct flushes still rely on manifest publication CAS.
func (d *DB) WithArchiveScanLock(ctx context.Context, scan func(context.Context) error) (acquired bool, err error) {
	conn, err := d.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	const key = "SHA2(CONCAT('yoris.archive.scan:',DATABASE()),256)"
	var lock int
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK("+key+",0)").Scan(&lock); err != nil {
		return false, err
	}
	if lock != 1 {
		return false, nil
	}
	defer func() {
		// The sweep may already be cancelled. Never return a connection with a
		// named lock to the pool even when the release response is lost.
		release, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var n int
		releaseErr := conn.QueryRowContext(release, "SELECT RELEASE_LOCK("+key+")").Scan(&n)
		if releaseErr != nil || n != 1 {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			if releaseErr == nil {
				releaseErr = errors.New("MySQL archive scan lock was lost")
			}
			err = errors.Join(err, releaseErr)
		}
	}()
	return true, scan(ctx)
}
