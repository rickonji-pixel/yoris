package sessionarchive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

var (
	ErrContentUnavailable = errors.New("context body unavailable")
	ErrContentCorrupt     = errors.New("context body failed integrity check")
)

func (f *Files) contentFile(hash string) (string, error) {
	if f.Root == "" || !taskstate.ObjectID.MatchString(hash) {
		return "", errors.New("invalid local content address")
	}
	return filepath.Join(f.Root, "contents", hash[:2], hash), nil
}

func (f *Files) contentKey(hash string) (string, error) {
	base := strings.Trim(f.Prefix, "/")
	if !taskstate.ObjectID.MatchString(hash) || base == "" || base == "." || base == ".." || path.Clean(base) != base || strings.HasPrefix(base, "../") {
		return "", errors.New("invalid remote content address")
	}
	return path.Join(base, "contents", hash[:2], hash), nil
}

func checkContent(data []byte, hash string) error {
	if len(data) > taskstate.MaxBytes || taskstate.Hash(data) != hash {
		return fmt.Errorf("%w: %s", ErrContentCorrupt, hash)
	}
	return nil
}

func readContentFile(name, hash string) ([]byte, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, taskstate.MaxBytes+1))
	if err == nil {
		err = checkContent(data, hash)
	}
	return data, err
}

func cacheContent(name string, data []byte) error {
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// Serialize installations per shard across processes. An existing healthy
	// immutable file is never replaced, including during concurrent cold reads.
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := lockFile(lock); err != nil {
		return err
	}
	if _, err := readContentFile(name, filepath.Base(name)); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrContentCorrupt) {
		return err
	}
	return replaceFile(name, data)
}

// PutContent fsyncs the body before the caller commits its SHA-256 to SQL.
// Concurrent writers for the same key install byte-identical values.
func (f *Files) PutContent(ctx context.Context, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(data) > taskstate.MaxBytes {
		return "", errors.New("context body exceeds object size limit")
	}
	hash := taskstate.Hash(data)
	name, err := f.contentFile(hash)
	if err != nil {
		return "", err
	}
	if err := cacheContent(name, data); err != nil {
		return "", err
	}
	return hash, nil
}

func (f *Files) remoteContent(ctx context.Context, hash string) ([]byte, error) {
	if f.Store == nil {
		return nil, fmt.Errorf("%w: %s (local-only storage)", ErrContentUnavailable, hash)
	}
	key, err := f.contentKey(hash)
	if err != nil {
		return nil, err
	}
	data, err := f.Store.Get(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrContentUnavailable, hash)
	}
	if err != nil {
		return nil, err
	}
	if err := checkContent(data, hash); err != nil {
		return nil, err
	}
	return data, nil
}

// GetContent normally reads a local file. A cold host fetches precisely this
// hash, verifies it, then installs the verified file for subsequent steps.
func (f *Files) GetContent(ctx context.Context, hash string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, err := f.contentFile(hash)
	if err != nil {
		return nil, err
	}
	data, localErr := readContentFile(name, hash)
	if localErr == nil {
		return data, nil
	}
	if !errors.Is(localErr, fs.ErrNotExist) && !errors.Is(localErr, ErrContentCorrupt) {
		return nil, localErr
	}
	data, err = f.remoteContent(ctx, hash)
	if err != nil {
		if errors.Is(localErr, ErrContentCorrupt) && errors.Is(err, ErrContentUnavailable) {
			return nil, localErr
		}
		return nil, err
	}
	if err = cacheContent(name, data); err != nil {
		return nil, err
	}
	return data, nil
}

// PublishContent confirms the object by reading it back before an input
// is exposed to workers, or a checkpoint advances past this dependency.
func (f *Files) PublishContent(ctx context.Context, hash string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := f.contentFile(hash)
	if err != nil {
		return err
	}
	if f.Store == nil {
		return errors.New("context archive has no object store")
	}
	key, err := f.contentKey(hash)
	if err != nil {
		return err
	}
	data, err := readContentFile(name, hash)
	if err == nil {
		if err := f.Store.Put(ctx, key, data); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrContentCorrupt) {
		return err
	} else {
		// Only a verified remote copy can confirm publication on a cold host.
		remote, remoteErr := f.remoteContent(ctx, hash)
		if remoteErr != nil {
			if errors.Is(err, ErrContentCorrupt) && errors.Is(remoteErr, ErrContentUnavailable) {
				return err
			}
			return remoteErr
		}
		return cacheContent(name, remote)
	}
	_, err = f.remoteContent(ctx, hash)
	return err
}

func (f *Files) ArchiveContents(ctx context.Context, hashes []string) error {
	seen := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		if seen[hash] {
			continue
		}
		if err := f.PublishContent(ctx, hash); err != nil {
			return err
		}
		seen[hash] = true
	}
	return nil
}
