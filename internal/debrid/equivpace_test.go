package debrid

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// The search for other releases runs on one clock: the library search, a search asked for
// now and a title's check all move it on, so the indexers see the configured pace (plus at
// most one search asked for now a gap).
func TestEquivalentPaceIsShared(t *testing.T) {
	ctx := context.Background()
	s, fp, db, _ := newService(t)
	librarySetup(t, db)
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	s.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	searches := 0
	s.SetEquivalentFinder(func(_ context.Context, q EquivalentQuery) (EquivalentResult, error) {
		searches++
		if q.Media == MediaSeries && q.Season < 0 {
			// A title check of a show: two seasons searched, one failed.
			return EquivalentResult{Seasons: []int{1}, Failed: []int{2}, Queries: 2}, nil
		}
		return EquivalentResult{Queries: 1}, nil
	})
	turnOn(t, s) // 10 an hour: 6 minutes a search
	_ = s.SearchEquivalentsIfDue(ctx)
	if searches != 1 {
		t.Fatalf("%d searches", searches)
	}
	// Asked for now: one at once, and no second within the gap however often it's asked.
	advance(time.Minute)
	s.ContinueEquivalents(ctx)
	_ = s.SearchEquivalentsIfDue(ctx)
	s.ContinueEquivalents(ctx)
	advance(time.Minute)
	_ = s.SearchEquivalentsIfDue(ctx)
	if searches != 2 {
		t.Fatalf("asked twice: %d searches, want 2", searches)
	}
	// The ask moved the clock on: the next due search is two gaps after the first.
	advance(8 * time.Minute) // 10 minutes in
	_ = s.SearchEquivalentsIfDue(ctx)
	if searches != 2 {
		t.Fatalf("searched before the shared clock allowed: %d", searches)
	}
	advance(2 * time.Minute) // 12 minutes in
	_ = s.SearchEquivalentsIfDue(ctx)
	if searches != 3 {
		t.Fatalf("%d searches at 12 minutes, want 3", searches)
	}
	// A title check of a show (two searches) moves the clock on by two gaps.
	advance(6 * time.Minute) // 18: due, but the check comes first
	if out, err := s.CheckSeries(ctx, 10); err != nil || out.EquivNote != "" {
		t.Fatalf("check: %v %q", err, out.EquivNote)
	}
	if searches != 4 {
		t.Fatalf("%d searches after the check", searches)
	}
	// A second title check within the gap says when it can run, and searches nothing.
	if out, _ := s.CheckMovie(ctx, 1); out.EquivNote == "" || searches != 4 {
		t.Fatalf("a second check at once: %q, %d searches", out.EquivNote, searches)
	}
	_ = s.SearchEquivalentsIfDue(ctx)
	advance(6 * time.Minute)
	_ = s.SearchEquivalentsIfDue(ctx)
	if searches != 4 {
		t.Fatalf("the library search didn't wait for the check's searches: %d", searches)
	}
	// Only the season searched is stamped searched; the failed one gets the day's retry.
	var e1, e2 string
	var n int
	_ = db.QueryRow(`SELECT error FROM debrid_equiv_searches WHERE media = 'series' AND title_id = 10 AND season = 1`).Scan(&e1)
	_ = db.QueryRow(`SELECT error FROM debrid_equiv_searches WHERE media = 'series' AND title_id = 10 AND season = 2`).Scan(&e2)
	_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_equiv_searches WHERE media = 'series' AND title_id = 10`).Scan(&n)
	if e1 != "" || e2 == "" || n != 2 {
		t.Fatalf("season 1 %q, season 2 %q, %d rows", e1, e2, n)
	}

	// TorBox's account failing: nothing searched or stamped, and it's asked again only after
	// a quarter of an hour.
	advance(time.Hour)
	fp.mu.Lock()
	fp.accErr = errors.New("TorBox is down")
	calls := fp.calls
	fp.mu.Unlock()
	before := s.equivNext(ctx)
	for i := 0; i < 10; i++ {
		_ = s.SearchEquivalentsIfDue(ctx)
		advance(time.Minute)
	}
	fp.mu.Lock()
	asked := fp.calls - calls
	fp.accErr = nil
	fp.mu.Unlock()
	if searches != 4 || s.equivNext(ctx) != before || asked != 1 {
		t.Fatalf("while the account failed: %d searches, clock moved %v, account asked %d times", searches, s.equivNext(ctx) != before, asked)
	}
	advance(25 * time.Hour) // the failed season's retry is due
	_ = s.SearchEquivalentsIfDue(ctx)
	if searches != 5 {
		t.Fatalf("not searching again once the account answers: %d", searches)
	}
}

// Recovery never settles on a database error: whose link is at the new path, whether the
// rows moved, or putting the record back, failing keeps the entry and the link; once the
// database answers, all is put back.
func TestEquivalentRecoveryDBError(t *testing.T) {
	for _, fault := range []string{"link", "restore", "recorded"} {
		t.Run(fault, func(t *testing.T) {
			e := newEquivFixture(t, true)
			ctx := context.Background()
			req := e.req()
			target := filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv")
			want, _ := os.Lstat(e.lib)
			fileRow, _ := e.s.recordPending(ctx, req)
			tmp, _ := debridpath.MakeOffloadLink(e.newPath, target)
			vals, _ := e.check(ctx, e.lib, tmp)
			snap, _ := e.s.snapshotRows(ctx, req.Rows, vals)
			entry := journalEntry{Path: e.lib, Aside: tmp, NewPath: e.newPath, OldAside: debridpath.AsideName(e.lib), Target: target,
				Size: want.Size(), FileID: fileRow, Rows: req.Rows, Restore: snap}
			_ = e.s.journal(ctx, &entry)
			if err := debridpath.PlaceLink(e.newPath, tmp, target); err != nil {
				t.Fatal(err)
			}
			if err := e.s.recordEquivRows(ctx, req.Rows, e.lib, e.newPath, fileRow, want.Size(), vals, CacheEquivalent); err != nil {
				t.Fatal(err)
			}
			e.s.markPending(fileRow, false)
			boom := func() error { return errors.New("database is locked") }
			var undo func()
			switch fault {
			case "link":
				undo = setRecoveryFaults(nil, boom, nil)
			case "restore":
				undo = setRecoveryFaults(boom, nil, nil)
			default:
				undo = setRecoveryFaults(nil, nil, boom)
			}
			e.s.RecoverOffloads(ctx)
			if len(e.s.journalRead(ctx)) != 1 {
				t.Fatal("the entry was settled on a database error")
			}
			if !debridpath.IsLink(e.newPath) {
				t.Fatal("the link went while the rows may still be on it")
			}
			if got, _ := os.ReadFile(e.lib); !bytes.Equal(got, e.bytes) {
				t.Fatal("the local file changed")
			}
			undo()
			e.s.RecoverOffloads(ctx)
			e.s.WaitCleanup()
			e.assertIntact(t)
		})
	}
}

// A release record pruned while a swap of its file was in flight: the undo leaves the file
// unchecked rather than claiming another release it no longer knows.
func TestEquivalentUndoAfterPrune(t *testing.T) {
	e := newEquivFixture(t, false)
	defer SetOffloadStepForTest(func(step string) {
		if step == "recorded" {
			exec(t, e.s.DB, `DELETE FROM debrid_equivalents`)
			panic("boom")
		}
	})()
	if _, err := e.s.Offload(context.Background(), e.req()); err == nil {
		t.Fatal("Offload succeeded")
	}
	e.s.WaitCleanup()
	var st string
	var at int64
	_ = e.s.DB.QueryRow(`SELECT cache_state, cache_checked_at FROM movies WHERE id = 1`).Scan(&st, &at)
	if st != "" || at != 0 {
		t.Fatalf("state %q %d, want unchecked", st, at)
	}
	exec(t, e.s.DB, `UPDATE movies SET cache_state = 'equivalent', cache_checked_at = 77 WHERE id = 1`)
	e.assertIntact(t)
}

// A show's check whose searches ran but whose TorBox check failed after them stamps those
// seasons failed (the day's retry), not searched.
func TestEquivalentTitleCheckFailsAfterSearching(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	librarySetup(t, db)
	s.SetEquivalentFinder(func(context.Context, EquivalentQuery) (EquivalentResult, error) {
		return EquivalentResult{Seasons: []int{1, 2}, Queries: 2}, errors.New("TorBox's cache check failed")
	})
	turnOn(t, s)
	if _, err := s.CheckSeries(ctx, 10); err != nil {
		t.Fatal(err)
	}
	var failed int
	_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_equiv_searches WHERE media = 'series' AND title_id = 10 AND error != ''`).Scan(&failed)
	if failed != 2 {
		t.Fatalf("%d seasons stamped failed, want 2", failed)
	}
}

