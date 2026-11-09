// Runtime adapter for taskstate/taskdb/archive. Execution details do not belong in the SQL projection.
package harness

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"localharness/internal/archive"
	"localharness/internal/serviceconfig"
	"localharness/internal/taskdb"
	"localharness/internal/taskstate"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var taskIdentifier = taskstate.ValidID

type TaskState = taskstate.State
type TaskStore struct {
	State   TaskState
	dir     string
	lock    *os.File
	DB      *taskdb.DB
	owner   string
	home    string
	Archive archive.Store
	prefix  string
}

func OpenTask(store *Store, id string, resume bool, initial ...string) (*TaskStore, error) {
	if !taskIdentifier.MatchString(id) {
		return nil, fmt.Errorf("invalid task ID")
	}
	dir := filepath.Join(store.Home, "tasks", id)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	lock, e := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		lock.Close()
		return nil, fmt.Errorf("task is already running")
	}
	t := &TaskStore{dir: dir, lock: lock, home: store.Home, owner: fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())}
	ok := false
	defer func() {
		if !ok {
			t.Close()
		}
	}()
	t.DB, e = taskdb.Open(store.Home)
	if e != nil {
		return nil, e
	}
	cfg, e := serviceconfig.Load()
	if e != nil {
		return nil, e
	}
	if cfg.COS.Bucket != "" {
		t.Archive, e = archive.New(cfg.COS)
		if e != nil {
			return nil, e
		}
		t.prefix = cfg.COS.Prefix
	}
	if resume {
		t.State, e = loadTask(store, id, t.DB, t.Archive, true)
		if e != nil {
			return nil, e
		}
	} else {
		if _, e = os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(e) {
			return nil, fmt.Errorf("task already exists or cannot be read")
		}
		if _, e = t.DB.Task(id); e == nil {
			return nil, fmt.Errorf("task ID already registered")
		} else if e != sql.ErrNoRows {
			return nil, e
		}
		t.State = TaskState{Version: 2, ID: id, SessionID: id, Status: "queued", Denied: map[string]bool{}, Uncertain: map[string]bool{}}
		if len(initial) > 0 && initial[0] != "" {
			if !taskIdentifier.MatchString(initial[0]) {
				return nil, fmt.Errorf("invalid session ID")
			}
			t.State.SessionID = initial[0]
		}
		if len(initial) > 1 {
			t.State.Goal = initial[1]
		}
	}
	if e = t.DB.Claim(t.State, t.owner); e != nil {
		return nil, e
	}
	ok = true
	return t, nil
}
func (t *TaskStore) Close() {
	if t.DB != nil {
		t.DB.Release(t.State.ID, t.owner)
		t.DB.Close()
	}
	if t.lock != nil {
		syscall.Flock(int(t.lock.Fd()), syscall.LOCK_UN)
		t.lock.Close()
		t.lock = nil
	}
}
func (t *TaskStore) Save() error {
	if e := taskstate.Save(filepath.Join(t.dir, "state.json"), &t.State); e != nil {
		return e
	}
	if t.DB != nil {
		if e := t.DB.Project(t.State, t.owner); e != nil {
			return e
		}
		// Only mark user decisions consumed after the complete call result is durable.
		if t.State.CurrentStep != nil {
			for _, c := range t.State.CurrentStep.Calls {
				if c.Status == "done" {
					if e := t.DB.CompleteApprovals(t.State.ID, t.State.CurrentStep.Number, c.ID); e != nil {
						return e
					}
				}
			}
			if p := t.State.CurrentStep.RecoveryProbe; p != nil && p.Call.Status == "done" {
				if e := t.DB.CompleteApprovals(t.State.ID, t.State.CurrentStep.Number, p.Call.ID); e != nil {
					return e
				}
			}
		}
	}
	return nil
}
func (t *TaskStore) Blocked() error {
	if t.State.Blocked() {
		return fmt.Errorf("RECOVERY_REQUIRED: dispatched call has no durable outcome")
	}
	return nil
}
func signature(v any) string { b, _ := json.Marshal(v); return taskstate.Hash(b) }
func (t *TaskStore) ArchiveNow(ctx context.Context) error {
	if t.Archive == nil {
		return nil
	}
	b, e := taskstate.Read(filepath.Join(t.dir, "state.json"))
	if e != nil {
		return e
	}
	hash := taskstate.Hash(b)
	key := archive.Key(t.prefix, t.home, t.State.ID)
	row, e := t.DB.Task(t.State.ID)
	if e != nil {
		return e
	}
	if row.Key != "" {
		key = row.Key
	}
	if e = t.DB.BeginArchive(t.State.ID, t.owner, key, t.State.Revision, hash); e != nil {
		return e
	}
	if e = t.Archive.Put(ctx, key, b); e != nil {
		return e
	}
	return t.DB.FinishArchive(t.State.ID, t.State.Revision, hash)
}
func loadTask(s *Store, id string, db *taskdb.DB, cloud archive.Store, install bool) (TaskState, error) {
	p := filepath.Join(s.Home, "tasks", id, "state.json")
	b, e := taskstate.Read(p)
	if os.IsNotExist(e) && cloud != nil {
		row, err := db.Task(id)
		if err != nil {
			return TaskState{}, err
		}
		if (row.Owner != "" && !install) || row.Key == "" || (row.ArchiveStatus != "archived" && row.ArchiveStatus != "uploading") {
			return TaskState{}, fmt.Errorf("latest state unavailable; cannot resume stale cloud checkpoint")
		}
		b, e = cloud.Get(context.Background(), row.Key)
		if e != nil {
			return TaskState{}, e
		}
		hash := row.Hash
		rev := row.ArchivedRevision
		if row.ArchiveStatus == "uploading" {
			hash = row.UploadHash
			rev = row.UploadRevision
		}
		if taskstate.Hash(b) != hash {
			return TaskState{}, fmt.Errorf("archive digest does not match committed upload")
		}
		st, err := taskstate.Decode(b, id)
		if err != nil || st.Revision != rev || rev < row.Revision || st.SessionID != row.SessionID {
			return TaskState{}, fmt.Errorf("archive revision mismatch")
		}
		if row.ArchiveStatus == "uploading" && install {
			if err = db.FinishArchive(id, rev, hash); err != nil {
				return st, err
			}
		}
		if install {
			e = taskstate.AtomicWrite(p, b)
		}
	}
	if e != nil {
		return TaskState{}, e
	}
	st, e := taskstate.Decode(b, id)
	if e != nil {
		return st, e
	}
	row, e := db.Task(id)
	if e != nil && e != sql.ErrNoRows {
		return st, e
	}
	if e == nil && (st.Revision < row.Revision || st.SessionID != row.SessionID) {
		return st, fmt.Errorf("checkpoint is older than DB progress or belongs to another session")
	}
	return st, nil
}
func LoadTaskState(s *Store, id string) (TaskState, error) {
	if !taskIdentifier.MatchString(id) {
		return TaskState{}, fmt.Errorf("invalid task ID")
	}
	db, e := taskdb.Open(s.Home)
	if e != nil {
		return TaskState{}, e
	}
	defer db.Close()
	cfg, e := serviceconfig.Load()
	if e != nil {
		return TaskState{}, e
	}
	var cloud archive.Store
	if cfg.COS.Bucket != "" {
		cloud, e = archive.New(cfg.COS)
		if e != nil {
			return TaskState{}, e
		}
	}
	return loadTask(s, id, db, cloud, false)
}
func ResolveTask(s *Store, id, key string, result Response) error {
	t, e := OpenTask(s, id, true)
	if e != nil {
		return e
	}
	defer t.Close()
	if t.State.CurrentStep != nil && t.State.CurrentStep.RecoveryProbe != nil {
		return fmt.Errorf("a recovery inspection is pending; resume it before resolving the original call")
	}
	_, callID, ok := strings.Cut(key, ":")
	if !ok {
		callID = key
	}
	c := t.State.Call(callID)
	if c == nil || c.Status != "inflight" {
		return fmt.Errorf("call is not awaiting reconciliation")
	}
	if result.OK && (result.Error != nil || len(result.Result) == 0) {
		return fmt.Errorf("successful result required")
	}
	if !result.OK && (result.Error == nil || result.Error.Code == "") {
		return fmt.Errorf("verified failure requires error code")
	}
	result.CallID = callID
	result.ProtocolVersion = 1
	result.Source = "user_verified"
	result.EffectsUnknown = false
	t.CompleteCall(callID, result)
	t.State.Status = "paused"
	t.State.PauseReason = "resolved"
	t.State.Error = ""
	return t.Save()
}
func (t *TaskStore) appendResult(id string, r Response) {
	start := 0
	if t.State.CurrentStep != nil && t.State.CurrentStep.AssistantIndex >= 0 && t.State.CurrentStep.AssistantIndex < len(t.State.Messages) {
		start = t.State.CurrentStep.AssistantIndex + 1
	}
	for _, m := range t.State.Messages[start:] {
		if m.Role == "tool" && m.ToolCallID == id {
			return
		}
	}
	b, _ := json.Marshal(r)
	m := textMessage("tool", string(b))
	m.ToolCallID = id
	t.State.Messages = append(t.State.Messages, m)
}

