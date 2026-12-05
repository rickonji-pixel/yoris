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

// The key identifies the exact spilled invocation; the value is the hash of
// bytes verified in remote storage. Proofs live only for this save attempt.
type dispatchEvidence map[string]string

// prepareDispatch only uploads side-effectful call inputs that exceed
// InlineBodyLimit (> 32 KiB). Smaller call inputs live directly inside
// task_checkpoints in MySQL and are already durable across workers.
func (d *DB) prepareDispatch(ctx context.Context, s taskstate.State) (dispatchEvidence, error) {
	proofs := make(dispatchEvidence)
	if s.CurrentStep == nil {
		return proofs, nil
	}
	if f, ok := d.content.(*sessionarchive.Files); ok && f.Store == nil {
		return proofs, nil
	}
	for _, call := range s.CurrentStep.Calls {
		if call.Semantics == "no_effect" {
			continue
		}
		b, err := json.Marshal(callInput{Arguments: call.Arguments, Invocation: call.Invocation})
		if err != nil {
			return nil, err
		}
		if len(b) <= InlineBodyLimit {
			continue
		}
		ref, sha := inputObjectID(b), taskstate.Hash(b)
		var archived int
		var stored string
		err = d.QueryRowContext(ctx, "SELECT archived,body_sha FROM objects WHERE task_id=? AND object_id=?", s.ID, ref).Scan(&archived, &stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && stored != sha {
			return nil, fmt.Errorf("dispatch content hash mismatch")
		}
		if err != nil || archived != 1 {
			stored, err = d.content.PutContent(ctx, b)
			if err != nil {
				return nil, err
			}
			if stored != sha {
				return nil, fmt.Errorf("dispatch content store returned an incorrect hash")
			}
			// Network IO must precede the transaction that locks tasks: the
			// running owner still needs to renew its lease or accept cancellation.
			if err = d.content.ArchiveContents(ctx, []string{sha}); err != nil {
				return nil, err
			}
		}
		proofs[ref] = sha
	}
	return proofs, nil
}

// freezeCall keeps call arguments/invocation inline inside task_checkpoints
// when <= InlineBodyLimit (32 KiB), and spills oversized payloads to objects/.
func (d *DB) freezeCall(tx *sql.Tx, task string, call *taskstate.Call, c *compactCheckpoint, proofs dispatchEvidence) error {
	b, err := json.Marshal(callInput{Arguments: call.Arguments, Invocation: call.Invocation})
	if err != nil {
		return err
	}
	if len(b) <= InlineBodyLimit {
		return nil
	}
	ref, err := d.objectBytes(tx, task, b)
	if err != nil {
		return err
	}
	if c.CallRefs == nil {
		c.CallRefs = make(map[string]string)
	}
	c.CallRefs[call.ID] = ref
	call.Arguments = nil
	call.Invocation = nil
	if proofs == nil || call.Semantics == "no_effect" {
		return nil
	}
	if f, ok := d.content.(*sessionarchive.Files); ok && f.Store == nil {
		return nil
	}
	// This transaction only checks the exact prepublished bytes. Changed input
	// cannot inherit a proof for an earlier invocation, even within one save.
	if proofs[ref] != taskstate.Hash(b) {
		return fmt.Errorf("dispatch input was not published or changed after publication")
	}
	var archived int
	var sha string
	if err = tx.QueryRow("SELECT archived,body_sha FROM objects WHERE task_id=? AND object_id=?", task, ref).Scan(&archived, &sha); err != nil {
		return err
	}
	if sha != proofs[ref] {
		return fmt.Errorf("dispatch content reference mismatch")
	}
	if archived == 1 {
		return nil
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
