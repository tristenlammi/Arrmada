package debridpath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// setRoots makes temp mounts and turns debrid "on" for one test.
func setRoots(t *testing.T) (Roots, string) {
	t.Helper()
	base := t.TempDir()
	r := Roots{Arrmada: filepath.Join(base, "mnt", "arrmada"), TorBox: filepath.Join(base, "mnt", "torbox")}
	for _, d := range []string{r.Arrmada, r.TorBox, filepath.Join(base, "lib")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	Set(r)
	t.Cleanup(func() { Clear(); SetUnlinkHook(nil) })
	return r, filepath.Join(base, "lib")
}

func write(t *testing.T, p string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Off: nothing is a debrid path and Stat is os.Stat, even for a link that would be one.
func TestOffIsAsIfDebridDidNotExist(t *testing.T) {
	r, lib := setRoots(t)
	target := filepath.Join(r.Arrmada, "1", "Film.mkv")
	link := filepath.Join(lib, "Film.mkv")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if !IsLink(link) || !Missing(link) {
		t.Fatal("on: the dangling link should read as a missing debrid file")
	}
	Clear()
	if Active() || Under(target) || IsLink(link) || Missing(link) || IsDebrid(link) {
		t.Fatal("off: something reads as debrid")
	}
	if _, err := Stat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("off: Stat = %v, want os.Stat's not-exist", err)
	}
	if gone, err := RemoveLink(link); gone || err != nil {
		t.Fatalf("off: RemoveLink took it (%v, %v)", gone, err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatal("off: the link was removed")
	}
}

// A dangling debrid link is "missing", never "no such file"; a dangling link elsewhere is.
func TestDanglingDebridLinkIsNotGone(t *testing.T) {
	r, lib := setRoots(t)
	dl := filepath.Join(lib, "Debrid.mkv")
	if err := os.Symlink(filepath.Join(r.TorBox, "gone", "x.mkv"), dl); err != nil {
		t.Fatal(err)
	}
	_, err := Stat(dl)
	if !errors.Is(err, ErrMissing) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("debrid dangling: %v", err)
	}
	other := filepath.Join(lib, "Other.mkv")
	if err := os.Symlink(filepath.Join(lib, "nowhere.mkv"), other); err != nil {
		t.Fatal(err)
	}
	if _, err := Stat(other); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("plain dangling link: %v", err)
	}
	// Reachable: Stat follows it.
	write(t, filepath.Join(r.TorBox, "ok", "x.mkv"), 1234)
	ok := filepath.Join(lib, "Ok.mkv")
	if err := os.Symlink(filepath.Join(r.TorBox, "ok", "x.mkv"), ok); err != nil {
		t.Fatal(err)
	}
	if fi, err := Stat(ok); err != nil || fi.Size() != 1234 {
		t.Fatalf("reachable: %v %v", fi, err)
	}
}

// RemoveLink removes only the link: the target under the mount stays, a regular file is
// never removed, and the hook hears about it.
func TestRemoveLinkOnlyTakesTheLink(t *testing.T) {
	r, lib := setRoots(t)
	target := filepath.Join(r.Arrmada, "7", "Show", "E01.mkv")
	write(t, target, 10)
	link := filepath.Join(lib, "Show - S01E01.mkv")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	var heard []string
	SetUnlinkHook(func(p, tg string) { heard = append(heard, p+"|"+tg) })
	gone, err := RemoveLink(link)
	if !gone || err != nil {
		t.Fatalf("RemoveLink: %v %v", gone, err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("link still there")
	}
	if fi, err := os.Stat(target); err != nil || fi.Size() != 10 {
		t.Fatal("the target under the mount was touched")
	}
	if len(heard) != 1 || heard[0] != link+"|"+target {
		t.Fatalf("hook heard %v", heard)
	}
	// A regular file is never a debrid link.
	real := filepath.Join(lib, "Real.mkv")
	write(t, real, 5)
	if gone, err := RemoveLink(real); gone || err != nil {
		t.Fatalf("regular file: %v %v", gone, err)
	}
	if fi, err := os.Stat(real); err != nil || fi.Size() != 5 {
		t.Fatal("a regular file was removed")
	}
	if len(heard) != 1 {
		t.Fatal("the hook heard a regular file")
	}
}

// SwapLink refuses to replace a regular file, and never leaves the path missing.
func TestSwapLinkIsAtomicAndNeverReplacesAFile(t *testing.T) {
	r, lib := setRoots(t)
	a, b := filepath.Join(r.Arrmada, "a.mkv"), filepath.Join(r.TorBox, "b.mkv")
	write(t, a, 1)
	write(t, b, 2)
	real := filepath.Join(lib, "Real.mkv")
	write(t, real, 3)
	if err := SwapLink(real, b, a); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("swap over a regular file: %v", err)
	}
	if fi, err := os.Lstat(real); err != nil || !fi.Mode().IsRegular() || fi.Size() != 3 {
		t.Fatal("the regular file was changed")
	}

	link := filepath.Join(lib, "Link.mkv")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	// Readers see the link (pointing at one or the other) the whole time.
	var stop atomic.Bool
	var missing atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if _, err := os.Stat(link); err != nil {
					missing.Add(1)
				}
			}
		}()
	}
	for i := 0; i < 500; i++ {
		from, to := b, a
		if i%2 == 0 {
			from, to = a, b
		}
		if err := SwapLink(link, from, to); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
	if n := missing.Load(); n != 0 {
		t.Fatalf("the link was missing %d times during swaps", n)
	}
	if got, _ := os.Readlink(link); got != a {
		t.Fatalf("link ends at %s, want %s", got, a)
	}
	// No temp links are left behind.
	es, _ := os.ReadDir(lib)
	for _, e := range es {
		if e.Name() != "Real.mkv" && e.Name() != "Link.mkv" {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

func TestUnderAndRoots(t *testing.T) {
	Set(Roots{Arrmada: "/mnt/debrid/arrmada/", TorBox: "/mnt/debrid/torbox"})
	t.Cleanup(Clear)
	for p, want := range map[string]bool{
		"/mnt/debrid/arrmada":         true,
		"/mnt/debrid/arrmada/1/a.mkv": true,
		"/mnt/debrid/torbox/x/y.mkv":  true,
		"/mnt/debrid/arrmadax/a.mkv":  false,
		"/mnt/debrid":                 false,
		"/media/movies/Film/Film.mkv": false,
		"/mnt/debrid/torbox/../x.mkv": false,
	} {
		if got := Under(p); got != want {
			t.Errorf("Under(%q) = %v, want %v", p, got, want)
		}
	}
	Set(Roots{Arrmada: "/", TorBox: ""})
	if Active() {
		t.Error("a root of / was taken")
	}
}
