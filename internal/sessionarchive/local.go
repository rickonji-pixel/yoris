package sessionarchive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/filecommit"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

const (
	activeName       = "active.jsonl"
	snapshotName     = "snapshot.json"
	defaultMaxSegs   = 16
	defaultMaxBytes  = 16 << 20
	sealedFilePrefix = "sealed_"
	sealedFileSuffix = ".jsonl"
)

func (f *Files) sessionDir(session string) (string, error) {
	if f.Root == "" || !taskstate.ValidID.MatchString(session) {
		return "", errors.New("invalid local session archive directory")
	}
	// SQL IDs are case-sensitive even on case-insensitive volumes.
	return filepath.Join(f.Root, "sessions", taskstate.Hash([]byte(session))), nil
}

// Lock the stable lock file, not active.jsonl: both compaction/trimming and
// snapshot updates rename temporary files over the old inode.
func (f *Files) locked(session string, fn func(dir string) error) error {
	dir, err := f.sessionDir(session)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := lockFile(lock); err != nil {
		return err
	}
	return fn(dir)
}

func replaceFile(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	cerr := tmp.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	return filecommit.Replace(tmp.Name(), dst)
}

// decodeLines parses contiguous newline-delimited Records. A partial final line
// (without '\n') is returned via used < len(data) so local WAL writers can
// truncate an interrupted append.
func decodeLines(data []byte) ([]Record, int, error) {
	var records []Record
	var prior int64
	var consumed int
	for consumed < len(data) {
		n := bytes.IndexByte(data[consumed:], '\n')
		if n < 0 {
			break
		}
		var r Record
		if err := json.Unmarshal(data[consumed:consumed+n], &r); err != nil {
			return nil, 0, fmt.Errorf("invalid committed archive line at byte %d: %w", consumed, err)
		}
		if err := validateRecord(r, prior); err != nil {
			return nil, 0, err
		}
		prior = r.Seq
		records = append(records, r)
		consumed += n + 1
	}
	return records, consumed, nil
}

// readActiveFile reads active.jsonl, truncates any partial trailing line, and
// if maxSeq >= 0 also truncates uncommitted dirty tail records (Seq > maxSeq).
func readActiveFile(file *os.File, maxSeq int64, truncateDirty bool) ([]Record, error) {
	const limit = 2 * taskstate.MaxBytes
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("local journal exceeds bounded staging size")
	}
	var records []Record
	var prior int64
	var consumed int
	var validEnd int
	for consumed < len(data) {
		n := bytes.IndexByte(data[consumed:], '\n')
		if n < 0 {
			break
		}
		var r Record
		if err := json.Unmarshal(data[consumed:consumed+n], &r); err != nil {
			return nil, fmt.Errorf("invalid committed archive line at byte %d: %w", consumed, err)
		}
		if err := validateRecord(r, prior); err != nil {
			return nil, err
		}
		prior = r.Seq
		consumed += n + 1
		if maxSeq >= 0 && r.Seq > maxSeq {
			continue
		}
		records = append(records, r)
		validEnd = consumed
	}
	targetLen := consumed
	if maxSeq >= 0 && truncateDirty {
		targetLen = validEnd
	}
	if targetLen < len(data) {
		if err = file.Truncate(int64(targetLen)); err != nil {
			return nil, err
		}
		if err = file.Sync(); err != nil {
			return nil, err
		}
	}
	return records, nil
}

// HasActive reports whether this machine has a non-empty local active.jsonl for session.
func (f *Files) HasActive(session string) bool {
	dir, err := f.sessionDir(session)
	if err != nil {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, activeName))
	return err == nil && st.Size() > 0
}

// ReadActive reads committed records (Seq <= committedSeq) from local active.jsonl.
// Pass committedSeq < 0 to read all complete lines (used in unit tests).
func (f *Files) ReadActive(session string, committedSeq int64) (records []Record, err error) {
	err = f.locked(session, func(dir string) error {
		file, e := os.OpenFile(filepath.Join(dir, activeName), os.O_RDWR, 0600)
		if os.IsNotExist(e) {
			return nil
		}
		if e != nil {
			return e
		}
		defer file.Close()
		records, e = readActiveFile(file, committedSeq, false)
		return e
	})
	return records, err
}

