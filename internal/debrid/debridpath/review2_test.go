package debridpath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The reproduction: an import sets aside a days-old link (a rename keeps the link's own
// time), the sweep runs, and the import's Restore must still find it. The sweep ages temp
// links by the time in their name and takes the library path's lock, so it waits for the
// import and never takes its link.
func TestSweepNeverTakesAnImportsSetAsideLink(t *testing.T) {
	r, lib := setRoots(t)
	old := filepath.Join(r.Arrmada, "1", "e.mkv")
	write(t, old, 1)
	p := filepath.Join(lib, "E.mkv")
	if err := os.Symlink(old, p); err != nil {
		t.Fatal(err)
	}
	_ = lchtimes(p, time.Now().Add(-72*time.Hour)) // a link made days ago: its mtime says nothing
	// Fresh by its name, it isn't even looked at.
	unlock := Lock(p)
	d, err := Detach(p)
	if err != nil || d == nil {
		t.Fatal(d, err)
	}
	if n := sweepWithin(t, lib); n != 0 {
		t.Fatalf("a fresh set-aside link was swept")
	}
	if err := d.Restore(); err != nil {
		t.Fatal(err)
	}
	// Even one whose name says it's old (an import running for hours) is only looked at
	// under the library path's lock, which the import holds.
	nowFn = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	d, err = Detach(p)
	nowFn = time.Now
	if err != nil || d == nil {
		t.Fatal(d, err)
	}
	swept := make(chan int)
	go func() { swept <- SweepTemps(lib, time.Hour) }()
	select {
	case n := <-swept:
		t.Fatalf("the sweep didn't wait for the import's lock (swept %d)", n)
	case <-time.After(200 * time.Millisecond):
	}
	if err := d.Restore(); err != nil {
		t.Fatalf("restore after a sweep: %v", err)
	}
	unlock()
	if n := <-swept; n != 0 {
		t.Fatalf("swept %d", n)
	}
	if got, _ := os.Readlink(p); got != old {
		t.Fatal("the link isn't back")
	}
	// One stamped two hours ago with nobody holding the lock is a crash's leftover.
	nowFn = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	unlock = Lock(p)
	d, _ = Detach(p)
	unlock()
	nowFn = time.Now
	if n := SweepTemps(lib, time.Hour); n != 1 {
		t.Fatalf("a leftover wasn't swept: %d", n)
	}
	_ = d
}

// Detach never takes a link aside over something already at the temp name.
func TestDetachNeverOverwritesTheAsideName(t *testing.T) {
	r, lib := setRoots(t)
	old := filepath.Join(r.Arrmada, "1", "e.mkv")
	write(t, old, 1)
	p := filepath.Join(lib, "E.mkv")
	if err := os.Symlink(old, p); err != nil {
		t.Fatal(err)
	}
	fixed := time.Unix(1_800_000_000, 0)
	nowFn = func() time.Time { return fixed }
	defer func() { nowFn = time.Now }()
	aside := tempName(tempUnlinkPrefix, p)
	write(t, aside, 9) // a real file squats the name
	unlock := Lock(p)
	d, err := Detach(p)
	unlock()
	if d != nil || err == nil {
		t.Fatalf("detach over a file at the aside name: %v %v", d, err)
	}
	if fi, err := os.Lstat(aside); err != nil || !fi.Mode().IsRegular() || fi.Size() != 9 {
		t.Fatal("the file at the aside name was overwritten")
	}
	if _, err := os.Lstat(p); err != nil {
		t.Fatal("the link went")
	}
}

// Every link change works through the fallbacks too (a filesystem that refuses renameat2's
// flags, forced here; off Linux the fallbacks are all there is).
func TestFallbacks(t *testing.T) {
	forceFallback(t)
	r, lib := setRoots(t)
	old, twin := filepath.Join(r.Arrmada, "1", "e.mkv"), filepath.Join(r.TorBox, "e.mkv")
	write(t, old, 1)
	write(t, twin, 1)
	p := filepath.Join(lib, "E.mkv")
	if err := os.Symlink(old, p); err != nil {
		t.Fatal(err)
	}
	// Swap.
	if err := SwapLink(p, old, twin); err != nil {
		t.Fatalf("swap: %v", err)
	}
	if got, _ := os.Readlink(p); got != twin {
		t.Fatalf("after swap: %s", got)
	}
	// A swap over a real file is refused; a deleted link isn't resurrected.
	real := filepath.Join(lib, "Real.mkv")
	write(t, real, 4)
	if err := SwapLink(real, old, twin); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("swap over a real file: %v", err)
	}
	// Detach then Restore, never over something new.
	unlock := Lock(p)
	d, err := Detach(p)
	if err != nil || d == nil {
		t.Fatal(d, err)
	}
	if err := d.Restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
	d, _ = Detach(p)
	write(t, p, 3) // an import placed a file
	if err := d.Restore(); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("restore over a file: %v", err)
	}
	if fi, _ := os.Lstat(p); !fi.Mode().IsRegular() || fi.Size() != 3 {
		t.Fatal("restore overwrote the file")
	}
	unlock()
	_ = d.Done()
	// Remove.
	q := filepath.Join(lib, "Q.mkv")
	if err := os.Symlink(old, q); err != nil {
		t.Fatal(err)
	}
	if gone, err := RemoveLink(q); !gone || err != nil {
		t.Fatalf("remove: %v %v", gone, err)
	}
	if _, err := os.Lstat(q); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("link still there")
	}
	if fi, _ := os.Stat(old); fi == nil {
		t.Fatal("the mount's file went")
	}
	leftovers(t, lib)
}

// sweepWithin runs SweepTemps but fails (instead of hanging) if it blocks: a fresh temp
// link must be passed over without waiting for its path's lock.
func sweepWithin(t *testing.T, dir string) int {
	t.Helper()
	done := make(chan int, 1)
	go func() { done <- SweepTemps(dir, time.Hour) }()
	select {
	case n := <-done:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep blocked on a fresh temp link")
		return -1
	}
}
