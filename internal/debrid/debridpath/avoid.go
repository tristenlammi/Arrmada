package debridpath

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// DefaultBase is the folder the setup docs mount both TorBox mounts under. A link into it
// is treated as TorBox's even before the debrid service has set its roots (at boot) and
// while the switch is Off: background readers must never wander into a FUSE mount.
const DefaultBase = "/mnt/debrid"

// maxHops bounds how many links SkipRead follows (a loop, or a silly chain).
const maxHops = 8

var (
	seenMu sync.Mutex
	// seen is every pair of roots Set was ever given in this run: a mount the switch was
	// turned Off on is still mounted until the owner unmounts it.
	seen []Roots
	// fallback is DefaultBase; a var so tests can point it at a temp folder.
	fallback = []string{DefaultBase}
)

func remember(r Roots) {
	seenMu.Lock()
	defer seenMu.Unlock()
	for _, s := range seen {
		if s == r {
			return
		}
	}
	seen = append(seen, r)
}

// avoidRoots is every folder a background reader must keep out of: the mounts in use, any
// mounts set earlier in this run, and the default base.
func avoidRoots() []string {
	var out []string
	add := func(p string) {
		if p = cleanRoot(p); p != "" {
			out = append(out, p)
		}
	}
	if r := cur.Load(); r != nil {
		add(r.Arrmada)
		add(r.TorBox)
	}
	seenMu.Lock()
	for _, r := range seen {
		add(r.Arrmada)
		add(r.TorBox)
	}
	for _, f := range fallback {
		add(filepath.FromSlash(f))
	}
	seenMu.Unlock()
	return out
}

func inAny(p string, roots []string) bool {
	for _, r := range roots {
		if within(p, r) {
			return true
		}
	}
	return false
}

// SkipRead reports whether a background job that reads files (ffprobe, ffmpeg, hashing, a
// whole-library sweep) must leave p alone: p is inside a TorBox mount, or is a link that
// leads into one. It never touches anything inside a mount: links are followed with
// Lstat/Readlink one hop at a time, and the walk stops as soon as a hop points into a
// mount, so a stalled mount can't hang the check itself.
//
// Unlike IsDebrid it doesn't depend on the switch: it also answers for the default mount
// base (/mnt/debrid) and for mounts set earlier in this run, so a sweep that starts before
// the debrid service has set its roots at boot still skips a served film.
//
// Only the debrid code's own deliberate checks (Delete (Locally)'s comparison, the
// picker, the keeper) may read a mount path; they go through toolrun.AllowServed.
func SkipRead(p string) bool {
	if p == "" {
		return false
	}
	roots := avoidRoots()
	if len(roots) == 0 {
		return false
	}
	cur := filepath.Clean(p)
	for range maxHops {
		if inAny(cur, roots) {
			return true
		}
		fi, err := os.Lstat(cur)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			return false
		}
		t, err := os.Readlink(cur)
		if err != nil {
			return false
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(cur), t)
		}
		cur = filepath.Clean(t)
	}
	return inAny(cur, roots)
}

// SetFallbackForTest points the default mount base at dir and returns what puts it back.
// For tests in other packages, which can't mount anything at /mnt/debrid.
func SetFallbackForTest(dir string) (restore func()) {
	seenMu.Lock()
	old := fallback
	fallback = []string{filepath.ToSlash(dir)}
	seenMu.Unlock()
	return func() {
		seenMu.Lock()
		fallback = old
		seenMu.Unlock()
	}
}
