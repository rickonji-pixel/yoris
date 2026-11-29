package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// Entries keep their immutable coordinates after eviction. Join the immutable
// segment reference in the same SQL snapshot as the hot/cold discriminator.
const archiveJoin = " LEFT JOIN session_segments seg ON seg.session_id=e.session_id AND seg.first_seq=e.archive_first "
const archiveColumns = "e.message_hash,e.confirmed_missing,COALESCE(seg.first_seq,0),COALESCE(seg.last_seq,0),COALESCE(seg.object_key,''),COALESCE(seg.sha,''),COALESCE(seg.byte_size,0)"

type storedEntry struct {
	hash    string
	missing bool
	object  sessionarchive.Object
}

func (s *storedEntry) scan(before ...any) []any {
	return append(before, &s.hash, &s.missing, &s.object.First, &s.object.Last, &s.object.Key, &s.object.Hash, &s.object.Bytes)
}

// Most refs are consecutive. Hold at most one decoded segment per
// reader; raw history size never determines the size of this per-read cache.
type entryReader struct {
	source   ArchiveReader
	content  ContentStore
	messages map[string]taskstate.Message
	objects  map[string]json.RawMessage
	cached   sessionarchive.Object
	records  []sessionarchive.Record
}

// The cache is scoped to this restore. Compute both digests from the actual
// snapshot bytes; never trust a digest supplied in the snapshot itself.
func (r *entryReader) seed(messages []taskstate.Message) error {
	r.messages = make(map[string]taskstate.Message, len(messages))
	r.objects = make(map[string]json.RawMessage, len(messages))
	for _, m := range messages {
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		r.messages[taskstate.Hash(raw)] = m
		r.objects[inputObjectID(raw)] = raw
	}
	return nil
}
func (r *entryReader) message(ctx context.Context, session string, seq int64, s storedEntry) (taskstate.Message, error) {
	if m, ok := r.messages[s.hash]; ok {
		return m, nil
	}
	if s.missing {
		return readMessage(ctx, r.content, s.hash)
	}
	if s.object.First == 0 {
		return readMessage(ctx, r.content, s.hash)
	}
	var zero taskstate.Message
	if r.source == nil {
		return zero, fmt.Errorf("session %s entry %d requires the configured archive reader", session, seq)
	}
	if s.object != r.cached {
		records, err := r.source.ReadSegment(ctx, session, s.object)
		if err != nil {
			return zero, fmt.Errorf("reading session %s segment %d: %w", session, s.object.First, err)
		}
		r.cached, r.records = s.object, records
	}
	i := seq - s.object.First
	if i < 0 || i >= int64(len(r.records)) || r.records[i].Seq != seq {
		return zero, fmt.Errorf("entry %d missing from archived segment", seq)
	}
	m := r.records[i].Message
	raw, err := json.Marshal(m)
	if err != nil {
		return zero, err
	}
	if taskstate.Hash(raw) != s.hash {
		return zero, fmt.Errorf("archived message %d hash mismatch", seq)
	}
	return m, nil
}

// Validate the model view against the exact ordered ref list from this revision.
// Coordinate refs use message hashes; synthetic prompt fragments have a separate hash domain.
func verifyMessages(ctx context.Context, tx *sql.Tx, session string, refs []messageRef, msgs []taskstate.Message) error {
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
			return fmt.Errorf("invalid snapshot entry range")
		}
		rows, err := tx.QueryContext(ctx, "SELECT context_seq,message_hash FROM entries WHERE session_id=? AND context_seq BETWEEN ? AND ? ORDER BY context_seq", session, r.Start, r.End)
		if err != nil {
			return err
		}
		next := r.Start
		for rows.Next() {
			var n int64
			var h string
			if err = rows.Scan(&n, &h); err != nil {
				rows.Close()
				return err
			}
			if next != n || cursor >= len(msgs) {
				rows.Close()
				return fmt.Errorf("invalid snapshot sequence")
			}
			b, e := json.Marshal(msgs[cursor])
			if e != nil {
				rows.Close()
				return e
			}
			if taskstate.Hash(b) != h {
				rows.Close()
				return fmt.Errorf("snapshot entry %d hash mismatch", n)
			}
			cursor++
			next++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if next != r.End+1 {
			return fmt.Errorf("incomplete snapshot reference")
		}
	}
	if cursor != len(msgs) {
		return fmt.Errorf("snapshot has an extra message")
	}
	return nil
}
