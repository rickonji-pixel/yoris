package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type callInput struct {
	Arguments  json.RawMessage  `json:"arguments,omitempty"`
	Invocation *tool.Invocation `json:"invocation,omitempty"`
}

// SQL records that the operation happened and which exact bytes were authorized.
// A write_file payload (including the frozen invocation) never enters SQL.
func (d *DB) freezeCall(tx *sql.Tx, task string, call *taskstate.Call, c *compactCheckpoint, dispatch bool) error {
	b, err := json.Marshal(callInput{Arguments: call.Arguments, Invocation: call.Invocation})
	if err != nil {
		return err
	}
	ref, err := d.objectBytes(tx, task, b)
	if err != nil {
		return err
	}
	c.CallRefs[call.ID] = ref
	call.Arguments = nil
	call.Invocation = nil
	if len(call.Recovery) > 0 {
		recovery, e := json.Marshal(call.Recovery)
		if e != nil {
			return e
		}
		c.RecoveryRefs[call.ID], err = d.objectBytes(tx, task, recovery)
		if err != nil {
			return err
		}
		call.Recovery = nil
	}
	if !dispatch || call.Semantics == "no_effect" {
		return nil
	}
	if f, ok := d.content.(*sessionarchive.Files); ok && f.Store == nil {
		return nil
	}
	// Upload only the dispatch evidence, once per immutable value. A failed
	// upload aborts the transaction and the executor never receives the call.
	var archived int
	var sha string
	if err = tx.QueryRow("SELECT archived,body_sha FROM objects WHERE task_id=? AND object_id=?", task, ref).Scan(&archived, &sha); err != nil {
		return err
	}
	if archived == 1 {
		return nil
	}
	if err = d.content.ArchiveContents(context.Background(), []string{sha}); err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE objects SET archived=1 WHERE task_id=? AND object_id=?", task, ref)
	return err
}

func (d *DB) restoreCallInputs(tx *sql.Tx, c *compactCheckpoint, recovery bool) error {
	for id, ref := range c.CallRefs {
		call := c.State.Call(id)
		if call == nil {
			return fmt.Errorf("unbound call input reference")
		}
		b, err := refBytes(d.content, tx, c.State.ID, ref)
		if err != nil {
			// Input for an undispatched proposal or a read-only call may have
			// lived only on the original machine. The takeover path can discard
			// its lost tail; this control skeleton is never sent to the executor.
			if recovery && (call.Status == "pending" || call.Semantics == "no_effect") && errors.Is(err, sessionarchive.ErrContentUnavailable) {
				continue
			}
			return err
		}
		var frozen callInput
		if err = tool.DecodeStrict(b, &frozen); err != nil {
			return err
		}
		call.Arguments, call.Invocation = frozen.Arguments, frozen.Invocation
	}
	return nil
}
