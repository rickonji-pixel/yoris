package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// LogStore manages the per-session local append-only WAL (active.jsonl).
type LogStore interface {
	AppendCommitted(session string, committedSeq int64, records []sessionarchive.Record) error
	ReadActive(session string, committedSeq int64) ([]sessionarchive.Record, error)
	ResetActive(session string, records []sessionarchive.Record) error
	HasActive(session string) bool
}

type queryExecutor interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// sessionLogReader serves sequential range reads across sealed segments (local
// cache first, then COS) and the unarchived local active.jsonl tail.
type sessionLogReader struct {
	source       ArchiveReader
	logs         LogStore
	session      string
	committedSeq int64
	archivedSeq  int64

	seeded        map[int64]taskstate.Message
	cachedSeg     sessionarchive.Object
	cachedRecords []sessionarchive.Record
	activeLoaded  bool
	activeBySeq   map[int64]sessionarchive.Record
}

func (r *sessionLogReader) seed(messages []taskstate.Message, seqs []int64) {
	if len(messages) == 0 || len(messages) != len(seqs) {
		return
	}
	r.seeded = make(map[int64]taskstate.Message, len(messages))
	for i, seq := range seqs {
		if seq > 0 {
			r.seeded[seq] = messages[i]
		}
	}
}

func (r *sessionLogReader) ensureActive() error {
	if r.activeLoaded {
		return nil
	}
	r.activeLoaded = true
	r.activeBySeq = map[int64]sessionarchive.Record{}
	if r.logs == nil {
		return nil
	}
	recs, err := r.logs.ReadActive(r.session, r.committedSeq)
	if err != nil {
		return err
	}
	for _, rec := range recs {
		r.activeBySeq[rec.Seq] = rec
	}
	return nil
}

// readRange reads exact contiguous records [start, end] from segments + active.jsonl.
// Missing records with seq > archivedSeq return sessionarchive.ErrContentUnavailable
// so RecoverLeased can distinguish lost unarchived tails from published storage faults.
func (r *sessionLogReader) readRange(ctx context.Context, q queryExecutor, start, end int64) ([]sessionarchive.Record, error) {
	if start <= 0 || end < start {
		return nil, fmt.Errorf("invalid session log range %d..%d", start, end)
	}
	if end > r.committedSeq {
		return nil, fmt.Errorf("session log sequence %d exceeds committed watermark %d", end, r.committedSeq)
	}
	out := make([]sessionarchive.Record, 0, end-start+1)

	// 1. Sealed portion: [start, min(end, archivedSeq)]
	sealedEnd := min(end, r.archivedSeq)
	if start <= sealedEnd {
		recs, err := r.readSealedRange(ctx, q, start, sealedEnd)
		if err != nil {
			return nil, err
		}
		out = append(out, recs...)
	}

	// 2. Unsealed local WAL portion: [max(start, archivedSeq+1), end]
	hotStart := max(start, r.archivedSeq+1)
	if hotStart <= end {
		if err := r.ensureActive(); err != nil {
			return nil, err
		}
		for seq := hotStart; seq <= end; seq++ {
			rec, ok := r.activeBySeq[seq]
			if !ok {
				return nil, fmt.Errorf("%w: session %s seq %d", sessionarchive.ErrContentUnavailable, r.session, seq)
			}
			out = append(out, rec)
		}
	}
	return out, nil
}

func (r *sessionLogReader) readSealedRange(ctx context.Context, q queryExecutor, start, end int64) ([]sessionarchive.Record, error) {
	// Fast path: if seeded snapshot cache covers every requested seq, avoid segment IO.
	if len(r.seeded) > 0 {
		allHit := true
		for seq := start; seq <= end; seq++ {
			if _, ok := r.seeded[seq]; !ok {
				allHit = false
				break
			}
		}
		if allHit {
			out := make([]sessionarchive.Record, 0, end-start+1)
			for seq := start; seq <= end; seq++ {
				out = append(out, sessionarchive.Record{Seq: seq, Message: r.seeded[seq]})
			}
			return out, nil
		}
	}
	if r.source == nil {
		return nil, fmt.Errorf("session %s range %d..%d requires the configured archive reader", r.session, start, end)
	}
	rows, err := q.QueryContext(ctx,
		`SELECT first_seq,last_seq,object_key,sha,byte_size FROM session_segments
		 WHERE session_id=? AND last_seq>=? AND first_seq<=? ORDER BY first_seq`,
		r.session, start, end)
	if err != nil {
		return nil, err
	}
	var segs []sessionarchive.Object
	for rows.Next() {
		var o sessionarchive.Object
		if err = rows.Scan(&o.First, &o.Last, &o.Key, &o.Hash, &o.Bytes); err != nil {
			rows.Close()
			return nil, err
		}
		segs = append(segs, o)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	out := make([]sessionarchive.Record, 0, end-start+1)
	next := start
	for _, seg := range segs {
		if seg.First > next {
			return nil, fmt.Errorf("missing archived segment covering sequence %d", next)
		}
		var recs []sessionarchive.Record
		if seg == r.cachedSeg && len(r.cachedRecords) > 0 {
			recs = r.cachedRecords
		} else {
			recs, err = r.source.ReadSegment(ctx, r.session, seg)
			if err != nil {
				return nil, fmt.Errorf("reading session %s segment %d: %w", r.session, seg.First, err)
			}
			r.cachedSeg, r.cachedRecords = seg, recs
		}
		for next <= end && next <= seg.Last {
			idx := next - seg.First
			if idx < 0 || idx >= int64(len(recs)) || recs[idx].Seq != next {
				return nil, fmt.Errorf("record %d missing from archived segment %d..%d", next, seg.First, seg.Last)
			}
			out = append(out, recs[idx])
			next++
		}
		if next > end {
			break
		}
	}
	if next <= end {
		return nil, fmt.Errorf("missing archived segment covering sequence %d", next)
	}
	return out, nil
}

// verifySnapshotMessages verifies that a snapshot's message/seq lists are
// consistent with the checkpoint's ordered reference list.
func verifySnapshotMessages(refs []messageRef, msgs []taskstate.Message, seqs []int64) error {
	if len(msgs) != len(seqs) {
		return fmt.Errorf("snapshot message/sequence count mismatch")
	}
	cursor := 0
	for _, r := range refs {
		if r.Object != "" {
			if cursor >= len(msgs) {
				return fmt.Errorf("short snapshot")
			}
			b, err := json.Marshal(msgs[cursor])
			if err != nil {
				return err
			}
			if inputObjectID(b) != r.Object {
				return fmt.Errorf("snapshot object hash mismatch")
			}
			cursor++
			continue
		}
		if r.Start <= 0 || r.End < r.Start || r.End-r.Start >= int64(len(msgs)-cursor) {
			return fmt.Errorf("invalid snapshot range")
		}
		for seq := r.Start; seq <= r.End; seq++ {
			if cursor >= len(msgs) || seqs[cursor] != seq {
				return fmt.Errorf("snapshot sequence mismatch at %d", seq)
			}
			cursor++
		}
	}
	if cursor != len(msgs) {
		return fmt.Errorf("snapshot has extra messages")
	}
	return nil
}
