package debridpath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Changing debrid links: removing (a delete), detaching (an import replacing a link with a
// local file), swapping (the repoint, a relink). Every one of them holds the path's Lock, so
// they never interleave: a repoint can't swap a link over a file an import just placed, and
// never brings back a link a delete just removed. On Linux the swap itself is an atomic
// exchange whose result is checked, so even a writer that doesn't take the lock can't have
// its file replaced.

// unlinkHook is told about every debrid link a delete removed (RemoveLink, Detached.Done).
var unlinkHook atomic.Pointer[func(path, target string)]

// SetUnlinkHook installs who hears that a debrid link was deleted (the debrid service:
// it forgets the file and removes the TorBox item when nothing uses it). nil removes it.
func SetUnlinkHook(fn func(path, target string)) {
	if fn == nil {
		unlinkHook.Store(nil)
		return
	}
	unlinkHook.Store(&fn)
}

var (
	locksMu sync.Mutex
	locks   = map[string]*pathLock{}
)

type pathLock struct {
	mu   sync.Mutex
	refs int
}

// Lock takes p's lock and returns its unlock. Not reentrant.
func Lock(p string) (unlock func()) {
	p = filepath.Clean(p)
	locksMu.Lock()
	l := locks[p]
	if l == nil {
		l = &pathLock{}
		locks[p] = l
	}
	l.refs++
	locksMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		locksMu.Lock()
		if l.refs--; l.refs == 0 {
			delete(locks, p)
		}
		locksMu.Unlock()
	}
}

// Temp-name prefixes of links being swapped or removed. A crash's leftovers are tidied by
// SweepTemps.
const (
	tempLinkPrefix   = ".arrmada-link-"
	tempUnlinkPrefix = ".arrmada-unlink-"
)

// Detached is a debrid link taken away from its library path but not yet deleted: the
// import placing a local file there either finishes (Done) or puts the link back
// (Restore). The caller holds the path's Lock throughout.
type Detached struct {
	p, aside, target string
}

// Target is where the detached link pointed.
func (d *Detached) Target() string { return d.target }

// Detach takes the debrid link at p aside. It answers nil, with nothing changed, when p
// isn't a debrid link, including when a real file took its place meanwhile: that is put
// back exactly where it was, never over anything. The caller holds Lock(p).
func Detach(p string) (*Detached, error) {
	target, ok := Target(p)
	if !ok {
		return nil, nil
	}
	aside := filepath.Join(filepath.Dir(p), tempUnlinkPrefix+filepath.Base(p))
	_ = removeOurLink(aside) // a crash's leftover: only ever one of our own links
	if h := beforeDetach.Load(); h != nil {
		(*h)(p)
	}
	if err := os.Rename(p, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if t, ok := Target(aside); !ok || t != target {
		// Not the link any more: put back whatever it is, without replacing anything that
		// appeared at p since.
		if rerr := renameNoReplace(aside, p); rerr != nil {
			return nil, fmt.Errorf("a file took the link's place while it was deleted, and couldn't be put back at %s (it's at %s): %w", p, aside, rerr)
		}
		return nil, nil
	}
	return &Detached{p: p, aside: aside, target: target}, nil
}

// beforeDetach runs between Detach's look at p and taking it aside (tests: a file lands
// there in that instant).
var beforeDetach atomic.Pointer[func(p string)]

// SetDetachHookForTest makes fn run inside Detach between its look at the path and taking
// the link aside; restore removes it. Tests only.
func SetDetachHookForTest(fn func(p string)) (restore func()) {
	beforeDetach.Store(&fn)
	return func() { beforeDetach.Store(nil) }
}

// Restore puts the link back at its path (the import failed). It never replaces anything
// that's at the path now.
func (d *Detached) Restore() error { return renameNoReplace(d.aside, d.p) }

// Done deletes the detached link for good and tells the hook (that TorBox file is no
// longer used at that path).
func (d *Detached) Done() error {
	if err := removeOurLink(d.aside); err != nil {
		return err
	}
	if h := unlinkHook.Load(); h != nil {
		(*h)(d.p, d.target)
	}
	return nil
}

// removeOurLink removes p only when it's a symlink (never a file or a folder).
func removeOurLink(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s isn't a link", p)
	}
	return os.Remove(p)
}

