// Package debridpath tells the rest of Arrmada which paths are TorBox's (debrid,
// docs/roadmap/DEBRID.md): the two read-only mounts, and library symlinks that point into
// them. It has no dependencies, so the importer, the scans, Convert and Subtitles can all
// ask it without importing the debrid service.
//
// While debrid is Off nothing is set, and every function here answers as if debrid didn't
// exist: Under and IsLink are false, Stat is os.Stat, Missing is false. So with the switch
// Off every caller behaves exactly as it did before debrid.
//
// The debrid service sets the roots when the switch goes On or Paused (and at boot when it
// already is) and clears them on Off.
package debridpath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Roots are the two mounts: Arrmada's own WebDAV (instant, needs Arrmada) and TorBox's
// (independent of Arrmada, ~15 min behind).
type Roots struct {
	Arrmada string
	TorBox  string
}

// The defaults, as the setup docs mount them in every container.
const (
	DefaultArrmada = "/mnt/debrid/arrmada"
	DefaultTorBox  = "/mnt/debrid/torbox"
)

var cur atomic.Pointer[Roots]

// Set marks debrid as in use with these mounts. Empty roots are ignored; both empty is Clear.
func Set(r Roots) {
	r.Arrmada, r.TorBox = cleanRoot(r.Arrmada), cleanRoot(r.TorBox)
	if r.Arrmada == "" && r.TorBox == "" {
		Clear()
		return
	}
	cur.Store(&r)
}

// Clear is debrid Off: nothing is a debrid path.
func Clear() { cur.Store(nil) }

// Current is the mounts in use, and whether debrid is in use at all.
func Current() (Roots, bool) {
	r := cur.Load()
	if r == nil {
		return Roots{}, false
	}
	return *r, true
}

// Active reports whether debrid is in use (On or Paused).
func Active() bool { return cur.Load() != nil }

func cleanRoot(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if p == string(filepath.Separator) || p == "." {
		return "" // a root of / would make every path TorBox's
	}
	return p
}

// within reports whether p is root or inside it.
func within(p, root string) bool {
	if root == "" {
		return false
	}
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

// Within reports whether p is inside one of r's mounts (whatever is set right now).
func Within(p string, r Roots) bool {
	if p == "" {
		return false
	}
	p = filepath.Clean(p)
	return within(p, cleanRoot(r.Arrmada)) || within(p, cleanRoot(r.TorBox))
}

// Under reports whether p is inside one of the mounts.
func Under(p string) bool {
	r := cur.Load()
	if r == nil || p == "" {
		return false
	}
	p = filepath.Clean(p)
	return within(p, r.Arrmada) || within(p, r.TorBox)
}

// UnderArrmada and UnderTorBox say which mount p is in.
func UnderArrmada(p string) bool {
	r := cur.Load()
	return r != nil && p != "" && within(filepath.Clean(p), r.Arrmada)
}

// UnderTorBox reports whether p is inside TorBox's own mount.
func UnderTorBox(p string) bool {
	r := cur.Load()
	return r != nil && p != "" && within(filepath.Clean(p), r.TorBox)
}

// Target is where the symlink at p points, when p is a symlink into a mount. A relative
// link is read against p's folder.
func Target(p string) (string, bool) {
	if !Active() || p == "" {
		return "", false
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		return "", false
	}
	t, err := os.Readlink(p)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(t) {
		t = filepath.Join(filepath.Dir(p), t)
	}
	t = filepath.Clean(t)
	if !Under(t) {
		return "", false
	}
	return t, true
}

// IsLink reports whether p is a library symlink into a mount: a debrid-backed file.
func IsLink(p string) bool {
	_, ok := Target(p)
	return ok
}

// IsDebrid reports whether p is TorBox's in any way: inside a mount, or a link into one.
// Anything that would read a whole file, copy or hardlink it skips such a path.
func IsDebrid(p string) bool { return Under(p) || IsLink(p) }

// ErrMissing is a debrid-backed file whose link points at nothing right now: the mount is
// down, TorBox lost the item, or the repoint hasn't caught up. It is NOT fs.ErrNotExist on
// purpose: the file isn't deleted, it's TorBox's (the keeper's) problem, so nothing may
// clear the record, search for a replacement or repair the library because of it.
var ErrMissing = errors.New("served from TorBox, but the file can't be reached right now")

// Missing reports whether p is a debrid link whose target can't be found.
func Missing(p string) bool {
	if _, ok := Target(p); !ok {
		return false
	}
	_, err := os.Stat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// Stat is os.Stat (it follows links), except that a debrid link whose target can't be
// found answers ErrMissing rather than "no such file".
func Stat(p string) (fs.FileInfo, error) {
	fi, err := os.Stat(p)
	if err != nil && errors.Is(err, fs.ErrNotExist) && Active() && IsLink(p) {
		return nil, fmt.Errorf("%s: %w", filepath.Base(p), ErrMissing)
	}
	return fi, err
}

// ErrSource is an import asked to hardlink or copy a file that lives on TorBox: that would
// pull the whole file over the network into the library.
var ErrSource = errors.New("won't copy or hardlink a file served from TorBox")

// unlinkHook is told about every debrid link a delete removed (RemoveLink).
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

// RemoveLink deletes p when it is a debrid link, and reports whether it was one. Only the
// link goes: nothing under the mounts is touched (they're read-only anyway), and a regular
// file is never removed. The link is first renamed aside and looked at again, so a real
// file that took its place in between is put back rather than deleted.
//
// A delete of a debrid-backed file comes here instead of the recycle bin (there's nothing
// local to keep).
func RemoveLink(p string) (bool, error) {
	target, ok := Target(p)
	if !ok {
		return false, nil
	}
	aside := filepath.Join(filepath.Dir(p), ".arrmada-unlink-"+filepath.Base(p))
	if err := os.Rename(p, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		return true, err
	}
	fi, err := os.Lstat(aside)
	if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		// Not the link any more: put back whatever it is, untouched.
		if rerr := os.Rename(aside, p); rerr != nil {
			return true, fmt.Errorf("a file took the link's place while it was deleted, and couldn't be put back at %s: %w", p, rerr)
		}
		return false, nil
	}
	if err := os.Remove(aside); err != nil {
		_ = os.Rename(aside, p)
		return true, err
	}
	if h := unlinkHook.Load(); h != nil {
		(*h)(p, target)
	}
	return true, nil
}

// SwapLink points the symlink at p to target atomically: a new link is made beside it and
// renamed over it, so p is never missing. p must not exist or be a symlink already: a
// regular file (or anything else) at p is refused, never replaced.
func SwapLink(p, target string) error {
	if fi, err := os.Lstat(p); err == nil && fi.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s is a real file, not a link: %w", filepath.Base(p), fs.ErrExist)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp := filepath.Join(filepath.Dir(p), fmt.Sprintf(".arrmada-link-%d-%s", os.Getpid(), filepath.Base(p)))
	_ = os.Remove(tmp) // a leftover of a crash: only ever one of our own links
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	// Looked at once more right before the rename: a real file that appeared since is kept.
	if fi, err := os.Lstat(p); err == nil && fi.Mode()&fs.ModeSymlink == 0 {
		_ = os.Remove(tmp)
		return fmt.Errorf("%s is a real file, not a link: %w", filepath.Base(p), fs.ErrExist)
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
