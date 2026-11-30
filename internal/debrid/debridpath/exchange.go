package debridpath

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// The two renames link changes need: an atomic exchange and a rename that never replaces.
// On Linux they're renameat2 with RENAME_EXCHANGE / RENAME_NOREPLACE (exchange_linux.go).
// Not every filesystem supports those flags: NFS refuses both, CIFS and older ZFS the
// exchange, and FUSE ones (Unraid's /mnt/user) only when they implement it. There, and off
// Linux, the fallbacks below do the same job with plain renames and links. They aren't
// atomic, but every caller holds the path's lock, so nothing of Arrmada's interleaves, and
// each step is checked so a file someone else put there is never replaced.

// unsupported reports a filesystem that doesn't take renameat2's flags.
func unsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP)
}

var fallbackOnce sync.Once

// Test seams: midExchange runs between the fallback exchange's two renames; linkFn is
// os.Link (a filesystem without hard links makes it fail); fault, when set, can fail a step
// of the fallbacks ("remove-after-link", "final-rename") once.
var (
	midExchange func(b string)
	linkFn      = os.Link
	faultMu     sync.Mutex
	fault       string
)

// SetMidExchangeForTest makes fn run inside the fallback exchange between its two renames
// (a file landing at the path right then); restore removes it. Tests only.
func SetMidExchangeForTest(fn func(path string)) (restore func()) {
	midExchange = fn
	return func() { midExchange = nil }
}

// SetFallbackFaultForTest makes the next fallback step named step fail once: "remove-after-
// link" (removing the old name after a hard link) or "final-rename" (the exchange's last
// rename). Tests only.
func SetFallbackFaultForTest(step string) (restore func()) {
	faultMu.Lock()
	fault = step
	faultMu.Unlock()
	return func() {
		faultMu.Lock()
		fault = ""
		faultMu.Unlock()
	}
}

func faultAt(step string) error {
	faultMu.Lock()
	defer faultMu.Unlock()
	if fault == step {
		fault = ""
		return fmt.Errorf("injected failure at %s", step)
	}
	return nil
}

func noteFallback(op, path string, err error) {
	fallbackOnce.Do(func() {
		slog.Info("debrid: this filesystem doesn't support atomic link swaps; using checked renames under a lock instead",
			"op", op, "folder", filepath.Dir(path), "reason", err.Error())
	})
}

// exchangeFallback swaps a and b with renames through a third name: b aside, a into b's
// place (never over anything that appeared there), the old b into a's place.
func exchangeFallback(a, b string) error {
	if _, err := os.Lstat(b); err != nil {
		return err
	}
	held := tempName(tempXchgPrefix, b)
	if err := os.Rename(b, held); err != nil {
		return err
	}
	if midExchange != nil {
		midExchange(b) // tests: something lands at b right now
	}
	if err := noReplaceFallback(a, b); err != nil {
		// Something took b's place meanwhile (or a is gone): put back what we moved, never
		// over it.
		if rerr := noReplaceFallback(held, b); rerr != nil {
			return fmt.Errorf("swap of %s failed (%v) and what was there is at %s: %w", b, err, held, rerr)
		}
		return err
	}
	if err := faultAt("final-rename"); err != nil {
		return err
	}
	return os.Rename(held, a) // a's name was freed by the step above
}

// noReplaceFallback renames a to b unless b exists: a hard link (which fails if b exists)
// then removing a; where hard links aren't allowed, a check then a rename.
func noReplaceFallback(a, b string) error {
	if err := linkFn(a, b); err == nil {
		if ferr := faultAt("remove-after-link"); ferr != nil {
			return ferr
		}
		return os.Remove(a)
	} else if errors.Is(err, fs.ErrExist) {
		return err
	} else if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(a); errors.Is(lerr, fs.ErrNotExist) {
			return err
		}
	}
	if _, err := os.Lstat(b); err == nil {
		return fmt.Errorf("%s: %w", b, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(a, b)
}
