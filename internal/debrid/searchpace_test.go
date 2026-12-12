package debrid

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The search for other releases' pacing (docs/roadmap/DEBRID.md, "As built (search pacing
// + bulk)"): never twice before everything once, backoff after empty searches (30, 60,
// then 90 days), a day for new titles and failed searches, nothing for titles found (the
// daily check re-checks them) or kept local.

// paceClock is a test's clock and search counter on a service with the rate at 60 an hour
// (a search a minute).
type paceClock struct {
	t      *testing.T
	s      *Service
	db     *sql.DB
	mu     sync.Mutex
	now    time.Time
	asked  []EquivalentQuery
	answer func(q EquivalentQuery) (EquivalentResult, error)
}

func newPaceClock(t *testing.T) *paceClock {
	t.Helper()
	s, _, db, _ := newService(t)
	c := &paceClock{t: t, s: s, db: db, now: time.Unix(1_800_000_000, 0)}
	s.Now = func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
	s.SetEquivalentFinder(func(_ context.Context, q EquivalentQuery) (EquivalentResult, error) {
		c.asked = append(c.asked, q)
		if c.answer != nil {
			return c.answer(q)
		}
		res := EquivalentResult{Queries: 1}
		if q.Media == MediaSeries && q.Season >= 0 {
			res.Seasons = []int{q.Season}
		}
		return res, nil
	})
	turnOn(t, s)
	if err := s.SetEquivRate(context.Background(), 60); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *paceClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// tick moves the clock a minute (the pace's gap at 60 an hour) and runs the task once; it
// answers what was searched, if anything.
func (c *paceClock) tick() *EquivalentQuery {
	c.t.Helper()
	n := len(c.asked)
	c.advance(time.Minute)
	if err := c.s.SearchEquivalentsIfDue(context.Background()); err != nil {
		c.t.Fatal(err)
	}
	if len(c.asked) == n {
		return nil
	}
	return &c.asked[len(c.asked)-1]
}

// searchedWithin ticks for d (a minute at a time, at most 30 ticks: the rest is one jump)
// and answers how many searches ran.
func (c *paceClock) after(d time.Duration) int {
	c.t.Helper()
	c.advance(d - time.Minute)
	n := len(c.asked)
	c.tick()
	return len(c.asked) - n
}

func (c *paceClock) runs(media string, id int64, season int) int {
	c.t.Helper()
	var n int
	if err := c.db.QueryRow(`SELECT empty_runs FROM debrid_equiv_searches WHERE media = ? AND title_id = ? AND season = ?`, media, id, season).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

func addFilm(t *testing.T, db *sql.DB, id int64, extra string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(p, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json, extra_json) VALUES (?, ?, 'Film', 1, ?, '{"size_bytes":100}', ?)`, id, id, p, extra)
	return p
}

func TestEquivalentBackoffAfterEmptySearches(t *testing.T) {
	c := newPaceClock(t)
	addFilm(t, c.db, 1, "")
	if q := c.tick(); q == nil || q.ID != 1 {
		t.Fatalf("first search: %v", q)
	}
	if c.runs(MediaMovie, 1, 0) != 1 {
		t.Fatalf("runs %d after one empty search", c.runs(MediaMovie, 1, 0))
	}
	for _, step := range []struct {
		wait time.Duration
		runs int
	}{{30, 2}, {60, 3}, {90, 4}, {90, 5}} {
		if n := c.after(time.Duration(step.wait-1) * 24 * time.Hour); n != 0 {
			t.Fatalf("searched again before %d days", step.wait)
		}
		if n := c.after(24 * time.Hour); n != 1 {
			t.Fatalf("not searched again after %d days", step.wait)
		}
		if got := c.runs(MediaMovie, 1, 0); got != step.runs {
			t.Fatalf("after the %d-day wait: %d empty searches recorded, want %d", step.wait, got, step.runs)
		}
	}
	// A failed search doesn't count either way and is tried again in a day.
	c.answer = func(EquivalentQuery) (EquivalentResult, error) {
		return EquivalentResult{}, errors.New("every indexer failed")
	}
	if n := c.after(90 * 24 * time.Hour); n != 1 {
		t.Fatal("not searched after 90 days")
	}
	if c.runs(MediaMovie, 1, 0) != 5 {
		t.Fatalf("a failed search changed the count: %d", c.runs(MediaMovie, 1, 0))
	}
	if n := c.after(23 * time.Hour); n != 0 {
		t.Fatal("a failed search tried again within a day")
	}
	c.answer = nil
	if n := c.after(2 * time.Hour); n != 1 {
		t.Fatal("a failed search not tried again after a day")
	}
	if c.runs(MediaMovie, 1, 0) != 6 {
		t.Fatalf("count %d after the retry came back empty", c.runs(MediaMovie, 1, 0))
	}
}

// A new title (a release in the last 60 days, or a file imported in the last 30) is
// searched again a day later; those searches don't count towards the longer waits, and
// once it isn't new any more the count starts from one.
func TestEquivalentNewTitlesDaily(t *testing.T) {
	c := newPaceClock(t)
	today := func(d time.Duration) string { return c.s.now().Add(d).UTC().Format("2006-01-02") }
	addFilm(t, c.db, 1, `{"releases":{"digital":{"date":"`+today(-10*24*time.Hour)+`"}}}`) // out on digital 10 days ago
	addFilm(t, c.db, 2, `{"release_date":"2001-05-01"}`)                                   // old
	p3 := addFilm(t, c.db, 3, "")
	exec(t, c.db, `INSERT INTO imports (download_hash, source_path, target_path, imported_at) VALUES (?, 'dl', ?, ?)`, h('e'), p3, sqlTime(c.s.now().Add(-5*24*time.Hour)))
	// A show: season 1 aired long ago, season 2's last episode two weeks ago.
	dir := t.TempDir()
	exec(t, c.db, `INSERT INTO series (id, tmdb_id, title) VALUES (10, 100, 'Show')`)
	for _, e := range []struct {
		season, ep int
		aired      string
	}{{1, 1, "2010-01-01"}, {2, 1, today(-20 * 24 * time.Hour)}, {2, 2, today(-14 * 24 * time.Hour)}} {
		p := filepath.Join(dir, "S0"+string(rune('0'+e.season))+"E0"+string(rune('0'+e.ep))+".mkv")
		_ = os.WriteFile(p, make([]byte, 10), 0o644)
		exec(t, c.db, `INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, size_bytes, air_date) VALUES (10, ?, ?, 1, ?, 10, ?)`, e.season, e.ep, p, e.aired)
	}
	for i := 0; i < 5; i++ {
		c.tick()
	}
	if len(c.asked) != 5 {
		t.Fatalf("first pass: %v", c.asked)
	}
	for _, k := range []unitKey{{MediaMovie, 1, 0}, {MediaMovie, 3, 0}, {MediaSeries, 10, 2}} {
		if c.runs(k.media, k.id, k.season) != 0 {
			t.Fatalf("%v: a search while new counted towards the wait", k)
		}
	}
	// A day later: the three new ones again (one a minute), not the old film or season 1.
	c.advance(24 * time.Hour)
	var again []EquivalentQuery
	for i := 0; i < 5; i++ {
		if q := c.tick(); q != nil {
			again = append(again, *q)
		}
	}
	if len(again) != 3 {
		t.Fatalf("a day later: %v", again)
	}
	for _, q := range again {
		if (q.Media == MediaMovie && q.ID == 2) || (q.Media == MediaSeries && q.Season == 1) {
			t.Fatalf("an old title searched again after a day: %+v", q)
		}
	}
	// Past the windows (60 days from the release, 30 from the import): the normal wait.
	c.advance(55 * 24 * time.Hour)
	for i := 0; i < 5; i++ {
		c.tick()
	}
	if c.runs(MediaMovie, 1, 0) != 1 || c.runs(MediaMovie, 3, 0) != 1 {
		t.Fatalf("not new any more: counts %d and %d, want 1 each", c.runs(MediaMovie, 1, 0), c.runs(MediaMovie, 3, 0))
	}
	if n := c.after(2 * 24 * time.Hour); n != 0 {
		t.Fatal("searched again within the 30 days once not new")
	}
}

// Nothing is searched a second time while anything eligible hasn't been searched once,
// whatever is due.
func TestEquivalentNeverTwiceBeforeAll(t *testing.T) {
	c := newPaceClock(t)
	p := addFilm(t, c.db, 1, "")
	exec(t, c.db, `INSERT INTO imports (download_hash, source_path, target_path, imported_at) VALUES (?, 'dl', ?, ?)`, h('e'), p, sqlTime(c.s.now()))
	if q := c.tick(); q == nil || q.ID != 1 {
		t.Fatalf("first: %v", q)
	}
	c.advance(2 * 24 * time.Hour) // film 1 is new: due again after a day
	addFilm(t, c.db, 2, "")       // a film never searched turns up
	if q := c.tick(); q == nil || q.ID != 2 {
		t.Fatalf("searched %v before the never-searched film 2", q)
	}
	if q := c.tick(); q == nil || q.ID != 1 {
		t.Fatalf("then film 1: %v", q)
	}
}

// Keep local: never searched by the library search, its title check searches nothing and
// says why, and taking Keep local off puts it back at the front of the queue at once.
func TestEquivalentKeepLocalSkipped(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	addFilm(t, c.db, 1, "")
	addFilm(t, c.db, 2, "")
	if q := c.tick(); q == nil {
		t.Fatal("nothing searched")
	}
	first := c.asked[0].ID
	other := int64(3) - first
	if err := c.s.SetKeepLocal(ctx, MediaMovie, other, true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if q := c.tick(); q != nil {
			t.Fatalf("searched %+v: the other film is kept local", q)
		}
	}
	c.advance(time.Hour)
	before := len(c.asked)
	out, err := c.s.CheckMovie(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.asked) != before || out.EquivNote != KeepLocalNote || out.EquivSearch != nil {
		t.Fatalf("title check of a kept-local film: %d searches, note %q", len(c.asked)-before, out.EquivNote)
	}
	// Searched before it was kept local: the stamp doesn't hold it back once it's let go.
	if err := c.s.SetKeepLocal(ctx, MediaMovie, other, false); err != nil {
		t.Fatal(err)
	}
	exec(t, c.db, `INSERT OR REPLACE INTO debrid_equiv_searches (media, title_id, season, searched_at, empty_runs) VALUES ('movie', ?, 0, ?, 1)`, other, c.s.now().Unix())
	if err := c.s.SetKeepLocal(ctx, MediaMovie, other, true); err != nil {
		t.Fatal(err)
	}
	if err := c.s.SetKeepLocal(ctx, MediaMovie, other, false); err != nil {
		t.Fatal(err)
	}
	if q := c.tick(); q == nil || q.ID != other {
		t.Fatalf("after Keep local was taken off: %v, want film %d at once", q, other)
	}
}

// A film whose other release was found isn't searched on the indexers again: the daily
// check asks TorBox about the recorded release, and when it's gone, forgets it and the film
// is searched at once. No file is touched.
func TestEquivalentFoundIsRecheckedNotSearched(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	fp := c.s.Provider.(*fakeProvider)
	p := addFilm(t, c.db, 1, "")
	before, _ := os.ReadFile(p)
	c.answer = func(EquivalentQuery) (EquivalentResult, error) {
		return EquivalentResult{Queries: 1, Rows: []EquivalentRow{{Kind: RowMovie, ID: 1, Release: EquivalentRelease{Hash: h('f'), Title: "Film.2020.1080p.WEB-DL-X", FileName: "Film.mkv", FileSize: 90}}}}, nil
	}
	if q := c.tick(); q == nil {
		t.Fatal("not searched")
	}
	c.answer = nil
	fp.mu.Lock()
	fp.cached[h('f')] = Cached{Hash: h('f'), Files: []CachedFile{{Name: "Film.mkv", Size: 90}}}
	fp.mu.Unlock()
	if n := c.after(200 * 24 * time.Hour); n != 0 {
		t.Fatal("a film whose other release was found was searched again")
	}
	// Still cached: kept.
	rep, err := c.s.Sweep(ctx, Scope{})
	if err != nil || rep.Equivalents != 1 || rep.EquivDropped != 0 {
		t.Fatalf("sweep %+v %v", rep, err)
	}
	if st, _ := stateOf(t, c.db, `SELECT cache_state, cache_checked_at FROM movies WHERE id = 1`); st != CacheEquivalent {
		t.Fatalf("state %q after the check found it still cached", st)
	}
	// TorBox lists the torrent but no longer that file: as good as gone.
	fp.mu.Lock()
	fp.cached[h('f')] = Cached{Hash: h('f'), Files: []CachedFile{{Name: "Other.mkv", Size: 5}}}
	fp.mu.Unlock()
	rep, err = c.s.Sweep(ctx, Scope{})
	if err != nil || rep.EquivDropped != 1 {
		t.Fatalf("sweep %+v %v", rep, err)
	}
	if st, _ := stateOf(t, c.db, `SELECT cache_state, cache_checked_at FROM movies WHERE id = 1`); st != "" {
		t.Fatalf("state %q after the release went", st)
	}
	if _, err := c.s.EquivalentFor(ctx, RowRef{Kind: RowMovie, ID: 1}); !errors.Is(err, ErrNoEquivalent) {
		t.Fatalf("record kept: %v", err)
	}
	if q := c.tick(); q == nil || q.ID != 1 {
		t.Fatalf("not searched at once after the release went: %v", q)
	}
	var recheck int
	_ = c.db.QueryRow(`SELECT recheck FROM debrid_equiv_searches WHERE media = 'movie' AND title_id = 1`).Scan(&recheck)
	if recheck != 0 {
		t.Fatal("the recheck mark stayed after the search")
	}
	if after, _ := os.ReadFile(p); string(after) != string(before) {
		t.Fatal("the file changed")
	}
	// Not cached at all, for an episode: the same, and only its season is due.
	exec(t, c.db, `INSERT INTO series (id, tmdb_id, title) VALUES (10, 100, 'Show')`)
	exec(t, c.db, `INSERT INTO episodes (id, series_id, season_number, episode_number, has_file, file_path, size_bytes, cache_state) VALUES (50, 10, 2, 1, 1, '/tv/S02E01.mkv', 10, 'equivalent')`)
	exec(t, c.db, `INSERT INTO debrid_equivalents (kind, row_id, info_hash, local_path, local_size) VALUES ('episode', 50, ?, '/tv/S02E01.mkv', 10)`, h('9'))
	if rep, err := c.s.Sweep(ctx, Scope{SeriesID: 10}); err != nil || rep.EquivDropped != 1 {
		t.Fatalf("title sweep %+v %v", rep, err)
	}
	var media string
	var season int
	if err := c.db.QueryRow(`SELECT media, season FROM debrid_equiv_searches WHERE recheck = 1`).Scan(&media, &season); err != nil || media != MediaSeries || season != 2 {
		t.Fatalf("recheck mark %q %d %v", media, season, err)
	}
}

// A failed TorBox check during the sweep changes nothing about what was found.
func TestEquivalentRecheckFailureKeeps(t *testing.T) {
	c := newPaceClock(t)
	fp := c.s.Provider.(*fakeProvider)
	addFilm(t, c.db, 1, "")
	exec(t, c.db, `UPDATE movies SET cache_state = 'equivalent' WHERE id = 1`)
	exec(t, c.db, `INSERT INTO debrid_equivalents (kind, row_id, info_hash) VALUES ('movie', 1, ?)`, h('f'))
	fp.mu.Lock()
	fp.cacheErr = errors.New("TorBox is down")
	fp.mu.Unlock()
	if _, err := c.s.Sweep(context.Background(), Scope{}); err == nil {
		t.Fatal("sweep succeeded")
	}
	var n int
	_ = c.db.QueryRow(`SELECT COUNT(*) FROM debrid_equivalents`).Scan(&n)
	if st, _ := stateOf(t, c.db, `SELECT cache_state, cache_checked_at FROM movies WHERE id = 1`); st != CacheEquivalent || n != 1 {
		t.Fatalf("a failed check changed the record: %q, %d records", st, n)
	}
}

// A title check's answer says what its search found.
func TestEquivalentTitleCheckSummary(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	librarySetup(t, c.db)
	c.answer = func(q EquivalentQuery) (EquivalentResult, error) {
		res := EquivalentResult{Queries: 1, Stats: EquivalentStats{Releases: 35, Eligible: 6, Cached: 2, Matched: 1}}
		if q.Media == MediaSeries {
			res = EquivalentResult{Queries: 1, Seasons: []int{1}, Stats: EquivalentStats{Releases: 140, Eligible: 22, Cached: 9, Matched: 2}}
		}
		return res, nil
	}
	out, err := c.s.CheckMovie(ctx, 3)
	if err != nil || out.EquivSearch == nil || out.EquivSearch.Releases != 35 || out.EquivSearch.Matched != 1 || out.EquivSearch.SeasonsTotal != 0 {
		t.Fatalf("film: %+v %v", out.EquivSearch, err)
	}
	c.advance(time.Hour)
	out, err = c.s.CheckSeries(ctx, 10)
	if err != nil || out.EquivSearch == nil || out.EquivSearch.SeasonsSearched != 1 || out.EquivSearch.SeasonsTotal != 2 || out.EquivSearch.Cached != 9 {
		t.Fatalf("show: %+v %v", out.EquivSearch, err)
	}
}

// The library lists count files cached in any form, and those Delete (Locally) would take.
func TestLibraryCachedCounts(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	turnOn(t, s)
	// Film 1: every file cached (one exactly, one another release). Film 2: one of two.
	// Film 3: served from TorBox. Film 4: nothing.
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json, cache_state) VALUES
		(1, 1, 'A', 1, '/m/A.mkv', '{"size_bytes":100}', 'exact'),
		(2, 2, 'B', 1, '/m/B.mkv', '{"size_bytes":200}', 'equivalent'),
		(3, 3, 'C', 1, '/m/C.mkv', '{"size_bytes":300}', 'exact'),
		(4, 4, 'D', 1, '/m/D.mkv', '{"size_bytes":400}', 'none')`)
	exec(t, db, `UPDATE movies SET source = 'debrid' WHERE id = 3`)
	exec(t, db, `INSERT INTO movie_versions (movie_id, label, has_file, file_path, size_bytes, cache_state) VALUES
		(1, '4K', 1, '/m/A4k.mkv', 1000, 'equivalent'), (2, '4K', 1, '/m/B4k.mkv', 2000, '')`)
	lib, err := s.MovieLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]TitleCache{
		1: {Files: 2, Exact: 1, ExactBytes: 100, Equivalent: 1, Cached: 2, Offload: 2, OffloadBytes: 1100},
		2: {Files: 2, Equivalent: 1, Cached: 1, Offload: 1, OffloadBytes: 200},
		3: {Files: 1, Exact: 1, ExactBytes: 300, Served: 1, Cached: 1, ServedBytes: 300},
		4: {Files: 1, None: 1},
	} {
		if got := lib.Titles[id]; got != want {
			t.Errorf("film %d: %+v, want %+v", id, got, want)
		}
	}
	// A double episode counts as cached only when both its episodes read the same.
	exec(t, db, `INSERT INTO series (id, tmdb_id, title) VALUES (10, 100, 'Show')`)
	exec(t, db, `INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, size_bytes, cache_state) VALUES
		(10, 1, 1, 1, '/tv/E01.mkv', 10, 'exact'), (10, 1, 2, 1, '/tv/E02-E03.mkv', 20, 'exact'), (10, 1, 3, 1, '/tv/E02-E03.mkv', 20, 'none')`)
	sl, err := s.SeriesLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := sl.Titles[10]; got.Files != 2 || got.Cached != 1 || got.Offload != 1 || got.OffloadBytes != 10 {
		t.Errorf("show: %+v", got)
	}
}