// AppendCommitted truncates any uncommitted tail (Seq > committedSeq) from a
// previously rolled-back transaction, verifies idempotent overlap/continuity,
// appends records, and fsyncs active.jsonl before SQL commits.
func (f *Files) AppendCommitted(session string, committedSeq int64, records []Record) error {
	if len(records) == 0 {
		return nil
	}
	incoming, err := EncodeRecords(records)
	if err != nil {
		return err
	}
	return f.locked(session, func(dir string) error {
		file, err := os.OpenFile(filepath.Join(dir, activeName), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		existing, err := readActiveFile(file, committedSeq, true)
		if err != nil {
			return err
		}
		var next int
		if len(existing) != 0 {
			first, last := existing[0].Seq, existing[len(existing)-1].Seq
			if records[0].Seq < first || records[0].Seq-1 > last {
				return fmt.Errorf("local journal range %d..%d cannot append from %d", first, last, records[0].Seq)
			}
			for next < len(records) && records[next].Seq <= last {
				old, _ := json.Marshal(existing[records[next].Seq-first])
				newLine, _ := json.Marshal(records[next])
				if !bytes.Equal(old, newLine) {
					return fmt.Errorf("changed session record at sequence %d", records[next].Seq)
				}
				next++
			}
		}
		if next == len(records) {
			return nil
		}
		if next > 0 {
			incoming, err = EncodeRecords(records[next:])
			if err != nil {
				return err
			}
		}
		stat, err := file.Stat()
		if err != nil {
			return err
		}
		if stat.Size()+int64(len(incoming)) > 2*taskstate.MaxBytes {
			return errors.New("local journal staging limit exceeded; seal pending records first")
		}
		if _, err = file.Seek(0, io.SeekEnd); err != nil {
			return err
		}
		if _, err = file.Write(incoming); err != nil {
			return err
		}
		return file.Sync()
	})
}

// ResetActive atomically replaces active.jsonl with verified records (e.g., on
// cold takeover when materializing explicit gap markers and recovered steering).
func (f *Files) ResetActive(session string, records []Record) error {
	b, err := EncodeRecords(records)
	if err != nil {
		return err
	}
	return f.locked(session, func(dir string) error {
		return replaceFile(filepath.Join(dir, activeName), b)
	})
}

// TrimActive removes records with Seq <= through from active.jsonl.
// Must only be called after those records are durably sealed in SQL/COS.
func (f *Files) TrimActive(session string, through int64) error {
	return f.locked(session, func(dir string) error {
		return trimActiveInDir(dir, through)
	})
}

func trimActiveInDir(dir string, through int64) error {
	file, err := os.OpenFile(filepath.Join(dir, activeName), os.O_RDWR, 0600)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	records, err := readActiveFile(file, -1, false)
	file.Close()
	if err != nil {
		return err
	}
	n := 0
	for n < len(records) && records[n].Seq <= through {
		n++
	}
	if n == 0 {
		return nil
	}
	b, err := EncodeRecords(records[n:])
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(dir, activeName), b)
}

func sealedFileName(first, last int64) string {
	return fmt.Sprintf("%s%020d_%020d%s", sealedFilePrefix, first, last, sealedFileSuffix)
}

// CommitSealedSegment installs the verified sealed segment into the bounded
// local cache, trims active.jsonl through ref.Last, and evicts oldest sealed
// cache files when exceeding local limits.
func (f *Files) CommitSealedSegment(session string, ref Object, raw []byte) error {
	if int64(len(raw)) != ref.Bytes || taskstate.Hash(raw) != ref.Hash || ref.First < 1 || ref.Last < ref.First {
		return errors.New("sealed segment integrity check failed")
	}
	return f.locked(session, func(dir string) error {
		dst := filepath.Join(dir, sealedFileName(ref.First, ref.Last))
		if err := replaceFile(dst, raw); err != nil {
			return err
		}
		if err := trimActiveInDir(dir, ref.Last); err != nil {
			return err
		}
		f.evictLocalSegments(dir)
		return nil
	})
}

func (f *Files) saveLocalSegment(session string, ref Object, raw []byte) error {
	if int64(len(raw)) != ref.Bytes || taskstate.Hash(raw) != ref.Hash || ref.First < 1 || ref.Last < ref.First {
		return errors.New("sealed segment integrity check failed")
	}
	return f.locked(session, func(dir string) error {
		dst := filepath.Join(dir, sealedFileName(ref.First, ref.Last))
		if err := replaceFile(dst, raw); err != nil {
			return err
		}
		f.evictLocalSegments(dir)
		return nil
	})
}

func (f *Files) readLocalSegment(session string, ref Object) ([]byte, bool) {
	var data []byte
	_ = f.locked(session, func(dir string) error {
		b, err := taskstate.Read(filepath.Join(dir, sealedFileName(ref.First, ref.Last)))
		if err != nil {
			return err
		}
		if int64(len(b)) == ref.Bytes && taskstate.Hash(b) == ref.Hash {
			data = b
		}
		return nil
	})
	return data, data != nil
}

func (f *Files) evictLocalSegments(dir string) {
	maxSegs := f.MaxLocalSegments
	if maxSegs <= 0 {
		maxSegs = defaultMaxSegs
	}
	maxBytes := f.MaxLocalBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type segFile struct {
		name string
		size int64
	}
	var segs []segFile
	var total int64
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, sealedFilePrefix) || !strings.HasSuffix(name, sealedFileSuffix) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		segs = append(segs, segFile{name: name, size: info.Size()})
		total += info.Size()
	}
	// Fixed 20-digit zero-padded sequence names sort chronologically oldest-first.
	sort.Slice(segs, func(i, j int) bool { return segs[i].name < segs[j].name })
	for len(segs) > 1 && (len(segs) > maxSegs || total > maxBytes) {
		_ = os.Remove(filepath.Join(dir, segs[0].name))
		total -= segs[0].size
		segs = segs[1:]
	}
}

func (f *Files) saveLocalSnapshot(session string, b []byte, revision int64) error {
	return f.locked(session, func(dir string) error {
		target := filepath.Join(dir, snapshotName)
		old, err := taskstate.Read(target)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			prev, parseErr := unpackSnapshot(old)
			if parseErr == nil {
				if prev.Revision > revision {
					return nil
				}
				if prev.Revision == revision && bytes.Equal(old, b) {
					return nil
				}
			}
		}
		return replaceFile(target, b)
	})
}

func (f *Files) cachedSnapshot(session string, ref Object) ([]byte, bool) {
	var payload []byte
	_ = f.locked(session, func(dir string) error {
		b, err := taskstate.Read(filepath.Join(dir, snapshotName))
		if err != nil {
			return err
		}
		if int64(len(b)) == ref.Bytes && taskstate.Hash(b) == ref.Hash {
			s, err := unpackSnapshot(b)
			if err == nil && s.Revision == ref.Last {
				payload = s.Payload
			}
		}
		return nil
	})
	return payload, payload != nil
}
