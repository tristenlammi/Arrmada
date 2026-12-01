package debridpath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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
	tempXchgPrefix   = ".arrmada-xchg-" // the fallback exchange's (exchange.go)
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
	aside := tempName(tempUnlinkPrefix, p)
	if h := beforeDetach.Load(); h != nil {
		(*h)(p)
	}
	// Never over anything already at the temp name.
	if err := renameNoReplace(p, aside); err != nil {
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
//
// The hook is told even when the set-aside link can't be removed (tried twice): the
// library path no longer holds it, so the row must not stay "served from TorBox"; the
// leftover is swept later (SweepTemps).
func (d *Detached) Done() error {
	err := removeOurLink(d.aside)
	if err != nil {
		err = removeOurLink(d.aside)
	}
	if h := unlinkHook.Load(); h != nil {
		(*h)(d.p, d.target)
	}
	return err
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

// DropLinkLocked removes the debrid link at p for good without telling the unlink hook:
// turning TorBox off ("drop them") records each row itself. Only a debrid link goes; a
// regular file, a folder or any other link at p is left exactly as it is (Detach puts back
// anything that took the link's place). It reports whether a link was removed. If the
// set-aside link can't be removed, the path is still clear and the leftover (a link, never
// a file) is swept later (SweepTemps). The caller holds Lock(p).
func DropLinkLocked(p string) (bool, error) {
	d, err := Detach(p)
	if err != nil || d == nil {
		return false, err
	}
	return true, removeOurLink(d.aside)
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
	tmp := tempName(tempLinkPrefix, p)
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

// tempName is a temp name beside p that carries when it was made and p's name:
// "<prefix><unix nanoseconds>-<name>". The time in the name is what SweepTemps ages it by
// (a rename keeps a link's own modification time, so that can't tell a leftover from a
// link set aside a moment ago), and the name is how it finds p's lock.
func tempName(prefix, p string) string {
	return filepath.Join(filepath.Dir(p), prefix+strconv.FormatInt(nowFn().UnixNano(), 10)+"-"+filepath.Base(p))
}

// nowFn is the clock temp names are stamped with (tests move it).
var nowFn = time.Now

// IsTempName reports whether name (a base name) is one of the temp names here: a link
// being swapped or removed, or a local file Delete (Locally) set aside. Scans, listings and
// imports never take one for a video.
func IsTempName(name string) bool {
	for _, p := range []string{tempLinkPrefix, tempUnlinkPrefix, tempXchgPrefix, tempOffloadPrefix} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// IsAsideName reports whether name is where Delete (Locally) or a fallback exchange can
// leave a local file for a moment (the offload and exchange temp names).
func IsAsideName(name string) bool {
	return strings.HasPrefix(name, tempOffloadPrefix) || strings.HasPrefix(name, tempXchgPrefix)
}

// parseTemp reads a temp name: when it was made, and the library name it belongs to.
func parseTemp(name string) (time.Time, string, bool) {
	var rest string
	switch {
	case strings.HasPrefix(name, tempLinkPrefix):
		rest = name[len(tempLinkPrefix):]
	case strings.HasPrefix(name, tempUnlinkPrefix):
		rest = name[len(tempUnlinkPrefix):]
	case strings.HasPrefix(name, tempXchgPrefix):
		rest = name[len(tempXchgPrefix):]
	case strings.HasPrefix(name, tempOffloadPrefix):
		// A Delete (Locally)'s link made but never swapped in (offload.go). Only a link is
		// ever swept: the local file an interrupted swap left at this name is a regular file,
		// which SweepTemps never touches (the debrid service's recovery puts it back).
		rest = name[len(tempOffloadPrefix):]
	default:
		return time.Time{}, "", false
	}
	stamp, base, ok := strings.Cut(rest, "-")
	if !ok || base == "" {
		return time.Time{}, "", false
	}
	ns, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return time.Time{}, "", false
	}
	return time.Unix(0, ns), base, true
}

// SweepTemps removes a crash's leftovers in dir: our temp links (.arrmada-link-*,
// .arrmada-unlink-*) made more than maxAge ago (by the time in their name) that point into
// a mount. Each is removed under the lock of the library path it belongs to, so a link an
// import has set aside right now is never touched. Nothing else is.
func SweepTemps(dir string, maxAge time.Duration) int {
	es, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range es {
		name := e.Name()
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		made, base, ok := parseTemp(name)
		if !ok || nowFn().Sub(made) < maxAge {
			continue
		}
		p := filepath.Join(dir, name)
		if _, ok := Target(p); !ok {
			continue
		}
		unlock := Lock(filepath.Join(dir, base))
		if _, err := os.Lstat(p); err == nil && removeOurLink(p) == nil {
			n++
		}
		unlock()
	}
	return n
}
