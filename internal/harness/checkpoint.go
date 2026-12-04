// Runtime adapter for the selected checkpoint store and object archive.
package harness

import (
	"bytes"
	"context"
	"database/sql"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/archive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionpersist"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var taskIdentifier = taskstate.ValidID

type TaskState = taskstate.State
type TaskStore struct {
	sessionFiles    *sessionpersist.Archiver
	sessionLoop     *sessionpersist.Loop
	stopSessionLoop func()
	summaryVersion  int
	grant           *taskdb.Lease
	State           TaskState
	dir             string
	lock            *os.File
	unlockRuntime   func()
	pendingObjects  map[string]taskdb.RuntimeObject
	persistErr      error
	DB              *taskdb.DB
	owner           string
	home            string
	Archive         archive.Store
	prefix          string
	contextConfig   contextmgr.Config
}

type taskOpenMode int

const (
	createTask taskOpenMode = iota
	startReservedTask
	resumeTask
	archiveTask
)

func OpenTask(store *Store, id string, resume bool, initial ...string) (*TaskStore, error) {
	mode := createTask
	if resume {
		mode = resumeTask
	}
	return openTask(store, id, mode, initial...)
}

// OpenArchiveTask obtains the same task lock as execution without admitting a new turn.
func OpenArchiveTask(store *Store, id string) (*TaskStore, error) {
	return openTask(store, id, archiveTask)
}

func openTask(store *Store, id string, mode taskOpenMode, initial ...string) (*TaskStore, error) {
	return openClaimedTask(store, id, mode, nil, initial...)
}

func openClaimedTask(store *Store, id string, mode taskOpenMode, lease *taskdb.Lease, initial ...string) (*TaskStore, error) {
	if !taskIdentifier.MatchString(id) {
		return nil, fmt.Errorf("invalid task ID")
	}
	dir := filepath.Join(store.Home, "tasks", id)
	db, e := taskdb.Open(store.Home)
	if e != nil {
		return nil, e
	}
	t := &TaskStore{dir: dir, DB: db, home: store.Home, owner: fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())}
	ok := false
	defer func() {
		if !ok {
			t.Close()
		}
	}()
	if lease != nil {
		if !db.IsMySQL() || lease.TaskID != id {
			return nil, fmt.Errorf("invalid task lease binding")
		}
		t.grant = lease
		t.owner = lease.Owner
		e = db.CheckLease(context.Background(), *lease)
	} else if db.IsMySQL() {
		t.unlockRuntime, e = db.LockRuntime(id)
	} else {
		if e = os.MkdirAll(dir, 0700); e != nil {
			return nil, e
		}
		if t.lock, e = os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600); e == nil {
			if e = syscall.Flock(int(t.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
				return nil, fmt.Errorf("task is already running: %w", taskdb.ErrSessionBusy)
			}
		}
	}
	if e != nil {
		return nil, e
	}
	cfg, e := serviceconfig.Load()
	if e != nil {
		return nil, e
	}
	t.contextConfig, e = cfg.Context.Defaults()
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
	if db.IsMySQL() && t.Archive != nil {
		t.sessionFiles = sessionpersist.New(db, t.home, t.prefix, t.Archive, cfg.SessionArchive)
		// db.Open already configured the segment reader.
		t.sessionLoop = store.sessionArchives
	}
	if lease != nil || mode == resumeTask || mode == archiveTask {
		if lease != nil && t.sessionFiles != nil {
			t.State, e = t.sessionFiles.RecoverLeased(context.Background(), *lease)
		} else {
			t.State, e = loadTask(store, id, t.DB, t.Archive, true)
		}
		if e != nil {
			return nil, e
		}
	} else {
		if mode != startReservedTask && !t.DB.IsMySQL() {
			if _, e = os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(e) {
				return nil, fmt.Errorf("task already exists or cannot be read")
			}
		}
		row, err := t.DB.Task(id)
		if mode == startReservedTask {
			if err != nil {
				return nil, err
			}
			if len(initial) < 2 || row.SessionID != initial[0] || row.Goal != initial[1] || row.Status != "queued" || row.Revision != 0 {
				return nil, fmt.Errorf("queued task binding or status changed")
			}
		} else if err == nil {
			return nil, fmt.Errorf("task ID already registered")
		} else if err != sql.ErrNoRows {
			return nil, err
		}
		t.State = TaskState{Version: 3, ID: id, SessionID: id, Status: "queued", Denied: map[string]bool{}, Uncertain: map[string]bool{}}
		if len(initial) > 0 && initial[0] != "" {
			if !taskIdentifier.MatchString(initial[0]) {
				return nil, fmt.Errorf("invalid session ID")
			}
			t.State.SessionID = initial[0]
		}
		if len(initial) > 1 {
			t.State.Goal = initial[1]
		}
		if mode == startReservedTask && !t.DB.IsMySQL() {
			// A process may die between its first local save and SQL projection.
			statePath := filepath.Join(dir, "state.json")
			b, err := taskstate.Read(statePath)
			if err == nil {
				saved, err := taskstate.Decode(b, id)
				if err != nil {
					return nil, err
				}
				if saved.SessionID != t.State.SessionID || saved.Goal != t.State.Goal || saved.Status != "queued" || saved.CurrentStep != nil || saved.ModelCalls != 0 || saved.Calls != 0 {
					return nil, fmt.Errorf("unexpected existing checkpoint for reserved task")
				}
				t.State = saved
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	if lease != nil {
		if t.State.Revision != lease.Revision || t.State.SessionID != lease.SessionID {
			return nil, fmt.Errorf("checkpoint changed after lease claim")
		}
	} else if mode == archiveTask {
		e = t.DB.ClaimForArchive(t.State, t.owner)
	} else {
		e = t.DB.Claim(t.State, t.owner)
	}
	if e != nil {
		return nil, e
	}
	if t.sessionFiles != nil && t.sessionLoop == nil && mode != archiveTask {
		t.sessionLoop, t.stopSessionLoop = sessionpersist.Start(context.Background(), t.sessionFiles, t.State.SessionID)
	}
	if t.State.Context != nil {
		t.summaryVersion = t.State.Context.SessionVersion
	}
	ok = true
	return t, nil
}
func (t *TaskStore) Close() {
	if t.stopSessionLoop != nil {
		t.stopSessionLoop()
		t.stopSessionLoop = nil
	}
	if t.DB != nil {
		if t.grant == nil {
			t.DB.Release(t.State.ID, t.owner)
		}
		if t.unlockRuntime != nil {
			t.unlockRuntime()
			t.unlockRuntime = nil
		}
		t.DB.Close()
	}
	if t.lock != nil {
		syscall.Flock(int(t.lock.Fd()), syscall.LOCK_UN)
		t.lock.Close()
		t.lock = nil
	}
}
func (t *TaskStore) Save() error { return t.save(false) }
func (t *TaskStore) save(dispatch bool) error {
	if t.DB != nil && t.DB.IsMySQL() {
		if t.persistErr != nil {
			return t.persistErr
		}
		next := t.State
		next.Revision++
		next.Updated = time.Now().UTC()
		if e := t.DB.SaveRuntime(&next, t.owner, t.pendingObjects, dispatch); e != nil {
			if errors.Is(e, taskdb.ErrPendingSteering) || errors.Is(e, taskdb.ErrDispatchCancelled) || errors.Is(e, taskdb.ErrCompletionCancelled) {
				return e
			}
			// COMMIT may have reached MySQL before a connection error. Discard this
			// writer; a new owner reloads the committed image before doing more work.
			t.persistErr = fmt.Errorf("runtime checkpoint: %w", e)
			return t.persistErr
		}
		t.State.SteeringIDs = nil
		t.State.AppliedRecoveryID = ""
		t.State.MessageSeqs = next.MessageSeqs
		t.State.FirstSeq = next.FirstSeq
		t.State.Revision, t.State.Updated = next.Revision, next.Updated
		t.pendingObjects = nil
		if t.sessionLoop != nil {
			force := next.Status == "completed" || next.Status == "paused" || next.Status == "cancelled" || next.Status == "failed"
			if next.Context != nil && next.Context.SessionVersion != t.summaryVersion {
				t.summaryVersion = next.Context.SessionVersion
				force = true
			}
			t.sessionLoop.Notify(next.SessionID, force)
		}
		return nil
	}
	persist := func() error { return taskstate.Save(filepath.Join(t.dir, "state.json"), &t.State) }
	if t.DB == nil {
		return persist()
	}
	if e := t.DB.ProjectWithCheckpoint(&t.State, t.owner, persist, dispatch); e != nil {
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
	if t.sessionFiles != nil {
		return t.sessionFiles.Flush(ctx, t.State.SessionID, true)
	}
	if t.Archive == nil || t.DB != nil && t.DB.IsMySQL() {
		return nil
	}
	b, e := taskstate.Read(filepath.Join(t.dir, "state.json"))
	if e != nil {
		return e
	}
	// Idle cancellation can commit while no worker owns the local checkpoint.
	// Reconcile its payload under the task lock before publishing to storage.
	if t.State.Status == "cancelled" {
		var local struct{ Status string }
		if e = json.Unmarshal(b, &local); e != nil {
			return e
		}
		if local.Status != t.State.Status {
			if e = t.Save(); e != nil {
				return e
			}
			b, e = taskstate.Read(filepath.Join(t.dir, "state.json"))
			if e != nil {
				return e
			}
		}
	}
	hash := taskstate.Hash(b)
	key := archive.Key(t.prefix, t.home, t.State.ID)
	row, e := t.DB.Task(t.State.ID)
	if e != nil {
		return e
	}
	// A crash may occur after the SQLite snapshot rename but before its
	// catalog transaction commits. Publish the verified newer revision first.
	if t.State.Revision > row.Revision {
		if err := t.DB.Project(t.State, t.owner); err != nil {
			return err
		}
	}
	if row.Key != "" {
		key = row.Key
	}
	// Immutable dependencies must be present before the fixed state key can reference them.
	for _, object := range t.State.Objects {
		data, err := t.readObject(ctx, object.ID)
		if err != nil {
			return err
		}
		objectKey, err := t.objectKey(object.ID)
		if err != nil {
			return err
		}
		if err = t.Archive.Put(ctx, objectKey, data); err != nil {
			return err
		}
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
	if db.IsMySQL() {
		return loadSessionCheckpoint(s, id, db, cloud)
	}
	p := filepath.Join(s.Home, "tasks", id, "state.json")
	b, e := taskstate.Read(p)
	if os.IsNotExist(e) && cloud != nil {
		row, err := db.Task(id)
		if err != nil {
			return TaskState{}, err
		}
		// An idle cancellation invalidates the old archive for draining, but
		// its last confirmed bytes can still supply the missing local snapshot.
		cancelledBase := row.Status == "cancelled" && row.ArchiveStatus == "local" &&
			row.ArchivedRevision == row.Revision && row.Hash != ""
		if (row.Owner != "" && !install) || row.Key == "" || (row.ArchiveStatus != "archived" && row.ArchiveStatus != "uploading" && !cancelledBase) {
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
		if row.ArchiveStatus == "uploading" && install && (row.Status != "cancelled" || st.Status == "cancelled") {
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
	if e == nil && row.Status == "cancelled" && st.Status != "cancelled" {
		st.Status, st.PauseReason, st.Error = "cancelled", "", row.Error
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
	db, e := taskdb.Open(s.Home)
	if e != nil {
		return e
	}
	defer db.Close()
	var t *TaskStore
	if db.IsMySQL() {
		l, err := db.ClaimResolution(context.Background(), id)
		if err != nil {
			return err
		}
		defer db.Release(id, l.Owner)
		t, e = openClaimedTask(s, id, resumeTask, &l)
	} else {
		t, e = OpenTask(s, id, true)
	}
	if e != nil {
		return e
	}
	defer t.Close()
	if t.State.CurrentStep != nil && t.State.CurrentStep.RecoveryProbe != nil {
		return fmt.Errorf("a recovery inspection is pending; resume it before resolving the original call")
	}
	step, callID, qualified := strings.Cut(key, ":")
	if qualified {
		if t.State.CurrentStep == nil || step != strconv.Itoa(t.State.CurrentStep.Number) {
			return fmt.Errorf("resolution step does not match current pending step")
		}
	} else {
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
	if e = t.CompleteCall(callID, result); e != nil {
		return e
	}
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
	if len(t.State.MessageSeqs) > 0 || (t.DB != nil && t.DB.IsMySQL()) {
		for len(t.State.MessageSeqs) < len(t.State.Messages)-1 {
			t.State.MessageSeqs = append(t.State.MessageSeqs, 0)
		}
		t.State.MessageSeqs = append(t.State.MessageSeqs, 0)
	}
}

func (t *TaskStore) CompleteCall(id string, r Response) error {
	c := t.State.Call(id)
	if c != nil && c.Status == "done" {
		return nil
	}
	probe := t.State.CurrentStep != nil && t.State.CurrentStep.RecoveryProbe != nil && t.State.CurrentStep.RecoveryProbe.Call.ID == id
	view := r
	if !probe && t.State.Version >= 3 {
		var e error
		view, e = t.contextResult(c, r)
		if e != nil {
			return e
		}
	}
	if c != nil {
		c.Status = "done"
		c.Result = &r
		if t.DB != nil && t.DB.IsMySQL() && !bytes.Equal(view.Result, r.Result) {
			// contextResult publishes the immutable full response before Save. Keep
			// only the registered reference in the restart image and normalized entry.
			c.Result = &view
		}
	}
	if probe {
		return nil // observations belong to recovery evidence, not main-model tool replies
	}
	t.State.Calls++
	if r.OK {
		t.State.Successful++
	}
	t.appendResult(id, view)
	return nil
}
func (t *TaskStore) CheckControl() error {
	if t.grant != nil {
		if err := t.DB.CheckLease(context.Background(), *t.grant); err != nil {
			return err
		}
	}
	cancel, e := t.DB.Cancelled(t.State.ID)
	if e != nil {
		return e
	}
	if cancel {
		return fmt.Errorf("task cancelled by user")
	}
	row, e := t.DB.TaskMetadata(t.State.ID)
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
func (r *Runner) durableApprove(ctx context.Context, q ApprovalRequest, binding string) (bool, error) {
	if r.checkpoint == nil {
		return r.Approve(ctx, q), nil
	}
	d := r.checkpoint
	id := r.approvalID(q.CallID, binding)
	q.RequestID = id
	raw, err := json.Marshal(q)
	if err != nil {
		return false, err
	}
	if err := d.DB.RequestOwned(d.owner, taskdb.Control{ID: id, TaskID: d.State.ID, Kind: "approval", Step: r.StepID, Binding: binding, Payload: raw}); err != nil {
		return false, err
	}
	old, err := d.DB.ControlMetadata(id)
	if err != nil || old.Decision != "" {
		return old.Decision == "approve", err
	}
	// Publish the durable question first. A worker stopped between these
	// writes leaves a runnable task with a question, never a stranded pause.
	d.State.Status, d.State.PauseReason = "paused", "approval"
	if err := d.Save(); err != nil {
		return false, err
	}
	yes := r.Approve(ctx, q)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	decision := "reject"
	if yes {
		decision = "approve"
	}
	// The Web handler can commit first. If our conditional update loses
	// the race, use the decision that actually won in the database.
	if err := d.DB.Decide(id, d.State.ID, decision); err != nil {
		winner, readErr := d.DB.ControlMetadata(id)
		if readErr == nil && winner.Decision != "" {
			return winner.Decision == "approve", nil
		}
		return false, err
	}
	return yes, nil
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
	if db.IsMySQL() {
		db.Close()
		return nil
	}
	defer db.Close()
	return retryPendingArchives(ctx, s, db, func(ctx context.Context, t *TaskStore) error {
		return t.ArchiveNow(ctx)
	})
}

func retryPendingArchives(ctx context.Context, s *Store, db *taskdb.DB, archiveTask func(context.Context, *TaskStore) error) error {
	var firstError error
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := db.PendingArchivesAfter(after, 100)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			after = row.ID
			t, err := OpenArchiveTask(s, row.ID)
			if err == nil {
				err = archiveTask(ctx, t)
				t.Close()
			}
			if err != nil && firstError == nil && !errors.Is(err, taskdb.ErrSessionBusy) {
				firstError = fmt.Errorf("archive task %s: %w", row.ID, err)
			}
		}
		if len(rows) < 100 {
			return firstError
		}
	}
}
