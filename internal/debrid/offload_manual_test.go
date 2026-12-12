package debrid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// TorBox's manual picker (Choose release → TorBox) swaps a local file for the release the
// admin picked through the equivalent swap, with EquivalentSwap.Manual: the rows may read
// any cache state, and everything else (the locks, the journal, the recovery, the normal
// delete last) is the equivalent swap's.

// manualFixture is an equivFixture whose film reads state (the indicator's), not
// equivalent, with no other release recorded for it.
func newManualFixture(t *testing.T, moved bool, state string) equivFixture {
	t.Helper()
	e := newEquivFixture(t, moved)
	exec(t, e.s.DB, `DELETE FROM debrid_equivalents`)
	exec(t, e.s.DB, `UPDATE movies SET cache_state = ?, cache_checked_at = 5 WHERE id = 1`, state)
	return e
}

func (e equivFixture) manualReq() OffloadRequest {
	r := e.req()
	r.Equivalent.Manual = true
	return r
}

// assertManualIntact is assertIntact for a manual fixture: the old record, its state as it was.
func (e equivFixture) assertManualIntact(t *testing.T, state string) {
	t.Helper()
	e.assertLocalIntact(t)
	var path, rel, cs string
	var checked int64
	_ = e.s.DB.QueryRow(`SELECT movie_file_path, source_release, cache_state, cache_checked_at FROM movies WHERE id = 1`).Scan(&path, &rel, &cs, &checked)
	if path != e.lib || rel != equivOldRelease || cs != state || checked != 5 {
		t.Errorf("record %q %q %q %d, want the old one back", path, rel, cs, checked)
	}
	if e.newPath != e.lib {
		if _, err := os.Lstat(e.newPath); err == nil {
			t.Error("something is left at the new path")
		}
	}
}

// A manual pick swaps whatever the indicator says (unchecked, no cached copy, the same file
// cached); an equivalent's swap still needs the row to read equivalent.
func TestManualSwapAnyCacheState(t *testing.T) {
	for _, state := range []string{CacheUnchecked, CacheNone, CacheExact} {
		for _, moved := range []bool{false, true} {
			t.Run(state+map[bool]string{false: " same name", true: " new name"}[moved], func(t *testing.T) {
				e := newManualFixture(t, moved, state)
				if _, err := e.s.Offload(context.Background(), e.req()); !errors.Is(err, ErrNoEquivalent) {
					t.Fatalf("a %q row went the equivalent way: %v", state, err)
				}
				e.s.WaitCleanup()
				e.assertManualIntact(t, state)
				res, err := e.s.Offload(context.Background(), e.manualReq())
				if err != nil {
					t.Fatal(err)
				}
				e.assertSwapped(t, res)
			})
		}
	}
}

// A manual pick's swap that fails at any point leaves the file and its record as they were,
// as an equivalent's does.
func TestManualSwapFailuresLeaveTheFile(t *testing.T) {
	steps := map[string]string{"same name": "swapped", "new name": "placed"}
	for _, moved := range []bool{false, true} {
		name := map[bool]string{false: "same name", true: "new name"}[moved]
		for _, at := range []string{steps[name], "recorded"} {
			t.Run(name+" panic after "+at, func(t *testing.T) {
				e := newManualFixture(t, moved, CacheUnchecked)
				defer SetOffloadStepForTest(func(step string) {
					if step == at {
						panic("boom")
					}
				})()
				if _, err := e.s.Offload(context.Background(), e.manualReq()); err == nil {
					t.Fatal("Offload succeeded")
				}
				e.s.WaitCleanup()
				e.assertManualIntact(t, CacheUnchecked)
			})
		}
		t.Run(name+" check refuses", func(t *testing.T) {
			e := newManualFixture(t, moved, CacheUnchecked)
			r := e.manualReq()
			r.Equivalent.Check = func(context.Context, string, string) ([]RowValues, error) {
				return nil, ErrNotSameContent
			}
			if _, err := e.s.Offload(context.Background(), r); err == nil {
				t.Fatal("Offload succeeded")
			}
			e.s.WaitCleanup()
			e.assertManualIntact(t, CacheUnchecked)
		})
	}
}

