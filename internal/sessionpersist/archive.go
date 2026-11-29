// Package sessionpersist materializes the committed journal and current model context.
package sessionpersist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/archive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// A snapshot accelerates reconstruction of model input. SQL still owns the
// unfinished call batch, user decisions, execution environment and lease.
type sessionSnapshot = taskdb.SnapshotView

type Archiver struct {
	db     *taskdb.DB
	files  *sessionarchive.Files
	limits serviceconfig.SessionArchiveConfig
}

func New(db *taskdb.DB, home, prefix string, cloud archive.Store, limits serviceconfig.SessionArchiveConfig) *Archiver {
	return &Archiver{db: db, files: &sessionarchive.Files{Root: home, Prefix: prefix, Store: cloud}, limits: limits.WithDefaults()}
}

// Capture a fixed cut for a forced flush. New submissions and new compactions
// may continue during upload; they get another notification, or a sweep.
func (a *Archiver) Flush(ctx context.Context, session string, force bool) error {
	if force {
		current, err := a.db.ArchiveUpToDate(ctx, session)
		if err != nil {
			return err
		}
		if current {
			return a.publishDependencies(ctx, session)
		}
	}
	head, err := a.db.ArchiveHead(ctx, session)
	if err != nil {
		return err
	}
	var state taskstate.State
	var ord, through int64
	if force {
		state, ord, through, err = a.db.ArchiveView(ctx, session)
		if err != nil {
			return err
		}
	}
	for !force || head < through {
		if err = ctx.Err(); err != nil {
			return err
		}
		limit := min(a.limits.MaxEntries, 4096)
		if force {
			limit = int(min(int64(limit), through-head))
		}
		page, err := a.db.ArchiveEntries(ctx, session, head, limit)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		size, seal := 0, len(page) == limit
		byteLimit := min(a.limits.MaxBytes, taskstate.MaxBytes)
		for i, r := range page {
			b, err := json.Marshal(r)
			if err != nil {
				return err
			}
			lineBytes := len(b) + 1
			if lineBytes > taskstate.MaxBytes {
				return fmt.Errorf("session record %d exceeds archive object limit", r.Seq)
			}
			if i > 0 && size+lineBytes > byteLimit {
				page, seal = page[:i], true
				break
			}
			size += lineBytes
			if size >= byteLimit {
				page = page[:i+1]
				seal = true
				break
			}
		}
		// Pages come from the durable hot tail, including commits by a previous
		// machine. A damaged local staging file can be rebuilt from this page.
		if err = a.files.Append(session, page); err != nil {
			if err = a.files.ResetLocal(session, page); err != nil {
				return err
			}
		}
		if !force && !seal {
			return nil
		}
		obj, err := a.files.PutSegment(ctx, session, page)
		if err != nil {
			return err
		}
		if err = a.db.PublishSegment(ctx, session, obj); err != nil {
			return err
		}
		if err = a.files.Trim(session, obj.Last); err != nil {
			return err
		}
		head = obj.Last
	}
	if !force {
		return nil
	}
	if head < through {
		return fmt.Errorf("archive has only reached %d of %d", head, through)
	}
	if err := a.publishDependencies(ctx, session); err != nil {
		return err
	}
	return a.publishCurrent(ctx, session, state, ord, through)
}

func (a *Archiver) publishDependencies(ctx context.Context, session string) error {
	// Publish non-journal dependencies (e.g. frozen input and summary) before
	// making a snapshot that references them visible to a different machine.
	for {
		hashes, err := a.db.PendingContent(ctx, session, 128)
		if err != nil {
			return err
		}
		if len(hashes) == 0 {
			return nil
		}
		if err := a.files.ArchiveContents(ctx, hashes); err != nil {
			return err
		}
		if err := a.db.MarkContentArchived(ctx, session, hashes); err != nil {
			return err
		}
	}
}

