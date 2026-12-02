//go:build linux

package debridpath

import (
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

// renameat2 is unix.Renameat2 (tests force a filesystem that refuses its flags).
var renameat2 = unix.Renameat2

// exchange swaps a and b atomically (RENAME_EXCHANGE), or through exchangeFallback on a
// filesystem that doesn't support it.
func exchange(a, b string) error {
	err := renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	if err != nil && unsupported(err) {
		noteFallback("exchange", b, err)
		return exchangeFallback(a, b)
	}
	return err
}

// renameNoReplace renames a to b, failing if b exists (RENAME_NOREPLACE), or through
// noReplaceFallback on a filesystem that doesn't support it.
func renameNoReplace(a, b string) error {
	err := renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_NOREPLACE)
	if err != nil && unsupported(err) {
		noteFallback("rename", b, err)
		return noReplaceFallback(a, b)
	}
	return err
}

// ForceFallbackForTest makes renameat2 refuse its flags, as NFS or a FUSE filesystem
// does, so callers in other packages can test through the fallbacks. Tests only.
func ForceFallbackForTest() (restore func()) {
	orig := renameat2
	renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }
	return func() { renameat2 = orig }
}

// LinkCount is how many names a file has (1 when it can't tell).
func LinkCount(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 0 {
		return uint64(st.Nlink)
	}
	return 1
}