// An anime show's check asks no indexer and doesn't move the pace, and clears what was
// recorded before even when the pace would refuse a search.
func TestAnimeTitleCheckClearsWithoutPace(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	librarySetup(t, db)
	searches := 0
	s.SetEquivalentFinder(func(context.Context, EquivalentQuery) (EquivalentResult, error) {
		searches++
		return EquivalentResult{Queries: 1}, nil
	})
	turnOn(t, s)
	if _, err := s.CheckMovie(ctx, 3); err != nil { // stamps the pace: a check now would wait
		t.Fatal(err)
	}
	next := s.equivNext(ctx)
	exec(t, db, `UPDATE series SET series_type = 'anime' WHERE id = 10`)
	exec(t, db, `UPDATE episodes SET cache_state = 'equivalent' WHERE series_id = 10 AND season_number = 1 AND episode_number = 1`)
	exec(t, db, `INSERT INTO debrid_equivalents (kind, row_id, info_hash, local_path) SELECT 'episode', id, ?, file_path FROM episodes WHERE series_id = 10 AND season_number = 1 AND episode_number = 1`, h('f'))
	out, err := s.CheckSeries(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if searches != 1 || out.EquivNote != "" || s.equivNext(ctx) != next {
		t.Fatalf("anime check: %d searches, note %q, pace moved %v", searches, out.EquivNote, s.equivNext(ctx) != next)
	}
	var st string
	var recs int
	_ = db.QueryRow(`SELECT cache_state FROM episodes WHERE series_id = 10 AND season_number = 1 AND episode_number = 1`).Scan(&st)
	_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_equivalents`).Scan(&recs)
	if st == CacheEquivalent || recs != 0 {
		t.Fatalf("not cleared: %q, %d records", st, recs)
	}
}
