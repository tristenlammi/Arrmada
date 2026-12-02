package debridpath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The fallback exchange's middle step: a file that lands at the path between "the old one
// aside" and "the new one in" is never replaced, and what was moved aside stays findable.
// Deterministic: the seam puts the file there at exactly that moment.
func TestFallbackExchangeNeverReplacesAFileThatLandsMidway(t *testing.T) {
	_, lib := setRoots(t)
	a, b := filepath.Join(lib, "a"), filepath.Join(lib, "b")
	write(t, a, 1)
	write(t, b, 2)
	midExchange = func(p string) { write(t, p, 3) }
	defer func() { midExchange = nil }()
	err := exchangeFallback(a, b)
	if err == nil {
		t.Fatal("the exchange claimed success over a file that landed midway")
	}
	if fi, err := os.Lstat(b); err != nil || fi.Size() != 3 {
		t.Fatalf("the file that landed was replaced: %v %v", fi, err)
	}
	if fi, err := os.Lstat(a); err != nil || fi.Size() != 1 {
		t.Fatalf("the incoming file went: %v %v", fi, err)
	}
	// The old b is kept under the temp name the error names, never deleted.
	es, _ := os.ReadDir(lib)
	kept := false
	for _, e := range es {
		if fi, _ := e.Info(); fi != nil && fi.Size() == 2 {
			kept = true
		}
	}
	if !kept {
		t.Fatal("what was at the path before was lost")
	}
}

// The plain fallback exchange swaps both ways.
func TestFallbackExchangeSwaps(t *testing.T) {
	_, lib := setRoots(t)
	a, b := filepath.Join(lib, "a"), filepath.Join(lib, "b")
	write(t, a, 1)
	write(t, b, 2)
	if err := exchangeFallback(a, b); err != nil {
		t.Fatal(err)
	}
	fa, _ := os.Lstat(a)
	fb, _ := os.Lstat(b)
	if fa.Size() != 2 || fb.Size() != 1 {
		t.Fatalf("sizes after the exchange: a=%d b=%d", fa.Size(), fb.Size())
	}
	leftovers(t, lib)
}

// On a filesystem without hard links the no-replace fallback checks then renames, and still
// never replaces anything.
func TestNoReplaceWithoutHardLinks(t *testing.T) {
	_, lib := setRoots(t)
	for _, e := range []error{syscall.EPERM, syscall.EXDEV, syscall.EOPNOTSUPP} {
		linkFn = func(string, string) error { return &os.LinkError{Op: "link", Err: e} }
		a, b := filepath.Join(lib, "a"), filepath.Join(lib, "b")
		write(t, a, 1)
		_ = os.Remove(b)
		if err := noReplaceFallback(a, b); err != nil {
			t.Fatalf("%v: %v", e, err)
		}
		if fi, err := os.Lstat(b); err != nil || fi.Size() != 1 {
			t.Fatalf("%v: not moved", e)
		}
		if _, err := os.Lstat(a); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%v: the source stayed", e)
		}
		write(t, a, 5)
		if err := noReplaceFallback(a, b); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("%v: over an existing file: %v", e, err)
		}
		if fi, _ := os.Lstat(b); fi.Size() != 1 {
			t.Fatalf("%v: replaced the existing file", e)
		}
		_ = os.Remove(a)
	}
	linkFn = os.Link
	// And every link change through it, end to end.
	forceFallback(t)
	linkFn = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	defer func() { linkFn = os.Link }()
	TestFallbacks(t)
}
