package debridpath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// An import replacing a link with a local file (Detach, place, Done, under the path's
// lock) racing a repoint's swap of the same link: the local file always wins, and is never
// replaced by a link. Before the lock and the checked swap, the repoint's rename could
// land after the import's placement and silently replace the file.
func TestImportAndRepointRace(t *testing.T) { importRepointRace(t) }

// The same through the fallbacks (a filesystem that refuses renameat2's flags).
func TestImportAndRepointRaceFallback(t *testing.T) { forceFallback(t); importRepointRace(t) }

func importRepointRace(t *testing.T) {
	r, lib := setRoots(t)
	old, twin := filepath.Join(r.Arrmada, "1", "e.mkv"), filepath.Join(r.TorBox, "e.mkv")
	write(t, old, 1)
	write(t, twin, 1)
	for i := 0; i < 300; i++ {
		p := filepath.Join(lib, fmt.Sprintf("E%03d.mkv", i))
		if err := os.Symlink(old, p); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { // the import
			defer wg.Done()
			unlock := Lock(p)
			defer unlock()
			d, err := Detach(p)
			if err != nil || d == nil {
				t.Errorf("detach: %v %v", d, err)
				return
			}
			tmp := p + ".part"
			if err := os.WriteFile(tmp, []byte("local"), 0o644); err != nil {
				t.Error(err)
				return
			}
			if err := os.Rename(tmp, p); err != nil {
				t.Error(err)
				return
			}
			_ = d.Done()
		}()
		go func() { // the repoint
			defer wg.Done()
			if err := SwapLink(p, old, twin); err != nil && !errors.Is(err, ErrNotLink) && !errors.Is(err, fs.ErrExist) {
				t.Errorf("swap: %v", err)
			}
		}()
		wg.Wait()
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("round %d: the local file was replaced (%v, %v)", i, fi, err)
		}
		if b, _ := os.ReadFile(p); string(b) != "local" {
			t.Fatalf("round %d: the local file's content changed", i)
		}
	}
	leftovers(t, lib)
}

// A writer that doesn't take the lock at all (a file renamed into place by hand) still
// never loses its file to a swap: the exchange is checked and undone.
func TestSwapNeverLosesAFileWithoutTheLock(t *testing.T) { swapNeverLoses(t) }

// The same through the fallbacks: not atomic, but every step is checked, so the file
// still always survives.
func TestSwapNeverLosesAFileFallback(t *testing.T) { forceFallback(t); swapNeverLoses(t) }

func swapNeverLoses(t *testing.T) {
	r, lib := setRoots(t)
	old, twin := filepath.Join(r.Arrmada, "1", "e.mkv"), filepath.Join(r.TorBox, "e.mkv")
	write(t, old, 1)
	write(t, twin, 1)
	for i := 0; i < 300; i++ {
		p := filepath.Join(lib, fmt.Sprintf("F%03d.mkv", i))
		if err := os.Symlink(old, p); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(lib, fmt.Sprintf("src%03d", i))
		write(t, src, 7)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := os.Rename(src, p); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			_ = SwapLinkLocked(p, old, twin) // deliberately no lock: only the exchange's check protects
		}()
		wg.Wait()
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != 7 {
			t.Fatalf("round %d: the file at the path is gone or replaced (%v, %v)", i, fi, err)
		}
	}
	leftovers(t, lib)
}

// A link deleted between the repoint's look and its swap is not brought back.
func TestSwapNeverResurrectsADeletedLink(t *testing.T) { neverResurrects(t) }

func TestSwapNeverResurrectsADeletedLinkFallback(t *testing.T) {
	forceFallback(t)
	neverResurrects(t)
}

func neverResurrects(t *testing.T) {
	r, lib := setRoots(t)
	old, twin := filepath.Join(r.Arrmada, "1", "e.mkv"), filepath.Join(r.TorBox, "e.mkv")
	write(t, old, 1)
	write(t, twin, 1)
	p := filepath.Join(lib, "E.mkv")
	if err := os.Symlink(old, p); err != nil {
		t.Fatal(err)
	}
	if gone, err := RemoveLink(p); !gone || err != nil {
		t.Fatal(gone, err)
	}
	if err := SwapLink(p, old, twin); !errors.Is(err, ErrNotLink) {
		t.Fatalf("swap of a deleted link: %v", err)
	}
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the deleted link came back")
	}
	// A link pointing somewhere else than expected is left alone too.
	other := filepath.Join(r.Arrmada, "2", "x.mkv")
	if err := os.Symlink(other, p); err != nil {
		t.Fatal(err)
	}
	if err := SwapLink(p, old, twin); !errors.Is(err, ErrNotLink) {
		t.Fatalf("swap of a changed link: %v", err)
	}
	if got, _ := os.Readlink(p); got != other {
		t.Fatalf("a changed link was swapped: %s", got)
	}
}

// Detach finds a real file where the link was in the instant before it takes it aside:
// the file is put back, and the caller hears there was no link.
func TestDetachPutsBackARealFile(t *testing.T) {
	r, lib := setRoots(t)
	old := filepath.Join(r.Arrmada, "1", "e.mkv")
	write(t, old, 1)
	p := filepath.Join(lib, "E.mkv")
	if err := os.Symlink(old, p); err != nil {
		t.Fatal(err)
	}
	restore := SetDetachHookForTest(func(p string) {
		_ = os.Remove(p)
		_ = os.WriteFile(p, []byte("real"), 0o644)
	})
	defer restore()
	unlock := Lock(p)
	d, err := Detach(p)
	unlock()
	if d != nil || err != nil {
		t.Fatalf("detach over a real file: %v %v", d, err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "real" {
		t.Fatal("the real file wasn't put back")
	}
	leftovers(t, lib)
}

// A crash's leftover temp links are swept once they're an hour old; nothing else is.
func TestSweepTemps(t *testing.T) {
	r, lib := setRoots(t)
	old := filepath.Join(r.Arrmada, "1", "e.mkv")
	write(t, old, 1)
	stale := filepath.Join(lib, tempLinkPrefix+"9-E.mkv")
	fresh := filepath.Join(lib, tempUnlinkPrefix+"F.mkv")
	foreign := filepath.Join(lib, tempLinkPrefix+"9-G.mkv")
	realFile := filepath.Join(lib, tempLinkPrefix+"9-H.mkv")
	for _, l := range []string{stale, fresh} {
		if err := os.Symlink(old, l); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(lib, "elsewhere"), foreign); err != nil {
		t.Fatal(err)
	}
	write(t, realFile, 3)
	past := time.Now().Add(-2 * time.Hour)
	for _, l := range []string{stale, foreign, realFile} {
		_ = lchtimes(l, past)
	}
	if n := SweepTemps(lib, time.Hour); n != 1 {
		t.Errorf("swept %d, want 1", n)
	}
	if _, err := os.Lstat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the stale temp link stayed")
	}
	for _, l := range []string{fresh, foreign, realFile} {
		if _, err := os.Lstat(l); err != nil {
			t.Errorf("%s went", filepath.Base(l))
		}
	}
}

// leftovers fails on any temp name left in dir.
func leftovers(t *testing.T, dir string) {
	t.Helper()
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if n := e.Name(); strings.HasPrefix(n, tempLinkPrefix) || strings.HasPrefix(n, tempUnlinkPrefix) {
			t.Errorf("left behind: %s", n)
		}
	}
}