// The lists' served bytes are the served part of each title's Size: a film's main file
// (not its other tracks), a show's regular-season episodes each counted (as its stats sum
// them). The lists subtract them to show what's on disk.
func TestLibraryServedBytes(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	turnOn(t, s)
	// Film 1: main file served, a local 4K track. Film 2: local main file, a served track
	// (not part of its Size). Film 3: local.
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json, cache_state) VALUES
		(1, 1, 'A', 1, '/mnt/A.mkv', '{"size_bytes":100}', 'exact'),
		(2, 2, 'B', 1, '/m/B.mkv', '{"size_bytes":200}', 'exact'),
		(3, 3, 'C', 1, '/m/C.mkv', '{"size_bytes":300}', 'none')`)
	exec(t, db, `UPDATE movies SET source = 'debrid' WHERE id = 1`)
	exec(t, db, `INSERT INTO movie_versions (movie_id, label, has_file, file_path, size_bytes, cache_state, source) VALUES
		(1, '4K', 1, '/m/A4k.mkv', 1000, 'none', 'local'), (2, '4K', 1, '/mnt/B4k.mkv', 2000, 'exact', 'debrid')`)
	lib, err := s.MovieLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]struct {
		served int
		bytes  int64
	}{1: {1, 100}, 2: {1, 0}, 3: {0, 0}} {
		if got := lib.Titles[id]; got.Served != want.served || got.ServedBytes != want.bytes {
			t.Errorf("film %d: served %d (%d bytes), want %d (%d bytes)", id, got.Served, got.ServedBytes, want.served, want.bytes)
		}
	}
	if lib.ServedBytes != 100 {
		t.Errorf("films served bytes %d, want 100", lib.ServedBytes)
	}

	// Show 10: every episode served, a double episode (two rows, one file) and a special.
	// Show 11: one of two served. Show 12: all local.
	exec(t, db, `INSERT INTO series (id, tmdb_id, title) VALUES (10, 100, 'All'), (11, 101, 'Mixed'), (12, 102, 'Local')`)
	exec(t, db, `INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, size_bytes, cache_state, source) VALUES
		(10, 1, 1, 1, '/mnt/S01E01.mkv', 10, 'exact', 'debrid'),
		(10, 1, 2, 1, '/mnt/S01E02-E03.mkv', 20, 'exact', 'debrid'),
		(10, 1, 3, 1, '/mnt/S01E02-E03.mkv', 20, 'exact', 'debrid'),
		(10, 0, 1, 1, '/mnt/S00E01.mkv', 5, 'exact', 'debrid'),
		(11, 1, 1, 1, '/mnt/M01.mkv', 40, 'exact', 'debrid'),
		(11, 1, 2, 1, '/tv/M02.mkv', 50, 'exact', 'local'),
		(12, 1, 1, 1, '/tv/L01.mkv', 60, 'none', 'local')`)
	sl, err := s.SeriesLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]struct {
		served, files int
		bytes         int64
	}{10: {3, 3, 50}, 11: {1, 2, 40}, 12: {0, 1, 0}} {
		if got := sl.Titles[id]; got.Served != want.served || got.Files != want.files || got.ServedBytes != want.bytes {
			t.Errorf("show %d: %d of %d served (%d bytes), want %d of %d (%d bytes)", id, got.Served, got.Files, got.ServedBytes, want.served, want.files, want.bytes)
		}
	}
	if sl.ServedBytes != 90 {
		t.Errorf("shows served bytes %d, want 90", sl.ServedBytes)
	}
	// The served bytes match the show's Size column (its stats sum every regular-season
	// episode's size_bytes), so Size minus served is what's on disk.
	var size int64
	if err := db.QueryRow(`SELECT SUM(size_bytes) FROM episodes WHERE series_id = 10 AND season_number > 0`).Scan(&size); err != nil || size != sl.Titles[10].ServedBytes {
		t.Errorf("show 10's Size %d, served %d (%v)", size, sl.Titles[10].ServedBytes, err)
	}
}