// Arrmada stops in the middle of a manual pick's swap to a new name (after the record,
// before the delete): the next start puts the local file back with its record and state.
func TestManualSwapCrashRecovery(t *testing.T) {
	e := newManualFixture(t, true, CacheUnchecked)
	ctx := context.Background()
	req := e.manualReq()
	target := filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv")
	want, _ := os.Lstat(e.lib)
	fileRow, err := e.s.recordPending(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := debridpath.MakeOffloadLink(e.newPath, target)
	if err != nil {
		t.Fatal(err)
	}
	vals, err := e.check(ctx, e.lib, tmp)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := e.s.snapshotRows(ctx, req.Rows, vals)
	if err != nil {
		t.Fatal(err)
	}
	entry := journalEntry{Path: e.lib, Aside: tmp, NewPath: e.newPath, OldAside: debridpath.AsideName(e.lib), Target: target,
		Size: want.Size(), FileID: fileRow, Rows: req.Rows, Restore: snap}
	if err := e.s.journal(ctx, &entry); err != nil {
		t.Fatal(err)
	}
	if err := debridpath.PlaceLink(e.newPath, tmp, target); err != nil {
		t.Fatal(err)
	}
	if err := e.s.recordEquivRows(ctx, req.Rows, e.lib, e.newPath, fileRow, want.Size(), vals, ""); err != nil {
		t.Fatal(err)
	}
	if err := debridpath.SetAside(e.lib, entry.OldAside, want); err != nil {
		t.Fatal(err)
	}
	// Arrmada stops here; at the next start:
	e.s.markPending(fileRow, false)
	e.s.RecoverOffloads(ctx)
	e.s.WaitCleanup()
	if j := e.s.journalRead(ctx); len(j) != 0 {
		t.Fatalf("journal left: %v", j)
	}
	e.assertManualIntact(t, CacheUnchecked)
}

func TestSameRuntime(t *testing.T) {
	v := []string{"video:h264", "audio:aac"}
	tol := ManualRuntimeTolerance
	if tol != 2*time.Minute {
		t.Fatalf("the manual picker's tolerance is %s; the docs say 2 minutes", tol)
	}
	cases := []struct {
		name        string
		local, copy Layout
		ok          bool
	}{
		{"same", Layout{Seconds: 2700, Streams: v}, Layout{Seconds: 2700, Streams: v}, true},
		{"119 s apart", Layout{Seconds: 2700, Streams: v}, Layout{Seconds: 2819, Streams: v}, true},
		{"exactly 2 minutes", Layout{Seconds: 2700, Streams: v}, Layout{Seconds: 2580, Streams: v}, true},
		{"121 s apart", Layout{Seconds: 2700, Streams: v}, Layout{Seconds: 2821, Streams: v}, false},
		{"a different cut", Layout{Seconds: 6600, Streams: v}, Layout{Seconds: 6720 + 60, Streams: v}, false},
		{"no video on TorBox", Layout{Seconds: 2700, Streams: v}, Layout{Seconds: 2700, Streams: []string{"audio:aac"}}, false},
		{"unreadable length", Layout{Seconds: 2700, Streams: v}, Layout{Seconds: 0, Streams: v}, false},
		{"local unreadable", Layout{Seconds: 0, Streams: v}, Layout{Seconds: 2700, Streams: v}, false},
	}
	for _, c := range cases {
		err := SameRuntime(c.local, c.copy, tol)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
		if err != nil && !errors.Is(err, ErrNotSameContent) {
			t.Errorf("%s: %v isn't ErrNotSameContent", c.name, err)
		}
	}
}
