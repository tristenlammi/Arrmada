//go:build linux

package debridpath

import "golang.org/x/sys/unix"

// exchange swaps a and b atomically (renameat2 RENAME_EXCHANGE); both must exist.
func exchange(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

// renameNoReplace renames a to b, failing if b exists (renameat2 RENAME_NOREPLACE).
func renameNoReplace(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_NOREPLACE)
}
