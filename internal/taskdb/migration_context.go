package taskdb

import (
	"context"
	"database/sql"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"encoding/json"
	"fmt"
)

// Called under the single schema migration lock with old writers stopped.
// Every DDL boundary can be retried after interruption.
func hasColumn(ctx context.Context, conn *sql.Conn, table, column string) (bool, error) {
	var n int
	err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?", table, column).Scan(&n)
	return n != 0, err
}
func migrateContext(ctx context.Context, c *sql.Conn) error {
	exec := func(q string) error { _, e := c.ExecContext(ctx, q); return e }
	ok, err := hasColumn(ctx, c, "entries", "session_id")
	if err != nil {
		return err
	}
	if !ok {
		if err = exec("ALTER TABLE entries ADD session_id VARCHAR(128) NULL,ADD context_seq BIGINT NULL,ADD message_hash CHAR(64) NULL"); err != nil {
			return err
		}
	}
	var nullable string
	if err = c.QueryRowContext(ctx, "SELECT is_nullable FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='entries' AND column_name='context_seq'").Scan(&nullable); err != nil {
		return err
	}
	if nullable == "YES" {
		// Materialize positions separately so the update is legal on MySQL and
		// a reconnect can rebuild the same order from the immutable coordinates.
		for _, q := range []string{
			"DROP TEMPORARY TABLE IF EXISTS migration_entry_positions",
			`CREATE TEMPORARY TABLE migration_entry_positions AS SELECT e.task_id,e.step_no,e.position_no,t.session_id,ROW_NUMBER() OVER(PARTITION BY t.session_id ORDER BY t.session_seq,e.step_no,e.position_no) AS seq FROM entries e JOIN tasks t ON t.id=e.task_id`,
			`UPDATE entries e JOIN migration_entry_positions m USING(task_id,step_no,position_no) SET e.session_id=m.session_id,e.context_seq=m.seq`,
			"DROP TEMPORARY TABLE migration_entry_positions",
		} {
			if err = exec(q); err != nil {
				return err
			}
		}
		if err = compactLegacyEntryRows(ctx, c); err != nil {
			return err
		}
		if err = exec("ALTER TABLE entries MODIFY session_id VARCHAR(128) NOT NULL, MODIFY context_seq BIGINT NOT NULL, MODIFY message_hash CHAR(64) NOT NULL, ADD UNIQUE KEY session_context(session_id,context_seq), ADD KEY session_message(session_id,message_hash)"); err != nil {
			return err
		}
	}
	// Old per-task summaries only covered that task, so installing the last one
	// as a session-wide summary would silently discard earlier tasks' originals.
	if ok, err = hasColumn(ctx, c, "context_views", "task_id"); err != nil {
		return err
	} else if ok {
		if err = exec("RENAME TABLE context_views TO legacy_context_views"); err != nil {
			return err
		}
	}
	if err = installRuntimeSchema(ctx, c); err != nil {
		return err
	}
	if ok, err = hasColumn(ctx, c, "legacy_context_views", "task_id"); err != nil {
		return err
	} else if ok {
		raw := "CAST(JSON_OBJECT('version',version,'first_step',first_step,'last_step',last_step,'history_object',object_id,'summary',summary,'memory_view',memory_view) AS CHAR CHARACTER SET utf8mb4)"
		if err = exec("INSERT INTO objects(task_id,object_id,kind,byte_size,storage_key,body) SELECT task_id,SHA2(" + raw + ",256),'legacy_view',OCTET_LENGTH(" + raw + "),''," + raw + " FROM legacy_context_views ON DUPLICATE KEY UPDATE kind=objects.kind"); err != nil {
			return err
		}
		if err = exec("DROP TABLE legacy_context_views"); err != nil {
			return err
		}
	}
	if ok, err = hasColumn(ctx, c, "model_attempts", "request_body"); err != nil {
		return err
	} else if ok {
		if ok, err = hasColumn(ctx, c, "model_attempts", "input_refs"); err != nil {
			return err
		} else if !ok {
			if err = exec("ALTER TABLE model_attempts ADD COLUMN input_refs LONGBLOB NULL"); err != nil {
				return err
			}
		}
		for {
			tx, e := c.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			var id int64
			var session, task string
			var b []byte
			e = tx.QueryRow(`SELECT a.id,t.session_id,a.task_id,a.request_body FROM model_attempts a JOIN tasks t ON t.id=a.task_id WHERE a.input_refs IS NULL ORDER BY a.id LIMIT 1`).Scan(&id, &session, &task, &b)
			if e == sql.ErrNoRows {
				tx.Rollback()
				break
			}
			if e != nil {
				tx.Rollback()
				return e
			}
			m, e := encodeRequest(tx, session, task, b)
			if e == nil {
				_, e = tx.Exec("UPDATE model_attempts SET input_refs=? WHERE id=?", m, id)
			}
			if e != nil {
				tx.Rollback()
				return fmt.Errorf("request %d: %w", id, e)
			}
			if e = tx.Commit(); e != nil {
				return e
			}
		}
		if err = exec("ALTER TABLE model_attempts MODIFY input_refs LONGBLOB NOT NULL,DROP COLUMN request_body"); err != nil {
			return err
		}
	}
	if ok, err = hasColumn(ctx, c, "tool_calls", "task_id"); err != nil {
		return err
	} else if ok {
		rows, e := c.QueryContext(ctx, "SELECT t.session_id,u.task_id,u.step_no,u.call_json FROM tool_calls u JOIN tasks t ON t.id=u.task_id")
		if e != nil {
			return e
		}
		for rows.Next() {
			var session, task string
			var step int
			var record []byte
			if e = rows.Scan(&session, &task, &step, &record); e != nil {
				rows.Close()
				return e
			}
			diagnosticLog.Info("legacy_tool_call", "session_id", session, "task_id", task, "step_no", step, "call", json.RawMessage(record))
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if err = exec("DROP TABLE tool_calls"); err != nil {
			return err
		}
	}
	return nil
}

// Transform old Go protocol objects without MySQL's JSON key reordering or
// number normalization. Keep only one page in memory, retaining completed
// batches if a migration is restarted.
func compactLegacyEntryRows(ctx context.Context, c *sql.Conn) error {
	type old struct {
		task      string
		step, pos int
		data      []byte
		content   *string
	}
	var last old
	for {
		rows, err := c.QueryContext(ctx, "SELECT task_id,step_no,position_no,protocol_json,content FROM entries WHERE (task_id,step_no,position_no)>(?,?,?) ORDER BY task_id,step_no,position_no LIMIT 32", last.task, last.step, last.pos)
		if err != nil {
			return err
		}
		var page []old
		for rows.Next() {
			var r old
			if err = rows.Scan(&r.task, &r.step, &r.pos, &r.data, &r.content); err != nil {
				rows.Close()
				return err
			}
			page = append(page, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, r := range page {
			m, e := entryMessage(r.data, r.content)
			if e != nil {
				tx.Rollback()
				return e
			}
			full, e := json.Marshal(m)
			if e != nil {
				tx.Rollback()
				return e
			}
			m.Content = nil
			fields, e := json.Marshal(m)
			if e != nil {
				tx.Rollback()
				return e
			}
			if _, e = tx.Exec("UPDATE entries SET message_hash=?,protocol_json=? WHERE task_id=? AND step_no=? AND position_no=?", taskstate.Hash(full), fields, r.task, r.step, r.pos); e != nil {
				tx.Rollback()
				return e
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		last = page[len(page)-1]
	}
}
