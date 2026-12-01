//go:build linux

package debridpath

import (
	"testing"

	"golang.org/x/sys/unix"
)

// forceFallback makes renameat2 refuse its flags, as NFS or a FUSE filesystem does.
func forceFallback(t *testing.T) {
	t.Helper()
	orig := renameat2
	renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }
	t.Cleanup(func() { renameat2 = orig })
}
