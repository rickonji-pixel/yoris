// Package sessionarchive stores append-only session logs, sealed immutable
// segments, and discrete large content-addressed objects. SQL owns
// committed/archived watermarks and segment pointers.
package sessionarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type Record struct {
	Seq      int64             `json:"seq"`
	TaskID   string            `json:"task_id"`
	Step     int               `json:"step"`
	Position int               `json:"position"`
	Message  taskstate.Message `json:"message"`
	Missing  bool              `json:"missing,omitempty"`
}

type Object struct {
	Key, Hash   string
	First, Last int64
	Bytes       int64
}

type Files struct {
	Root, Prefix     string
	MaxLocalSegments int
	MaxLocalBytes    int64
	Store            interface {
		Put(context.Context, string, []byte) error
		Get(context.Context, string) ([]byte, error)
	}
}

func validateRecord(r Record, prior int64) error {
	if r.Seq < 1 || (prior > 0 && r.Seq-1 != prior) || !taskstate.ValidID.MatchString(r.TaskID) || r.Step < 0 {
		return fmt.Errorf("invalid session record at sequence %d after %d", r.Seq, prior)
	}
	if r.Missing {
		if !reflect.DeepEqual(r.Message, taskstate.Message{}) {
			return fmt.Errorf("invalid missing-body marker at sequence %d", r.Seq)
		}
	} else if r.Message.Role == "" {
		return fmt.Errorf("missing protocol message at sequence %d", r.Seq)
	}
	return nil
}

func EncodeRecords(records []Record) ([]byte, error) {
	var buf bytes.Buffer
	var prior int64
	enc := json.NewEncoder(&buf)
	for _, r := range records {
		if err := validateRecord(r, prior); err != nil {
			return nil, err
		}
		if err := enc.Encode(r); err != nil {
			return nil, err
		}
		if buf.Len() > taskstate.MaxBytes {
			return nil, errors.New("session archive batch exceeds object size limit")
		}
		prior = r.Seq
	}
	return buf.Bytes(), nil
}

func (f *Files) objectKey(session string, first, last int64, hash string) (string, error) {
	base := strings.Trim(f.Prefix, "/")
	if base == "" || path.Clean(base) != base || strings.HasPrefix(base, "../") || base == ".." || !taskstate.ValidID.MatchString(session) || !taskstate.ObjectID.MatchString(hash) || first < 1 || last < first {
		return "", errors.New("invalid session archive address")
	}
	return path.Join(base, "sessions", session, "logs", fmt.Sprintf("part_%020d_%020d_%s.jsonl", first, last, hash)), nil
}

func (f *Files) get(ctx context.Context, session string, ref Object) ([]byte, error) {
	if f.Store == nil {
		return nil, errors.New("session archive has no remote object store")
	}
	key, err := f.objectKey(session, ref.First, ref.Last, ref.Hash)
	if err != nil || key != ref.Key || ref.Bytes < 1 || ref.Bytes > taskstate.MaxBytes {
		return nil, errors.New("invalid session archive reference")
	}
	body, err := f.Store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != ref.Bytes || taskstate.Hash(body) != ref.Hash {
		return nil, errors.New("session archive integrity check failed")
	}
	return body, nil
}

func (f *Files) put(ctx context.Context, session string, first, last int64, body []byte) (Object, error) {
	if f.Store == nil {
		return Object{}, errors.New("session archive has no remote object store")
	}
	ref := Object{First: first, Last: last, Bytes: int64(len(body)), Hash: taskstate.Hash(body)}
	var err error
	if ref.Key, err = f.objectKey(session, first, last, ref.Hash); err == nil {
		err = f.Store.Put(ctx, ref.Key, body)
	}
	if err != nil {
		return Object{}, err
	}
	return ref, nil
}

// PutSegment uploads an immutable candidate segment and returns its object
// reference and exact encoded bytes. PublishSegment downloads and verifies the
// remote bytes before advancing the SQL watermark.
func (f *Files) PutSegment(ctx context.Context, session string, records []Record) (Object, []byte, error) {
	if len(records) == 0 {
		return Object{}, nil, errors.New("empty session segment")
	}
	b, err := EncodeRecords(records)
	if err != nil {
		return Object{}, nil, err
	}
	obj, err := f.put(ctx, session, records[0].Seq, records[len(records)-1].Seq, b)
	if err != nil {
		return Object{}, nil, err
	}
	return obj, b, nil
}

// VerifyRemoteSegment always downloads and validates the segment from remote
// storage (bypassing local cache) before committing its catalog row.
func (f *Files) VerifyRemoteSegment(ctx context.Context, session string, ref Object) ([]Record, []byte, error) {
	if ref.First < 1 {
		return nil, nil, errors.New("expected a session segment")
	}
	b, err := f.get(ctx, session, ref)
	if err != nil {
		return nil, nil, err
	}
	records, err := decodeSegmentBytes(b, ref)
	if err != nil {
		return nil, nil, err
	}
	return records, b, nil
}

func decodeSegmentBytes(b []byte, ref Object) ([]Record, error) {
	if int64(len(b)) != ref.Bytes || taskstate.Hash(b) != ref.Hash {
		return nil, errors.New("session archive integrity check failed")
	}
	records, used, err := decodeLines(b)
	if err != nil {
		return nil, err
	}
	if used != len(b) || len(records) == 0 || records[0].Seq != ref.First || records[len(records)-1].Seq != ref.Last {
		return nil, errors.New("incomplete or misaddressed session segment")
	}
	return records, nil
}

// ReadSegment reads and verifies the local sealed cache first, falling back to
// remote object storage only on a local cache miss or local corruption.
func (f *Files) ReadSegment(ctx context.Context, session string, ref Object) ([]Record, error) {
	if ref.First < 1 || ref.Bytes < 1 || ref.Bytes > taskstate.MaxBytes || !taskstate.ObjectID.MatchString(ref.Hash) {
		return nil, errors.New("expected a valid session segment")
	}
	if b, ok := f.readLocalSegment(session, ref); ok {
		if records, err := decodeSegmentBytes(b, ref); err == nil {
			return records, nil
		}
	}
	records, b, err := f.VerifyRemoteSegment(ctx, session, ref)
	if err != nil {
		return nil, err
	}
	_ = f.saveLocalSegment(session, ref, b)
	return records, nil
}
