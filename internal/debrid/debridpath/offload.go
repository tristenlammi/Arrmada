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

// Delete (Locally): swapping a local library file for a TorBox link at the same path, and
// back. This is the only place a local media file is ever moved out of its library path in
// favour of TorBox, and only for an admin's explicit Delete (Locally) (internal/debrid,
// offload.go). Every step is checked, and every function here leaves the local file's bytes
// exactly as they were: it is only ever renamed (in its own folder), never written,
// truncated or removed. Removing it is the normal delete's job, afterwards.
//
// The order:
//  1. MakeOffloadLink: the link at a temp name beside the file
//     (".arrmada-offload-<unix ns>-<name>"), so it can be probed before anything changes.
//  2. SwapInLink: an atomic exchange of the two names, then a check that what came out is
//     the very file that was looked at (same inode). Anything else is exchanged straight back.
//     Afterwards the library path is the link and the local file sits at the temp name.
//  3. The normal delete takes the local file from the temp name (recorded as coming from
//     the library path), or SwapBack puts it back if anything after the swap failed.
//
// The caller holds Lock(p) throughout.

const tempOffloadPrefix = ".arrmada-offload-"

// ErrChanged is a swap whose file changed while it was being swapped (another file was put
// at the path, or the link at the temp name was replaced): nothing was changed.
var ErrChanged = errors.New("the file changed while it was being swapped; nothing was changed")

// MakeOffloadLink makes a symlink to target at a fresh offload temp name beside p and
// returns the name. Nothing at p is touched. The caller holds Lock(p).
func MakeOffloadLink(p, target string) (string, error) {
	tmp := tempName(tempOffloadPrefix, p)
	if err := os.Symlink(target, tmp); err != nil {
		return "", err
	}
	return tmp, nil
}

// RemoveOffloadLink removes a link MakeOffloadLink made, and only while it's still a
// symlink (never a file). The caller holds Lock(p).
func RemoveOffloadLink(tmp string) error { return removeOurLink(tmp) }

// SwapInLink exchanges the regular file at p with the link at tmp (a symlink to target)
// atomically. p must be a regular file that is the same file as want (os.SameFile: the file
// the caller checked and probed), and tmp a symlink to target. After the exchange it checks
// that what came out at tmp is that same file; if not (something replaced it in the last
// instant) it exchanges straight back and answers ErrChanged. On success p is the link and
// the local file is at tmp, its bytes untouched. The caller holds Lock(p).
func SwapInLink(p, tmp, target string, want fs.FileInfo) error {
	if err := expectFile(p, want); err != nil {
		return err
	}
	if err := expectLink(tmp, target); err != nil {
		return fmt.Errorf("the temp link changed: %w", ErrChanged)
	}
	if h := beforeSwapIn.Load(); h != nil {
		(*h)(p)
	}
	if err := exchange(tmp, p); err != nil {
		return err
	}
	// Both sides are checked: the link must now be at p, the very file at tmp.
	if err := expectFile(tmp, want); err != nil {
		if xerr := exchange(tmp, p); xerr != nil {
			return fmt.Errorf("%s changed during a swap and couldn't be put back (it's at %s): %w", p, tmp, xerr)
		}
		return fmt.Errorf("%s: %w", filepath.Base(p), ErrChanged)
	}
	if err := expectLink(p, target); err != nil {
		if xerr := exchange(tmp, p); xerr != nil {
			return fmt.Errorf("%s changed during a swap and couldn't be put back (it's at %s): %w", p, tmp, xerr)
		}
		return fmt.Errorf("%s: %w", filepath.Base(p), ErrChanged)
	}
	return nil
}

