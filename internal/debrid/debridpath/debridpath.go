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
	remember(r)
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
	if errors.Is(err, fs.ErrNotExist) {
		noteMissing(p)
		return true
	}
	return false
}

// Stat is os.Stat (it follows links), except that a debrid link whose target can't be
// found answers ErrMissing rather than "no such file".
func Stat(p string) (fs.FileInfo, error) {
	fi, err := os.Stat(p)
	if err != nil && errors.Is(err, fs.ErrNotExist) && Active() && IsLink(p) {
		noteMissing(p)
		return nil, fmt.Errorf("%s: %w", filepath.Base(p), ErrMissing)
	}
	return fi, err
}

// missingHook hears of every debrid link found pointing at nothing (the debrid service:
// it runs the keeper soon, in case TorBox removed the item). Nil while Off.
var missingHook atomic.Pointer[func(p string)]

// SetMissingHook installs who hears of a dangling debrid link (nil removes it). The hook
// must be cheap and must not block: Stat calls it from scans and sweeps.
func SetMissingHook(fn func(p string)) {
	if fn == nil {
		missingHook.Store(nil)
		return
	}
	missingHook.Store(&fn)
}

func noteMissing(p string) {
	if h := missingHook.Load(); h != nil {
		(*h)(p)
	}
}

// ErrSource is an import asked to hardlink or copy a file that lives on TorBox: that would
// pull the whole file over the network into the library.
var ErrSource = errors.New("won't copy or hardlink a file served from TorBox")
