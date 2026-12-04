package harness

import (
	"context"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/archive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionpersist"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
)

// WithSessionArchiveWorker keeps COS IO off the worker slots' inference and
// dispatch paths. A standalone CLI task uses the same loop and drains on exit.
func WithSessionArchiveWorker(ctx context.Context, s *Store, db *taskdb.DB) (*Store, func(), error) {
	cfg, err := serviceconfig.Load()
	if err != nil {
		return nil, nil, err
	}
	if cfg.COS.Bucket == "" {
		return s, func() {}, nil
	}
	cloud, err := archive.New(cfg.COS)
	if err != nil {
		return nil, nil, err
	}
	a := sessionpersist.New(db, s.Home, cfg.COS.Prefix, cloud, cfg.SessionArchive)
	// db.Open installs its own reader before handing the DB to any goroutine.
	store := *s
	l, stop := sessionpersist.Start(ctx, a, "")
	store.sessionArchives = l
	return &store, stop, nil
}

func loadSessionCheckpoint(s *Store, id string, db *taskdb.DB, cloud archive.Store) (TaskState, error) {
	if cloud == nil {
		return db.RuntimeCheckpoint(id)
	}
	cfg, err := serviceconfig.Load()
	if err != nil {
		return TaskState{}, err
	}
	return sessionpersist.LoadCheckpoint(s.Home, cfg.COS.Prefix, id, db, cloud)
}

// ArchiveSessionForTask publishes accepted records without claiming the task
// or changing its execution status. This is safe while another worker runs it.
func ArchiveSessionForTask(ctx context.Context, s *Store, db *taskdb.DB, id string) error {
	row, err := db.TaskMetadata(id)
	if err != nil {
		return err
	}
	cfg, err := serviceconfig.Load()
	if err != nil {
		return err
	}
	if cfg.COS.Bucket == "" {
		_, err = db.RuntimeCheckpoint(id)
		return err
	}
	cloud, err := archive.New(cfg.COS)
	if err != nil {
		return err
	}
	return sessionpersist.New(db, s.Home, cfg.COS.Prefix, cloud, cfg.SessionArchive).Flush(ctx, row.SessionID, true)
}