// SwapBack undoes SwapInLink: the local file at aside goes back to p and the link that was
// at p is removed. p must still be a symlink to target and aside a regular file of size
// bytes (and the same file as want when want isn't nil); otherwise nothing is changed and
// the error says why. With nothing at p any more (the link was deleted meanwhile) the file
// is renamed back without replacing anything. The caller holds Lock(p).
func SwapBack(p, aside, target string, size int64, want fs.FileInfo) error {
	fi, err := os.Lstat(aside)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() != size || (want != nil && !SameFile(fi, want)) {
		return fmt.Errorf("%s isn't the local file any more: %w", aside, ErrChanged)
	}
	switch li, err := os.Lstat(p); {
	case errors.Is(err, fs.ErrNotExist):
		return renameNoReplace(aside, p)
	case err != nil:
		return err
	case li.Mode()&fs.ModeSymlink == 0:
		return fmt.Errorf("a real file is at %s now; the local file stays at %s: %w", p, aside, fs.ErrExist)
	}
	if err := expectLink(p, target); err != nil {
		return err
	}
	if err := exchange(aside, p); err != nil {
		return err
	}
	// Both sides are checked: the file must be at p now, and what came out at aside must be
	// the very link (a file put at p in the last instant is exchanged straight back). Only a
	// link is removed, never a file.
	if err := expectFile(p, fi); err != nil {
		if xerr := exchange(aside, p); xerr != nil {
			return fmt.Errorf("%s changed while being put back (the local file is at %s): %w", p, aside, xerr)
		}
		return err
	}
	if err := expectLink(aside, target); err != nil {
		if xerr := exchange(aside, p); xerr != nil {
			return fmt.Errorf("%s changed while being put back (the local file is at %s): %w", p, p, xerr)
		}
		return fmt.Errorf("%s: %w", filepath.Base(p), ErrChanged)
	}
	return removeOurLink(aside)
}

// expectFile checks that p is a regular file and, when want isn't nil, the same file.
func expectFile(p string, want fs.FileInfo) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a regular file: %w", filepath.Base(p), ErrChanged)
	}
	if want != nil && !SameFile(fi, want) {
		return fmt.Errorf("%s is another file now: %w", filepath.Base(p), ErrChanged)
	}
	return nil
}

// SameFile reports whether a and b are the same unchanged file: the same inode, size and
// modification time (an inode reused by a new file, or a file rewritten in place, isn't).
func SameFile(a, b fs.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// beforeSwapIn runs in SwapInLink right before the exchange (tests: a file is replaced at
// that instant).
var beforeSwapIn atomic.Pointer[func(p string)]

// SetSwapInHookForTest makes fn run inside SwapInLink right before the exchange; restore
// removes it. Tests only.
func SetSwapInHookForTest(fn func(p string)) (restore func()) {
	beforeSwapIn.Store(&fn)
	return func() { beforeSwapIn.Store(nil) }
}

// FindAside looks in p's folder for the local file an interrupted Delete (Locally) left
// aside: a regular file of size bytes at aside itself, or at a fallback exchange's temp
// name for p (".arrmada-xchg-*-<name>", left by a crash in the middle of a non-atomic
// exchange). "" when there's none.
func FindAside(p, aside string, size int64) string {
	found, _ := FindAsideChecked(p, aside, size)
	return found
}

// ErrAsideUnknown is FindAsideChecked unable to look (the folder or a candidate couldn't
// be read): "" then means "don't know", never "the original is nowhere".
var ErrAsideUnknown = errors.New("couldn't look beside the file for the original")

// readDir is os.ReadDir (tests make it fail).
var readDir = os.ReadDir

// SetReadDirFaultForTest makes FindAsideChecked's folder read fail; restore puts it back.
// Tests only.
func SetReadDirFaultForTest(err error) (restore func()) {
	readDir = func(string) ([]os.DirEntry, error) { return nil, err }
	return func() { readDir = os.ReadDir }
}

// FindAsideChecked is FindAside that says when it couldn't look: a folder it can't read,
// or a candidate it can't stat (anything but "not there") answers ErrAsideUnknown.
func FindAsideChecked(p, aside string, size int64) (string, error) {
	fi, err := os.Lstat(aside)
	switch {
	case err == nil && fi.Mode().IsRegular() && fi.Size() == size:
		return aside, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("%w: %v", ErrAsideUnknown, err)
	}
	es, err := readDir(filepath.Dir(p))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAsideUnknown, err)
	}
	base := filepath.Base(p)
	for _, e := range es {
		name := e.Name()
		if !strings.HasPrefix(name, tempXchgPrefix) {
			continue
		}
		if _, b, ok := parseTemp(name); !ok || b != base {
			continue
		}
		c := filepath.Join(filepath.Dir(p), name)
		fi, err := os.Lstat(c)
		switch {
		case err == nil && fi.Mode().IsRegular() && fi.Size() == size:
			return c, nil
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return "", fmt.Errorf("%w: %v", ErrAsideUnknown, err)
		}
	}
	return "", nil
}