func (t *TaskStore) CompleteCall(id string, r Response) {
	c := t.State.Call(id)
	if c != nil && c.Status == "done" {
		return
	}
	if c != nil {
		c.Status = "done"
		c.Result = &r
	}
	if t.State.CurrentStep != nil && t.State.CurrentStep.RecoveryProbe != nil && t.State.CurrentStep.RecoveryProbe.Call.ID == id {
		return // observations belong to recovery evidence, not main-model tool replies
	}
	t.State.Calls++
	if r.OK {
		t.State.Successful++
	}
	t.appendResult(id, r)
}
func (t *TaskStore) CheckControl() error {
	cancel, e := t.DB.Cancelled(t.State.ID)
	if e != nil {
		return e
	}
	if cancel {
		return fmt.Errorf("task cancelled by user")
	}
	row, e := t.DB.Task(t.State.ID)
	if e != nil {
		return e
	}
	if row.Owner != t.owner {
		return fmt.Errorf("task ownership lost")
	}
	return nil
}
func (r *Runner) recoveryBinding() any {
	if r.executor == nil {
		return nil
	}
	i := r.executor.info
	// A restart can change the port and process instance without changing the
	// execution target. Requests still carry the current instance separately.
	return []any{i.ID, i.Identity, i.Workspace, i.Backend, i.Commands}
}
func (r *Runner) approvalBinding(name string, invocation Invocation, builtin bool) string {
	if builtin {
		// Keep the frozen invocation intact for the execution journal. Only the
		// approval fingerprint excludes host-supplied transient instance metadata.
		config := make(map[string]any, len(invocation.Config))
		for key, value := range invocation.Config {
			if key != "executor_instance" {
				config[key] = value
			}
		}
		invocation.Config = config
	}
	return signature([]any{name, invocation, r.recoveryBinding()})
}
func (r *Runner) approvalID(callID, binding string) string {
	return "approval-" + signature([]any{r.checkpoint.State.ID, r.StepID, callID, binding})[:32]
}
func (r *Runner) durableApprove(ctx context.Context, q ApprovalRequest, binding string) bool {
	if r.checkpoint == nil {
		return r.Approve(ctx, q)
	}
	d := r.checkpoint
	id := r.approvalID(q.CallID, binding)
	q.RequestID = id
	raw, _ := json.Marshal(q)
	if e := d.DB.Request(taskdb.Control{ID: id, TaskID: d.State.ID, Kind: "approval", Step: r.StepID, Binding: binding, Payload: raw}); e != nil {
		return false
	}
	old, e := d.DB.Control(id)
	if e != nil {
		return false
	}
	if old.Decision != "" {
		return old.Decision == "approve"
	}
	yes := r.Approve(ctx, q)
	if ctx.Err() != nil {
		return false
	}
	decision := "reject"
	if yes {
		decision = "approve"
	}
	// Web may already have committed the decision before waking the callback.
	if old, e = d.DB.Control(id); e != nil {
		return false
	} else if old.Decision == "" {
		if e = d.DB.Decide(id, d.State.ID, decision); e != nil {
			return false
		}
	}
	old, e = d.DB.Control(id)
	return e == nil && old.Decision == "approve"
}

// RetryArchives never dispatches a tool. The same task lock serializes uploads and normal execution.
func RetryArchives(ctx context.Context, s *Store) error {
	cfg, e := serviceconfig.Load()
	if e != nil {
		return e
	}
	if cfg.COS.Bucket == "" {
		return nil
	}
	db, e := taskdb.Open(s.Home)
	if e != nil {
		return e
	}
	rows, e := db.PendingArchives()
	db.Close()
	if e != nil {
		return e
	}
	for _, row := range rows {
		if row.ArchiveStatus == "archived" || row.Status == "running" || row.Status == "queued" {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		t, e := OpenTask(s, row.ID, true)
		if e != nil {
			continue
		}
		e = t.ArchiveNow(ctx)
		t.Close()
		if e != nil {
			return e
		}
	}
	return nil
}
