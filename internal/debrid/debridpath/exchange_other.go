//go:build !linux

package debridpath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// exchange swaps a and b. Not atomic: only for development builds off Linux, where the
// debrid mounts can't exist anyway.
func exchange(a, b string) error {
	tmp := filepath.Join(filepath.Dir(b), ".arrmada-xchg-"+filepath.Base(b))
	if err := os.Rename(b, tmp); err != nil {
		return err
	}
	if err := os.Rename(a, b); err != nil {
		_ = os.Rename(tmp, b)
		return err
	}
	return os.Rename(tmp, a)
}

// renameNoReplace renames a to b unless b exists (not atomic off Linux).
func renameNoReplace(a, b string) error {
	if _, err := os.Lstat(b); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(a, b)
}