// RemoveLink deletes p when it is a debrid link, and reports whether it was one. Only the
// link goes: nothing under the mounts is touched, and a regular file is never removed
// (Detach). A delete of a debrid-backed file comes here instead of the recycle bin (there's
// nothing local to keep). It takes p's lock.
func RemoveLink(p string) (bool, error) {
	if _, ok := Target(p); !ok {
		return false, nil
	}
	unlock := Lock(p)
	defer unlock()
	d, err := Detach(p)
	if err != nil || d == nil {
		return false, err
	}
	return true, d.Done()
}

// ErrNotLink is a swap whose path isn't the expected link any more (deleted, or changed):
// nothing was done.
var ErrNotLink = errors.New("not the expected TorBox link any more")

// SwapLink points the debrid link at p from oldTarget to newTarget atomically, taking p's
// lock. p must still be a symlink to oldTarget: a missing p (deleted meanwhile) or a link
// that changed answers ErrNotLink, a real file fs.ErrExist, and nothing is changed.
func SwapLink(p, oldTarget, newTarget string) error {
	unlock := Lock(p)
	defer unlock()
	return SwapLinkLocked(p, oldTarget, newTarget)
}

// SwapLinkLocked is SwapLink for a caller already holding Lock(p).
func SwapLinkLocked(p, oldTarget, newTarget string) error {
	if err := expectLink(p, oldTarget); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(p), fmt.Sprintf("%s%d-%s", tempLinkPrefix, os.Getpid(), filepath.Base(p)))
	_ = removeOurLink(tmp) // a crash's leftover: only ever one of our own links
	if err := os.Symlink(newTarget, tmp); err != nil {
		return err
	}
	// Exchange the new link with whatever is at p now, then look at what came out: only
	// the old link may be replaced. Anything else (a file placed there in the last
	// instant) is exchanged straight back.
	if err := exchange(tmp, p); err != nil {
		_ = removeOurLink(tmp)
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: %w", filepath.Base(p), ErrNotLink)
		}
		return err
	}
	if err := expectLink(tmp, oldTarget); err != nil {
		if xerr := exchange(tmp, p); xerr != nil {
			return fmt.Errorf("%s changed during a link swap and couldn't be put back (it's at %s): %w", p, tmp, xerr)
		}
		_ = removeOurLink(tmp)
		return err
	}
	return removeOurLink(tmp)
}

// expectLink checks that p is a symlink to target.
func expectLink(p, target string) error {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s: %w", filepath.Base(p), ErrNotLink)
	case err != nil:
		return err
	case fi.Mode()&fs.ModeSymlink == 0:
		return fmt.Errorf("%s is a real file, not a link: %w", filepath.Base(p), fs.ErrExist)
	}
	t, err := os.Readlink(p)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(t) {
		t = filepath.Join(filepath.Dir(p), t)
	}
	if filepath.Clean(t) != filepath.Clean(target) {
		return fmt.Errorf("%s: %w", filepath.Base(p), ErrNotLink)
	}
	return nil
}

// SweepTemps removes a crash's leftovers in dir: our temp links (.arrmada-link-*,
// .arrmada-unlink-*) older than maxAge that point into a mount. Nothing else is touched.
func SweepTemps(dir string, maxAge time.Duration) int {
	es, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range es {
		name := e.Name()
		if e.Type()&fs.ModeSymlink == 0 || !(strings.HasPrefix(name, tempLinkPrefix) || strings.HasPrefix(name, tempUnlinkPrefix)) {
			continue
		}
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if err != nil || time.Since(fi.ModTime()) < maxAge {
			continue
		}
		if _, ok := Target(p); !ok {
			continue
		}
		unlock := Lock(p)
		if removeOurLink(p) == nil {
			n++
		}
		unlock()
	}
	return n
}
