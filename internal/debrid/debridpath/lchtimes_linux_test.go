//go:build linux

package debridpath

import (
	"time"

	"golang.org/x/sys/unix"
)

// lchtimes sets a symlink's own times (not its target's).
func lchtimes(p string, t time.Time) error {
	tv := unix.NsecToTimeval(t.UnixNano())
	return unix.Lutimes(p, []unix.Timeval{tv, tv})
}
