package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
)

// Phase 4 review fixes: a swap that fails part way on a filesystem without atomic renames,
// files two episodes share, a file replaced in place, a TorBox file two swaps share, and
// recovery's harder cases.

// A fallback rename failing part way leaves the original at a temp name: the journal and
// the record stay until it's back, which here is at once. The file ends at its path, byte
// for byte.
func TestOffloadFallbackFaults(t *testing.T) {
	for _, step := range []string{"remove-after-link", "final-rename"} {
		t.Run(step, func(t *testing.T) {
			defer debridpath.ForceFallbackForTest()()
			o := newOffFixture(t, synthetic(4096, 90))
			restore := debridpath.SetFallbackFaultForTest(step)
			defer restore()
			if _, err := o.s.Offload(context.Background(), o.req()); err == nil {
				t.Fatal("Offload succeeded")
			}
			o.s.WaitCleanup()
			o.assertLocalIntact(t)
		})
	}
}

// A double episode: both episodes record one file. Asking for one alone is refused (the
// other would be left local over a link); asking for both swaps it once for both.
func TestOffloadDoubleEpisode(t *testing.T) {
	o := newOffFixture(t, synthetic(4096, 90))
	ctx := context.Background()
	ep := filepath.Join(o.serveFixture.lib, "tv", "Show", "Season 01", "Show - S01E01-E02.mkv")
	writeBytes(t, ep, o.bytes)
	exec(t, o.s.DB, `UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE id IN (21, 22)`, ep, len(o.bytes))
	exec(t, o.s.DB, `UPDATE episodes SET cache_state = 'exact' WHERE id IN (21, 22)`)
	r := o.req()
	r.LibraryPath, r.Rows = ep, []RowRef{{Kind: RowEpisode, ID: 21}}
	if _, err := o.s.Offload(ctx, r); !errors.Is(err, ErrSharedFile) {
		t.Fatalf("one of two: %v", err)
	}
	if fi, err := os.Lstat(ep); err != nil || !fi.Mode().IsRegular() {
		t.Fatal("the file was touched")
	}
	// The other one not cached exactly: refused too, even asked for together.
	exec(t, o.s.DB, `UPDATE episodes SET cache_state = 'none' WHERE id = 22`)
	r.Rows = []RowRef{{Kind: RowEpisode, ID: 21}, {Kind: RowEpisode, ID: 22}}
	if _, err := o.s.Offload(ctx, r); !errors.Is(err, ErrNotExact) {
		t.Fatalf("one not exact: %v", err)
	}
	exec(t, o.s.DB, `UPDATE episodes SET cache_state = 'exact' WHERE id = 22`)
	if _, err := o.s.Offload(ctx, r); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = o.s.DB.QueryRow(`SELECT COUNT(*) FROM episodes WHERE id IN (21, 22) AND source = 'debrid'`).Scan(&n)
	if n != 2 || !debridpath.IsLink(ep) {
		t.Fatalf("%d episodes served, link %v", n, debridpath.IsLink(ep))
	}
}

// A file rewritten in place just before the swap (the same inode, other bytes): the swap
// sees it isn't the file it probed and puts everything back; nothing is binned.
func TestOffloadFileRewrittenInPlace(t *testing.T) {
	for _, how := range []string{"other size", "same size, other time"} {
		t.Run(how, func(t *testing.T) {
			o := newOffFixture(t, synthetic(4096, 90))
			fresh := synthetic(4000, 90)
			if how != "other size" {
				fresh = synthetic(4096, 90)
			}
			defer debridpath.SetSwapInHookForTest(func(p string) {
				f, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = f.Write(fresh)
				_ = f.Close()
				later := time.Now().Add(time.Hour)
				_ = os.Chtimes(p, later, later)
			})()
			if _, err := o.s.Offload(context.Background(), o.req()); !errors.Is(err, debridpath.ErrChanged) {
				t.Fatalf("rewritten file: %v", err)
			}
			if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, fresh) {
				t.Fatal("the rewritten file isn't at its path")
			}
			if es, _ := os.ReadDir(o.bin); len(es) != 0 {
				t.Errorf("%d entries in the bin", len(es))
			}
		})
	}
}