func (a *Archiver) publishCurrent(ctx context.Context, session string, s taskstate.State, ord, through int64) error {
	prev, err := a.db.ArchiveSnapshot(ctx, session)
	if err != nil {
		return err
	}
	if prev.TaskSeq > ord || prev.TaskSeq == ord && prev.Revision >= s.Revision && prev.Object.Key != "" {
		return nil
	}
	if ord <= 0 || ord > math.MaxInt32 || s.Revision < 0 || s.Revision > math.MaxUint32 {
		return fmt.Errorf("session snapshot generation overflow")
	}
	view := sessionSnapshot{Session: session, Task: s.ID, Revision: s.Revision, Through: through, Messages: s.Messages,
		CompletedSteps: s.CompletedSteps, PriorMessages: s.PriorMessages, Context: s.Context, Memory: s.Memory, Objects: s.Objects, History: s.History}
	if s.Context != nil {
		view.Covered, view.SummaryVersion = s.Context.CoveredThroughSeq, s.Context.SessionVersion
	}
	payload, err := json.Marshal(view)
	if err != nil {
		return err
	}
	object, err := a.files.WriteSnapshot(ctx, session, (ord<<32)|s.Revision, payload)
	if err != nil {
		return err
	}
	if err := a.db.PublishSnapshot(ctx, session, taskdb.SnapshotRef{TaskID: s.ID, TaskSeq: ord, Revision: s.Revision, Through: through, Object: object}); err != nil {
		return err
	}
	if err := a.files.DeleteReplacedSnapshot(ctx, session, prev.Object, object); err != nil {
		slog.Warn("published snapshot; could not remove old object", "session", session, "key", prev.Object.Key, "error", err)
	}
	return nil
}

func LoadCheckpoint(home, prefix, id string, db *taskdb.DB, cloud archive.Store) (taskstate.State, error) {
	if cloud != nil {
		row, err := db.Task(id)
		if err != nil {
			return taskstate.State{}, err
		}
		ref, err := db.ArchiveSnapshot(context.Background(), row.SessionID)
		if err == nil && ref.TaskID == id && row.Revision >= ref.Revision && ref.Object.Key != "" {
			files := sessionarchive.Files{Root: home, Prefix: prefix, Store: cloud}
			data, e := files.ReadSnapshot(context.Background(), row.SessionID, ref.Object)
			var snap sessionSnapshot
			if e == nil && json.Unmarshal(data, &snap) == nil && snap.Task == id && snap.Session == row.SessionID && snap.Revision == ref.Revision && snap.Through == ref.Through {
				if state, e := db.RuntimeCheckpointFromPreviousMessages(id, ref.Revision, snap.Messages); e == nil {
					return state, nil
				}
			}
		}
	}
	return db.RuntimeCheckpoint(id)
}

// Wakeups are hints. SQL retains every unarchived entry even if this process
// exits before processing a hint. All worker processes may sweep that backlog.
type Loop struct {
	mu      sync.Mutex
	pending map[string]bool
	wake    chan struct{}
}

func (l *Loop) Notify(id string, force bool) {
	l.mu.Lock()
	if _, ok := l.pending[id]; ok || len(l.pending) < 1024 {
		l.pending[id] = l.pending[id] || force
	}
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *Loop) take() map[string]bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.pending
	l.pending = map[string]bool{}
	return p
}

func Start(ctx context.Context, a *Archiver, onlySession string) (*Loop, func()) {
	l := &Loop{pending: map[string]bool{}, wake: make(chan struct{}, 1)}
	ctx, cancelRun := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		interval := time.Duration(a.limits.MaxAgeSeconds) * time.Second
		t := time.NewTicker(interval)
		defer t.Stop()
		flush := func(parent context.Context, id string, force bool) {
			attempt, cancel := context.WithTimeout(parent, 60*time.Second)
			defer cancel()
			if err := a.Flush(attempt, id, force); err != nil {
				if ctx.Err() != nil {
					l.Notify(id, true)
				} else if !errors.Is(err, taskdb.ErrConflict) {
					slog.Warn("session archive pending", "session", id, "error", err)
				}
			}
		}
		scan := func(scanCtx context.Context) error {
			after := ""
			for scanCtx.Err() == nil {
				ids, e := a.db.ArchivePending(scanCtx, after, 32)
				if e != nil {
					return e
				}
				for _, id := range ids {
					flush(scanCtx, id, true)
					after = id
				}
				if len(ids) < 32 {
					return nil
				}
			}
			return scanCtx.Err()
		}
		poll := func() {
			if _, err := a.db.WithArchiveScanLock(ctx, scan); err != nil && ctx.Err() == nil {
				slog.Warn("scan pending session archives", "error", err)
			}
		}
		if onlySession == "" {
			poll()
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if onlySession == "" {
					poll()
				} else {
					flush(ctx, onlySession, true)
				}
			case <-l.wake:
				for id, force := range l.take() {
					flush(ctx, id, force)
				}
			}
		}
	}()
	return l, func() {
		cancelRun()
		<-done
		// Slot shutdown can commit its final pause after the worker's parent
		// context was cancelled. Give those accepted commits one bounded drain.
		pending := l.take()
		if onlySession != "" {
			pending[onlySession] = true
		}
		drain, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for id := range pending {
			if drain.Err() != nil {
				break
			}
			if err := a.Flush(drain, id, true); err != nil && !errors.Is(err, taskdb.ErrConflict) {
				slog.Warn("session archive pending after shutdown", "session", id, "error", err)
			}
		}
	}
}