// PutBack is crash recovery's SwapBack, when the process that did the swap is gone: the
// local file at aside goes back to p. With a debrid link at p (pointing into a mount: the
// repoint may have moved it since) it's exchanged in and the link removed; with nothing at
// p it's renamed there; with anything else at p nothing is changed (fs.ErrExist). The
// caller holds Lock(p).
func PutBack(p, aside string, size int64) error {
	li, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return SwapBack(p, aside, "", size, nil)
	case err != nil:
		return err
	case li.Mode()&fs.ModeSymlink == 0:
		return fmt.Errorf("a real file is at %s; the local file stays at %s: %w", p, aside, fs.ErrExist)
	}
	t, ok := Target(p)
	if !ok {
		return fmt.Errorf("a link to something other than TorBox is at %s; the local file stays at %s: %w", p, aside, fs.ErrExist)
	}
	return SwapBack(p, aside, t, size, nil)
}

// Delete (Locally) onto another release whose library name differs from the local file's
// (internal/debrid, offload_equiv.go). Then there is no exchange: the link is made at a
// temp name beside its new path, placed there without replacing anything, recorded, and
// only then is the local file set aside beside its own path and deleted the normal way.
// The caller holds Lock on both paths.

// AsideName is a fresh offload temp name beside p, for setting p's file aside.
func AsideName(p string) string { return tempName(tempOffloadPrefix, p) }

// PlaceLink renames the link at tmp (a symlink to target) to p, never over anything: a
// taken p answers an fs.ErrExist error and nothing changes. Afterwards it checks that p is
// that link.
func PlaceLink(p, tmp, target string) error {
	if err := expectLink(tmp, target); err != nil {
		return fmt.Errorf("the temp link changed: %w", ErrChanged)
	}
	if _, err := os.Lstat(p); err == nil {
		return fmt.Errorf("%s: %w", filepath.Base(p), fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := renameNoReplace(tmp, p); err != nil {
		return err
	}
	if err := expectLink(p, target); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(p), ErrChanged)
	}
	return nil
}

// SetAside renames the regular file at p, which must be the same file as want, to aside
// (beside it), never over anything, and checks that what moved is that file; anything else
// is renamed straight back (ErrChanged). The bytes are never touched.
func SetAside(p, aside string, want fs.FileInfo) error {
	if err := expectFile(p, want); err != nil {
		return err
	}
	if filepath.Dir(p) != filepath.Dir(aside) || !IsAsideName(filepath.Base(aside)) {
		return fmt.Errorf("%s isn't a temp name beside %s", aside, p)
	}
	if err := renameNoReplace(p, aside); err != nil {
		return err
	}
	if err := expectFile(aside, want); err != nil {
		if xerr := renameNoReplace(aside, p); xerr != nil {
			return fmt.Errorf("%s changed while being set aside and couldn't be put back (it's at %s): %w", p, aside, xerr)
		}
		return fmt.Errorf("%s: %w", filepath.Base(p), ErrChanged)
	}
	return nil
}

// RemovePlacedLink removes the debrid link at p (one PlaceLink made, maybe pointed at
// TorBox's own mount since). Only a symlink into a mount goes; nothing at p is fine; a
// file, a folder or any other link is left and answered with an error.
func RemovePlacedLink(p string) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s isn't a link: %w", filepath.Base(p), fs.ErrExist)
	}
	if _, ok := Target(p); !ok {
		return fmt.Errorf("%s isn't a TorBox link: %w", filepath.Base(p), fs.ErrExist)
	}
	return os.Remove(p)
}
