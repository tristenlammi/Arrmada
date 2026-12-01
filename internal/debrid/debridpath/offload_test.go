package debridpath

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The Delete (Locally) primitives: the swap is checked both ways, the way back never
// replaces a real file, and the sweep of temp names never removes a local file left under
// one. Also through the fallbacks.
func TestOffloadSwap(t *testing.T)         { offloadSwap(t) }
func TestOffloadSwapFallback(t *testing.T) { forceFallback(t); offloadSwap(t) }

func offloadSwap(t *testing.T) {
	r, lib := setRoots(t)
	target := filepath.Join(r.Arrmada, "1", "Film.mkv")
	write(t, target, 10)
	p := filepath.Join(lib, "Film.mkv")
	if err := os.WriteFile(p, []byte("local file"), 0o644); err != nil {
		t.Fatal(err)
	}
	want, _ := os.Lstat(p)
	// One goroutine here, so no lock is taken: SweepTemps takes the path's lock itself.
	tmp, err := MakeOffloadLink(p, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := SwapInLink(p, tmp, target, want); err != nil {
		t.Fatal(err)
	}
	if !IsLink(p) {
		t.Fatal("no link at the path")
	}
	if b, _ := os.ReadFile(tmp); string(b) != "local file" {
		t.Fatal("the local file isn't at the temp name")
	}
	// The sweep of temp names never removes it, however old.
	if n := SweepTemps(lib, 0); n != 0 {
		t.Fatalf("swept %d", n)
	}
	if err := SwapBack(p, tmp, target, 10, want); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "local file" {
		t.Fatal("the local file isn't back")
	}
	if es, _ := os.ReadDir(lib); len(es) != 1 {
		t.Fatalf("%d entries left in the folder", len(es))
	}

	// Another file at the path: SwapInLink refuses, nothing moves.
	tmp, _ = MakeOffloadLink(p, target)
	other := filepath.Join(lib, "other.mkv")
	if err := os.WriteFile(other, []byte("local file"), 0o644); err != nil {
		t.Fatal(err)
	}
	otherFI, _ := os.Lstat(other)
	if err := SwapInLink(p, tmp, target, otherFI); !errors.Is(err, ErrChanged) {
		t.Fatalf("another file: %v", err)
	}
	if fi, _ := os.Lstat(p); !fi.Mode().IsRegular() {
		t.Fatal("the path changed")
	}
	// The unswapped temp link is swept once old.
	if n := SweepTemps(lib, 0); n != 1 {
		t.Fatalf("swept %d, want the leftover link", n)
	}

	// The way back never replaces a real file at the path.
	if err := SwapBack(p, other, target, int64(len("local file")), nil); err == nil {
		t.Fatal("SwapBack replaced a real file")
	}
	if err := PutBack(p, other, int64(len("local file"))); !errors.Is(err, os.ErrExist) {
		t.Fatalf("PutBack over a real file: %v", err)
	}
}

// FindAside finds a local file left at a fallback exchange's third name.
func TestFindAside(t *testing.T) {
	_, lib := setRoots(t)
	p := filepath.Join(lib, "Film.mkv")
	held := tempName(tempXchgPrefix, p)
	write(t, held, 7)
	if got := FindAside(p, filepath.Join(lib, ".arrmada-offload-1-Film.mkv"), 7); got != held {
		t.Fatalf("found %q, want %q", got, held)
	}
	if got := FindAside(p, "", 8); got != "" {
		t.Fatalf("found %q for another size", got)
	}
	nowFn = func() time.Time { return time.Now().Add(2 * time.Hour) }
	defer func() { nowFn = time.Now }()
	if n := SweepTemps(lib, time.Hour); n != 0 {
		t.Fatalf("the sweep removed %d regular files", n)
	}
}
