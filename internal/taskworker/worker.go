// Package taskworker consumes durable MySQL tasks. Each slot polls only while idle.
package taskworker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

type Config struct {
	ID                   string
	Slots                int
	Lease, Poll, Timeout time.Duration
	MaxTurns, MaxCalls   int
	Store                *harness.Store
	Client               *harness.ModelClient
	Reviewer             harness.ReviewFunc
	Events               func(taskdb.Lease) func(harness.Event)
}

func Run(ctx context.Context, db *taskdb.DB, c Config) error {
	if !db.IsMySQL() || c.Store == nil || c.Client == nil || c.ID == "" || c.Slots < 1 || c.Slots > 256 || c.Lease < time.Second || c.Poll <= 0 || c.Timeout <= 0 {
		return fmt.Errorf("worker requires MySQL, model, store, ID, 1–256 slots, lease >= 1s and positive poll/timeout")
	}
	store, stopArchive, err := harness.WithSessionArchiveWorker(ctx, c.Store, db)
	if err != nil {
		return err
	}
	defer stopArchive()
	c.Store = store
	var slots sync.WaitGroup
	for i := 0; i < c.Slots; i++ {
		slots.Add(1)
		go func() {
			defer slots.Done()
			for ctx.Err() == nil {
				l, err := db.ClaimNext(ctx, c.ID, c.Lease)
				if err == nil {
					execute(ctx, db, c, l)
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
					log.Printf("worker %s polling: %v", c.ID, err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(c.Poll):
				}
			}
		}()
	}
	slots.Wait()
	return nil
}

func execute(parent context.Context, db *taskdb.DB, c Config, l taskdb.Lease) {
	// Distinguish stopping a worker from the user's durable cancel request.
	base, stop := context.WithCancelCause(context.Background())
	stopped := context.AfterFunc(parent, func() { stop(harness.ErrWorkerStopped) })
	ctx, cancel := context.WithTimeout(base, c.Timeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(c.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				hb, end := context.WithTimeout(ctx, c.Lease/3)
				err := db.RenewLease(hb, l, c.Lease)
				end()
				if err != nil {
					stop(harness.ErrWorkerStopped)
					return
				}
			}
		}
	}()
	r := &harness.Runner{Store: c.Store, Reviewer: c.Reviewer, Goal: l.Goal}
	if c.Events != nil {
		r.Emit = c.Events(l)
	}
	r.Approve = func(ctx context.Context, req harness.ApprovalRequest) bool {
		t := time.NewTicker(150 * time.Millisecond)
		defer t.Stop()
		for {
			control, err := db.ControlMetadata(req.RequestID)
			if err == nil && control.TaskID == l.TaskID && control.Decision != "" {
				return control.Decision == "approve"
			}
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
			}
		}
	}
	a := harness.Agent{TaskID: l.TaskID, SessionID: l.SessionID, Lease: &l, Resume: l.Revision > 0, Reserved: l.Revision == 0, Recover: true, Client: c.Client, Runner: r, MaxTurns: c.MaxTurns, MaxCalls: c.MaxCalls}
	_, err := a.Run(ctx, l.Goal)
	r.Close()
	if err != nil && !errors.Is(context.Cause(base), harness.ErrWorkerStopped) && parent.Err() == nil {
		// If runtime already checkpointed a pause or failure, leave it intact.
		if e := db.FailLease(context.WithoutCancel(ctx), l, err.Error()); e != nil && !errors.Is(e, taskdb.ErrConflict) && !errors.Is(e, taskdb.ErrLeaseLost) {
			log.Printf("worker %s finalize %s: %v", c.ID, l.TaskID, e)
		}
	}
	cancel()
	stopped()
	stop(nil)
	<-done
	if err := db.Release(l.TaskID, l.Owner); err != nil {
		log.Printf("worker %s release %s: %v", c.ID, l.TaskID, err)
	}
}