// Two swaps of one TorBox file (two films, each its own copy): one failing lets go of its
// own hold only, so the other's file is never forgotten under it.
func TestOffloadPendingHeldOnce(t *testing.T) {
	o := newOffFixture(t, synthetic(4096, 90))
	ctx := context.Background()
	other := filepath.Join(o.serveFixture.lib, "tv", "Show", "Season 01", "Show - S01E01.mkv")
	writeBytes(t, other, bytes.Repeat([]byte{0}, len(o.bytes))) // doesn't probe: that swap fails
	exec(t, o.s.DB, `UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE id = 21`, other, len(o.bytes))
	exec(t, o.s.DB, `UPDATE episodes SET cache_state = 'exact' WHERE id = 21`)
	blocked, release := make(chan struct{}), make(chan struct{})
	first := true
	defer SetOffloadStepForTest(func(step string) {
		if step == "linked" && first {
			first = false
			close(blocked)
			<-release
		}
	})()
	done := make(chan error, 1)
	go func() {
		_, err := o.s.Offload(ctx, o.req()) // the film: held at "linked"
		done <- err
	}()
	<-blocked
	r := o.req()
	r.LibraryPath, r.Rows = other, []RowRef{{Kind: RowEpisode, ID: 21}}
	if _, err := o.s.Offload(ctx, r); !errors.Is(err, ErrProbe) {
		t.Fatalf("the failing swap: %v", err)
	}
	var fid int64
	_ = o.s.DB.QueryRow(`SELECT id FROM debrid_files`).Scan(&fid)
	if fid == 0 || !o.s.isPending(fid) {
		t.Fatal("the other swap's file isn't held any more")
	}
	o.s.pruneOrphans(ctx)
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the film's swap: %v", err)
	}
	if !debridpath.IsLink(o.lib) {
		t.Fatal("the film wasn't swapped")
	}
}

// Recovery: a swap back that stopped after linking the file back (both names the same
// file) just drops the extra name; and when another file took the path, the set-aside
// original goes the normal way (the bin), as the admin asked. An entry not naming one of
// Arrmada's temp names beside its path is never acted on.
func TestOffloadRecoveryHardCases(t *testing.T) {
	ctx := context.Background()
	t.Run("both names one file", func(t *testing.T) {
		o := newOffFixture(t, synthetic(4096, 90))
		aside := filepath.Join(filepath.Dir(o.lib), fmt.Sprintf(".arrmada-offload-%d-%s", time.Now().UnixNano(), filepath.Base(o.lib)))
		if err := os.Link(o.lib, aside); err != nil {
			t.Fatal(err)
		}
		e := journalEntry{Path: o.lib, Aside: aside, Target: "/x", Size: int64(len(o.bytes)), Rows: []RowRef{{Kind: RowMovie, ID: 1}}}
		if err := o.s.journal(ctx, &e); err != nil {
			t.Fatal(err)
		}
		o.s.RecoverOffloads(ctx)
		o.assertLocalIntact(t)
	})
	t.Run("another file at the path", func(t *testing.T) {
		o := newOffFixture(t, synthetic(4096, 90))
		o.s.RemoveLocal = func(aside, orig string) error {
			_, err := library.RemoveToBinAs(library.SingleBin(o.bin), aside, orig)
			return err
		}
		aside := filepath.Join(filepath.Dir(o.lib), fmt.Sprintf(".arrmada-offload-%d-%s", time.Now().UnixNano(), filepath.Base(o.lib)))
		if err := os.Rename(o.lib, aside); err != nil {
			t.Fatal(err)
		}
		imported := synthetic(5000, 91)
		writeBytes(t, o.lib, imported)
		e := journalEntry{Path: o.lib, Aside: aside, Target: "/x", Size: int64(len(o.bytes)), Rows: []RowRef{{Kind: RowMovie, ID: 1}}}
		if err := o.s.journal(ctx, &e); err != nil {
			t.Fatal(err)
		}
		o.s.RecoverOffloads(ctx)
		if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, imported) {
			t.Fatal("the imported file was touched")
		}
		binned := filepath.Join(o.bin, filepath.Base(filepath.Dir(o.lib)), filepath.Base(o.lib))
		if got, _ := os.ReadFile(binned); !bytes.Equal(got, o.bytes) {
			t.Fatal("the set-aside original isn't in the bin")
		}
		if j := o.s.journalRead(ctx); len(j) != 0 {
			t.Errorf("journal left: %v", j)
		}
	})
	t.Run("an entry not naming our temp file", func(t *testing.T) {
		o := newOffFixture(t, synthetic(4096, 90))
		elsewhere := filepath.Join(t.TempDir(), "x.mkv")
		writeBytes(t, elsewhere, o.bytes)
		for _, aside := range []string{elsewhere, filepath.Join(filepath.Dir(o.lib), "Other.mkv")} {
			writeBytes(t, filepath.Join(filepath.Dir(o.lib), "Other.mkv"), o.bytes)
			e := journalEntry{Path: o.lib, Aside: aside, Target: "/x", Size: int64(len(o.bytes))}
			if err := o.s.journal(ctx, &e); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(o.lib) // nothing at the path: a trusting recovery would move aside there
			o.s.RecoverOffloads(ctx)
			if _, err := os.Lstat(o.lib); err == nil {
				t.Fatalf("recovery moved %s to the path", aside)
			}
			if _, err := os.Lstat(aside); err != nil {
				t.Fatalf("recovery touched %s", aside)
			}
			writeBytes(t, o.lib, o.bytes)
		}
	})
}
