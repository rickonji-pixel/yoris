// Package sessionpersist seals local active.jsonl WAL segments to COS,
// uploads discrete dependency objects, and publishes replaceable snapshots.
package sessionpersist

import (
	"context"
	"database/sql"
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

type sessionSnapshot = taskdb.SnapshotView

type Archiver struct {
	db     *taskdb.DB
	files  *sessionarchive.Files
	limits serviceconfig.SessionArchiveConfig
}

func New(db *taskdb.DB, home, prefix string, cloud archive.Store, limits serviceconfig.SessionArchiveConfig) *Archiver {
	return &Archiver{
		db:     db,
		files:  &sessionarchive.Files{Root: home, Prefix: prefix, Store: cloud},
		limits: limits.WithDefaults(),
	}
}

// Flush seals committed records from local active.jsonl into immutable COS
// segments, uploads pending discrete objects, and (on force) publishes the
// current context snapshot for the newest started task.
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
	wm, err := a.db.SessionWatermarks(ctx, session)
	if err != nil {
		return err
	}
	head := wm.ArchivedSeq
	target := wm.CommittedSeq

	var state taskstate.State
	var ord int64
	hasView := false
	if force {
		var through int64
		state, ord, through, err = a.db.ArchiveView(ctx, session)
		if errors.Is(err, sql.ErrNoRows) {
			// Session has no started (reported_revision > 0) task yet.
			hasView = false
		} else if err != nil {
			return err
		} else {
			hasView = true
			target = through
		}
	}

	for head < target {
		if err = ctx.Err(); err != nil {
			return err
		}
		active, err := a.files.ReadActive(session, target)
		if err != nil {
			return err
		}
		var pending []sessionarchive.Record
		for _, r := range active {
			if r.Seq > head && r.Seq <= target {
				pending = append(pending, r)
			}
		}
		if len(pending) == 0 || pending[0].Seq != head+1 {
			if wm2, werr := a.db.SessionWatermarks(ctx, session); werr == nil && wm2.ArchivedSeq > head {
				head = wm2.ArchivedSeq
				continue
			}
			if len(pending) == 0 {
				return fmt.Errorf("%w: local active log missing records %d..%d for session %s",
					sessionarchive.ErrContentUnavailable, head+1, target, session)
			}
			return taskdb.ErrConflict
		}

		maxEntries := min(a.limits.MaxEntries, 4096)
		if len(pending) > maxEntries {
			pending = pending[:maxEntries]
		}
		seal := len(pending) == maxEntries
		byteLimit := min(a.limits.MaxBytes, taskstate.MaxBytes)
		size := 0
		for i, r := range pending {
			b, err := json.Marshal(r)
			if err != nil {
				return err
			}
			lineBytes := len(b) + 1
			if lineBytes > taskstate.MaxBytes {
				return fmt.Errorf("session record %d exceeds archive object limit", r.Seq)
			}
			if i > 0 && size+lineBytes > byteLimit {
				pending, seal = pending[:i], true
				break
			}
			size += lineBytes
			if size >= byteLimit {
				pending = pending[:i+1]
				seal = true
				break
			}
		}
		if !force && !seal {
			return nil
		}
		obj, raw, err := a.files.PutSegment(ctx, session, pending)
		if err != nil {
			return err
		}
		if err = a.db.PublishSegment(ctx, session, obj); err != nil {
			return err
		}
		if err = a.files.CommitSealedSegment(session, obj, raw); err != nil {
			return err
		}
		head = obj.Last
	}

	if !force {
		return nil
	}
	if head < target {
		return fmt.Errorf("archive has only reached %d of %d", head, target)
	}
	if err := a.publishDependencies(ctx, session); err != nil {
		return err
	}
	if !hasView {
		return nil
	}
	return a.publishCurrent(ctx, session, state, ord, target)
}

func (a *Archiver) publishDependencies(ctx context.Context, session string) error {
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
	if s.Revision <= 0 {
		return nil
	}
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
	nextStepSeq := through + 1
	if p := s.CurrentStep; p != nil && p.Phase == "tools" && p.AssistantIndex >= 0 && p.AssistantIndex < len(s.MessageSeqs) && s.MessageSeqs[p.AssistantIndex] > 0 {
		nextStepSeq = s.MessageSeqs[p.AssistantIndex]
	}
	view := sessionSnapshot{
		Session:        session,
		Task:           s.ID,
		Revision:       s.Revision,
		Through:        through,
		NextStepSeq:    nextStepSeq,
		Messages:       s.Messages,
		MessageSeqs:    s.MessageSeqs,
		CompletedSteps: s.CompletedSteps,
		PriorMessages:  s.PriorMessages,
		Context:        s.Context,
		Memory:         s.Memory,
		Objects:        s.Objects,
		History:        s.History,
	}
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
	replaced, err := a.db.PublishSnapshot(ctx, session, taskdb.SnapshotRef{
		TaskID:   s.ID,
		TaskSeq:  ord,
		Revision: s.Revision,
		Through:  through,
		Object:   object,
	})
	if err != nil {
		return err
	}
	if err := a.files.DeleteReplacedSnapshot(ctx, session, replaced.Object, object); err != nil {
		slog.Warn("published snapshot; could not remove old object", "session", session, "key", replaced.Object.Key, "error", err)
	}
	return nil
}

func LoadCheckpoint(home, prefix, id string, db *taskdb.DB, cloud archive.Store) (taskstate.State, error) {
	if cloud != nil {
		row, err := db.TaskMetadata(id)
		if err != nil {
			return taskstate.State{}, err
		}
		ref, err := db.ArchiveSnapshot(context.Background(), row.SessionID)
		if err == nil && ref.TaskID == id && row.Revision >= ref.Revision && ref.Object.Key != "" {
			files := sessionarchive.Files{Root: home, Prefix: prefix, Store: cloud}
			data, e := files.ReadSnapshot(context.Background(), row.SessionID, ref.Object)
			var snap sessionSnapshot
			if e == nil && json.Unmarshal(data, &snap) == nil && snap.Task == id && snap.Session == row.SessionID && snap.Revision == ref.Revision && snap.Through == ref.Through {
				if state, e := db.RuntimeCheckpointFromPreviousMessages(id, ref.Revision, snap.Messages, snap.MessageSeqs); e == nil {
					return state, nil
				}
			}
		}
	}
	return db.RuntimeCheckpoint(id)
}

// Wakeups are hints. SQL retains watermarks even if this process exits before
// processing a hint. Each worker sweeps locally present pending sessions without
// blocking other hosts that own different local disks.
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
		poll := func() {
			after := ""
			for ctx.Err() == nil {
				ids, e := a.db.ArchivePending(ctx, after, 32)
				if e != nil {
					if ctx.Err() == nil {
						slog.Warn("scan pending session archives", "error", e)
					}
					return
				}
				for _, id := range ids {
					after = id
					wm, err := a.db.SessionWatermarks(ctx, id)
					if err != nil {
						continue
					}
					// Avoid pointless COS 404 storms when another host holds this session's local WAL.
					if wm.CommittedSeq > wm.ArchivedSeq && !a.files.HasActive(id) {
						continue
					}
					flush(ctx, id, true)
				}
				if len(ids) < 32 {
					return
				}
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
