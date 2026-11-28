package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/liveevents"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskworker"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/webapp"
)

func workerCommand(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("worker", flag.ContinueOnError)
	host, _ := os.Hostname()
	c := taskworker.Config{}
	f.StringVar(&c.ID, "id", fmt.Sprintf("%s-%d", host, os.Getpid()), "worker identifier")
	f.IntVar(&c.Slots, "slots", 2, "number of active tasks")
	f.DurationVar(&c.Lease, "lease", 30*time.Second, "task lease duration")
	f.DurationVar(&c.Poll, "poll", 250*time.Millisecond, "idle queue poll interval")
	f.DurationVar(&c.Timeout, "timeout", 5*time.Minute, "task timeout")
	f.IntVar(&c.MaxTurns, "max-turns", harness.DefaultMaxTurns, "model call budget")
	f.IntVar(&c.MaxCalls, "max-calls", harness.DefaultMaxCalls, "tool call budget")
	home := f.String("home", os.Getenv("HARNESS_HOME"), "plugin registry")
	ws := f.String("workspace", os.Getenv("HARNESS_WORKSPACE"), "task workspace")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected worker arguments")
	}
	if *ws == "" {
		var err error
		*ws, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	store, err := harness.NewStore(*ws, *home)
	if err != nil {
		return err
	}
	db, err := taskdb.Open(store.Home)
	if err != nil {
		return err
	}
	defer db.Close()
	c.Store = store
	c.Reviewer = harness.ReviewerFromEnv()
	c.Client, err = webapp.ModelFromEnv()
	if err != nil {
		return err
	}
	live, err := liveevents.Open()
	if err != nil {
		return err
	}
	defer live.Close()
	if live != nil {
		c.Events = func(l taskdb.Lease) func(harness.Event) {
			var mu sync.Mutex
			var seq int64
			warned := false
			emit := func(e harness.Event) {
				mu.Lock()
				defer mu.Unlock()
				seq++
				err := live.Append(ctx, l.TaskID, l.Epoch, seq, e)
				if err != nil && !warned {
					log.Printf("task %s live events unavailable: %v", l.TaskID, err)
					warned = true
				}
			}
			if l.Epoch > 1 {
				emit(harness.Event{Type: "worker_resumed"})
			}
			return emit
		}
	}
	return taskworker.Run(ctx, db, c)
}
