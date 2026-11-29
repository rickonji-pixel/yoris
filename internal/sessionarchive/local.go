package sessionarchive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/filecommit"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

const activeName = "active.jsonl"
const currentName = "current.jsonl"

// Lock the stable lock file, not active.jsonl: both journal compaction and
// snapshot publication rename their temporary replacement over the old inode.
func (f *Files) locked(session string, fn func(dir string) error) error {
	if f.Root == "" || !taskstate.ValidID.MatchString(session) {
		return errors.New("invalid local session archive directory")
	}
	// SQL IDs are case-sensitive even on a case-insensitive Windows volume.
	dir := filepath.Join(f.Root, "session_"+taskstate.Hash([]byte(session)))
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

// A partial final line can only be the uncommitted tail of a local append.
// Newline-terminated corruption anywhere is an error, including at the tail.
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

func localRecords(file *os.File) ([]Record, error) {
	// A worker may stage one new batch before trimming the previous one.
	const limit = 2 * taskstate.MaxBytes
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("local journal exceeds bounded staging size")
	}
	records, used, err := decodeLines(data)
	if err != nil {
		return nil, err
	}
	if used < len(data) {
		if err = file.Truncate(int64(used)); err != nil {
			return nil, err
		}
		if err = file.Sync(); err != nil {
			return nil, err
		}
	}
	return records, nil
}

func recordsInDir(dir string) ([]Record, error) {
	file, err := os.OpenFile(filepath.Join(dir, activeName), os.O_RDWR, 0600)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return localRecords(file)
}

func (f *Files) ReadLocal(session string) (records []Record, err error) {
	err = f.locked(session, func(dir string) error {
		var e error
		records, e = recordsInDir(dir)
		return e
	})
	return records, err
}

func (f *Files) Append(session string, records []Record) error {
	if len(records) == 0 {
		return nil
	}
	incoming, err := encodeRecords(records)
	if err != nil {
		return err
	}
	return f.locked(session, func(dir string) error {
		// Windows grants append-only write access for O_APPEND, which cannot
		// truncate a torn final line. The session lock serializes the seek/write.
		file, err := os.OpenFile(filepath.Join(dir, activeName), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		existing, err := localRecords(file)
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
			incoming, err = encodeRecords(records[next:])
			if err != nil {
				return err
			}
		}
		stat, err := file.Stat()
		if err != nil {
			return err
		}
		if stat.Size()+int64(len(incoming)) > 2*taskstate.MaxBytes {
			return errors.New("local journal staging limit exceeded; publish or rebuild staged records")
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

// ResetLocal rebuilds the projection from verified records supplied by the
// current archive worker, e.g. on cold start or after detecting local damage.
func (f *Files) ResetLocal(session string, records []Record) error {
	b, err := encodeRecords(records)
	if err != nil {
		return err
	}
	return f.locked(session, func(dir string) error { return replaceFile(filepath.Join(dir, activeName), b) })
}

// Trim may only be called with a boundary already committed in the catalog.
func (f *Files) Trim(session string, through int64) error {
	return f.locked(session, func(dir string) error {
		records, err := recordsInDir(dir)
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
		b, err := encodeRecords(records[n:])
		if err != nil {
			return err
		}
		return replaceFile(filepath.Join(dir, activeName), b)
	})
}

func (f *Files) saveLocalSnapshot(session string, b []byte, revision int64) error {
	return f.locked(session, func(dir string) error {
		target := filepath.Join(dir, currentName)
		old, err := taskstate.Read(target)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			prev, parseErr := unpackSnapshot(old)
			// A corrupt local projection is safe to replace with verified bytes.
			if parseErr == nil {
				if prev.Revision > revision {
					return nil
				}
				if prev.Revision == revision && bytes.Equal(old, b) {
					return nil
				}
				// Competing uncommitted proposals can share a generation. SQL
				// chooses the winner. Every read verifies the catalog's hash.
			}
		}
		return replaceFile(target, b)
	})
}

func (f *Files) cachedSnapshot(session string, ref Object) ([]byte, bool) {
	var payload []byte
	_ = f.locked(session, func(dir string) error {
		b, err := taskstate.Read(filepath.Join(dir, currentName))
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
