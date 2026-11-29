//go:build !windows

package filecommit

import (
	"os"
	"path/filepath"
)

// Replace installs a flushed temporary file from the same directory.
func Replace(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	for _, parent := range []string{filepath.Dir(to), filepath.Dir(filepath.Dir(to))} {
		dir, err := os.Open(parent)
		if err != nil {
			return err
		}
		err = dir.Sync()
		dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
