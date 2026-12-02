package debrid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Debrid card's view of the search for other releases (docs/roadmap/DEBRID.md, "As
// built (search info)"): every search the library search and title checks make is recorded
// with its counts and outcome, the list is pruned, "up next" is the picker's own order, and
// the overview counts and estimates the first pass.

// addSizedFilm adds a film with a local file of size bytes.
func addSizedFilm(t *testing.T, c *paceClock, id int64, size int64) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(p, make([]byte, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	exec(t, c.db, `INSERT INTO movies (id, tmdb_id, title, year, has_file, movie_file_path, media_json) VALUES (?, ?, ?, 2001, 1, ?, json_object('size_bytes', ?))`,
		id, id, "Film "+string(rune('A'+id-1)), p, size)
}

func recent(t *testing.T, c *paceClock) []EquivSearchRecord {
	t.Helper()
	a, err := c.s.EquivActivity(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	return a.Recent
}

func TestActivityLibrarySearchesRecorded(t *testing.T) {
	c := newPaceClock(t)
	addSizedFilm(t, c, 1, 300) // found
	addSizedFilm(t, c, 2, 200) // nothing
	addSizedFilm(t, c, 3, 100) // fails
	c.answer = func(q EquivalentQuery) (EquivalentResult, error) {
		switch q.ID {
		case 1:
			return EquivalentResult{Queries: 1, Stats: EquivalentStats{Releases: 140, Eligible: 22, Cached: 9, Matched: 2},
				Rows: []EquivalentRow{{Kind: RowMovie, ID: 1, Release: EquivalentRelease{Hash: h('f'), Title: "Film.A.2001.1080p.WEB-DL-X"}}}}, nil
		case 2:
			return EquivalentResult{Queries: 1, Stats: EquivalentStats{Releases: 12, Eligible: 3}}, nil
		}
		return EquivalentResult{Queries: 1}, errors.New("indexer: GET https://idx.example/api?t=movie&apikey=SECRET123: 500")
	}
	for i := 0; i < 3; i++ {
		if q := c.tick(); q == nil {
			t.Fatalf("search %d didn't run", i)
		}
	}
	got := recent(t, c)
	if len(got) != 3 {
		t.Fatalf("recorded %d searches, want 3: %+v", len(got), got)
	}
	// Newest first: 3 (failed), 2 (nothing), 1 (found).
	f, n, e := got[2], got[1], got[0]
	if f.TitleID != 1 || f.Outcome != OutcomeFound || f.Source != SourceLibrary || f.Releases != 140 || f.InProfile != 22 || f.Cached != 9 ||
		f.Matched != 2 || f.MatchedFiles != 1 || f.MatchedBytes != 300 || f.Title != "Film A" || f.Year != 2001 || f.Gone {
		t.Errorf("found: %+v", f)
	}
	if f.NextDue != NextDueWhileCached {
		t.Errorf("found: next due %d, want while cached", f.NextDue)
	}
	if n.TitleID != 2 || n.Outcome != OutcomeNone || n.Releases != 12 || n.InProfile != 3 || n.MatchedFiles != 0 || n.NextDue != n.At+equivEmpty1 {
		t.Errorf("nothing: %+v", n)
	}
	if e.TitleID != 3 || e.Outcome != OutcomeFailed || e.Error == "" || e.NextDue != e.At+equivRetry {
		t.Errorf("failed: %+v", e)
	}
	if strings.Contains(e.Error, "SECRET123") {
		t.Errorf("the error kept the indexer key: %q", e.Error)
	}
}

func TestActivityTitleChecksRecorded(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	addSizedFilm(t, c, 1, 300)
	dir := t.TempDir()
	exec(t, c.db, `INSERT INTO series (id, tmdb_id, title, display_title) VALUES (10, 100, 'Show', 'The Show')`)
	for i, e := range []struct{ season, ep int }{{1, 1}, {1, 2}, {2, 1}} {
		p := filepath.Join(dir, "e"+string(rune('0'+i))+".mkv")
		_ = os.WriteFile(p, make([]byte, 10), 0o644)
		exec(t, c.db, `INSERT INTO episodes (id, series_id, season_number, episode_number, has_file, file_path, size_bytes) VALUES (?, 10, ?, ?, 1, ?, ?)`, 50+i, e.season, e.ep, p, 1000+i)
	}
	fp := c.s.Provider.(*fakeProvider)
	fp.mu.Lock()
	fp.cached[h('s')] = Cached{Hash: h('s')} // TorBox still has the season pack found
	fp.mu.Unlock()
	c.answer = func(q EquivalentQuery) (EquivalentResult, error) {
		if q.Media == MediaMovie {
			return EquivalentResult{Queries: 1, Stats: EquivalentStats{Releases: 35, Eligible: 6, Cached: 2}}, nil
		}
		return EquivalentResult{Queries: 2, Seasons: []int{1, 2},
			Stats:       EquivalentStats{Releases: 18, Eligible: 4, Cached: 2, Matched: 1},
			SeasonStats: map[int]EquivalentStats{1: {Releases: 10, Eligible: 4, Cached: 2, Matched: 1}, 2: {Releases: 8}},
			Rows: []EquivalentRow{
				{Kind: RowEpisode, ID: 50, Season: 1, Release: EquivalentRelease{Hash: h('s'), Title: "Show.S01.1080p.WEB-DL-X"}},
				{Kind: RowEpisode, ID: 51, Season: 1, Release: EquivalentRelease{Hash: h('s'), Title: "Show.S01.1080p.WEB-DL-X"}},
			}}, nil
	}
	if _, err := c.s.CheckMovie(ctx, 1); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Hour)
	if _, err := c.s.CheckSeries(ctx, 10); err != nil {
		t.Fatal(err)
	}
	got := recent(t, c)
	if len(got) != 3 {
		t.Fatalf("recorded %+v", got)
	}
	s2, s1, film := got[0], got[1], got[2]
	if film.Source != SourceCheck || film.Media != MediaMovie || film.Outcome != OutcomeNone || film.Releases != 35 || film.Cached != 2 {
		t.Errorf("film check: %+v", film)
	}
	if s1.Source != SourceCheck || s1.Season != 1 || s1.Outcome != OutcomeFound || s1.Releases != 10 || s1.Matched != 1 ||
		s1.MatchedFiles != 2 || s1.MatchedBytes != 2001 || s1.Title != "The Show" || s1.NextDue != NextDueWhileCached {
		t.Errorf("season 1: %+v", s1)
	}
	if s2.Season != 2 || s2.Outcome != OutcomeNone || s2.Releases != 8 || s2.MatchedFiles != 0 || s2.NextDue != s2.At+equivEmpty1 {
		t.Errorf("season 2: %+v", s2)
	}

	// At once again: the pace holds the search; what was found was re-checked with TorBox.
	if _, err := c.s.CheckSeries(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if r := recent(t, c)[0]; r.Outcome != OutcomeRechecked || r.Reason != ReasonPace || r.Season != 0 || r.MatchedFiles != 2 {
		t.Errorf("paced check of a show with releases found: %+v", r)
	}
	// The film: paced, nothing found.
	if _, err := c.s.CheckMovie(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if r := recent(t, c)[0]; r.Outcome != OutcomeSkipped || r.Reason != ReasonPace {
		t.Errorf("paced check of a film: %+v", r)
	}
	// Keep local, and anime: skipped, and say why.
	if err := c.s.SetKeepLocal(ctx, MediaMovie, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.CheckMovie(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if r := recent(t, c)[0]; r.Outcome != OutcomeSkipped || r.Reason != ReasonKeepLocal {
		t.Errorf("kept local: %+v", r)
	}
	exec(t, c.db, `UPDATE series SET series_type = 'anime' WHERE id = 10`)
	if _, err := c.s.CheckSeries(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if r := recent(t, c)[0]; r.Outcome != OutcomeSkipped || r.Reason != ReasonAnime || r.Media != MediaSeries {
		t.Errorf("anime: %+v", r)
	}
}

// A release TorBox no longer has is recorded as re-checked and dropped: searched again now.
func TestActivityDroppedRelease(t *testing.T) {
	c := newPaceClock(t)
	addSizedFilm(t, c, 1, 300)
	exec(t, c.db, `UPDATE movies SET cache_state = 'equivalent' WHERE id = 1`)
	exec(t, c.db, `INSERT INTO debrid_equivalents (kind, row_id, info_hash) VALUES ('movie', 1, ?)`, h('f'))
	if _, err := c.s.Sweep(context.Background(), Scope{}); err != nil {
		t.Fatal(err)
	}
	got := recent(t, c)
	if len(got) != 1 || got[0].Outcome != OutcomeRechecked || got[0].Reason != ReasonDropped || got[0].Source != SourceLibrary || got[0].TitleID != 1 {
		t.Fatalf("dropped: %+v", got)
	}
}

func TestActivityPruned(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	for i := 0; i < equivActivityKeep+15; i++ {
		c.s.recordActivity(ctx, equivActivity{unit: EquivUnit{Media: MediaMovie, TitleID: int64(i + 1)}, source: SourceLibrary, outcome: OutcomeNone})
	}
	var n int
	var lo, hi int64
	if err := c.db.QueryRow(`SELECT COUNT(*), MIN(title_id), MAX(title_id) FROM debrid_equiv_activity`).Scan(&n, &lo, &hi); err != nil {
		t.Fatal(err)
	}
	if n != equivActivityKeep || lo != 16 || hi != equivActivityKeep+15 {
		t.Fatalf("kept %d rows, titles %d..%d", n, lo, hi)
	}
	if r := recent(t, c); len(r) != equivRecentShown || r[0].TitleID != equivActivityKeep+15 {
		t.Fatalf("recent: %d rows, newest %d", len(r), r[0].TitleID)
	}
}

// Up next is the order the search really picks in, with one a gap by the pace clock.
func TestActivityUpNextMatchesPicker(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	for id, size := range map[int64]int64{1: 100, 2: 400, 3: 200, 4: 300, 5: 50, 6: 60} {
		addSizedFilm(t, c, id, size)
	}
	now := c.s.now().Unix()
	// 5 was searched 40 days ago and found nothing (due); 6 ten days ago (due in 20 days).
	exec(t, c.db, `INSERT INTO debrid_equiv_searches (media, title_id, season, searched_at, empty_runs) VALUES ('movie', 5, 0, ?, 1), ('movie', 6, 0, ?, 1)`,
		now-40*day, now-10*day)
	a, err := c.s.EquivActivity(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var want []int64
	for _, u := range a.Next {
		want = append(want, u.TitleID)
	}
	if len(want) != 5 || want[0] != 2 || want[4] != 5 {
		t.Fatalf("up next %v", want)
	}
	for i, u := range a.Next {
		if i > 0 && u.At-a.Next[i-1].At != 60 {
			t.Errorf("up next %d at %d, the one before at %d: want a minute apart at 60 an hour", i, u.At, a.Next[i-1].At)
		}
		if u.Title == "" || u.Gone {
			t.Errorf("up next %d unnamed: %+v", i, u)
		}
	}
	var got []int64
	for len(got) < 5 {
		q := c.tick()
		if q == nil {
			t.Fatalf("nothing searched after %v", got)
		}
		got = append(got, q.ID)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("searched %v, up next said %v", got, want)
		}
	}
	// Only 6 left, due in 20 days: up next says when.
	a, err = c.s.EquivActivity(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var six *EquivNextUnit
	for i := range a.Next {
		if a.Next[i].TitleID == 6 {
			six = &a.Next[i]
		}
	}
	if six == nil || six.At != now-10*day+equivEmpty1 || six.SearchedAt != now-10*day {
		t.Fatalf("film 6 in up next: %+v (all %+v)", six, a.Next)
	}
}

func TestActivityOverview(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	for id := int64(1); id <= 6; id++ {
		addSizedFilm(t, c, id, 100*id)
	}
	now := c.s.now().Unix()
	exec(t, c.db, `INSERT INTO debrid_equiv_searches (media, title_id, season, searched_at, empty_runs, error, found) VALUES
		('movie', 1, 0, ?, 1, '', 0),          -- searched, nothing, not due
		('movie', 2, 0, ?, 0, 'it failed', 0), -- failed, retry tomorrow
		('movie', 3, 0, ?, 1, '', 0)           -- searched 40 days ago: due`, now-day, now-3600, now-40*day)
	exec(t, c.db, `UPDATE movies SET cache_state = 'equivalent' WHERE id = 4`) // found
	if err := c.s.SetKeepLocal(ctx, MediaMovie, 5, true); err != nil {
		t.Fatal(err)
	}
	exec(t, c.db, `INSERT INTO series (id, tmdb_id, title, series_type) VALUES (10, 100, 'Anime', 'anime')`)
	exec(t, c.db, `INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, size_bytes) VALUES (10, 1, 1, 1, '/tv/a.mkv', 5), (10, 2, 1, 1, '/tv/b.mkv', 5)`)
	c.s.forgetEquivProgress()
	a, err := c.s.EquivActivity(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	o := a.Overview
	// Units searched by the picker: films 1, 2, 3, 4 and 6 (5 kept local, the anime left out).
	if o.Total != 5 || o.Searched != 2 || o.Empty != 1 || o.Failed != 1 || o.Due != 1 || o.NeverSearched != 1 || o.Found != 1 {
		t.Errorf("overview %+v", o)
	}
	if o.KeepLocal != 1 || o.Anime != 2 {
		t.Errorf("skipped: keep local %d, anime %d", o.KeepLocal, o.Anime)
	}
	if o.PerHour != 60 || o.FirstPassSeconds != 60 || o.State != StateOn || o.Waiting != "" {
		t.Errorf("pace: %+v", o)
	}
	if a.FoundTotal != 1 || len(a.Found) != 1 || a.Found[0].TitleID != 4 || a.Found[0].Files != 1 || a.Found[0].Bytes != 400 {
		t.Errorf("found %d %+v", a.FoundTotal, a.Found)
	}
	// At 10 an hour, the never-searched one takes six minutes.
	if err := c.s.SetEquivRate(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if a, _ := c.s.EquivActivity(ctx, 0); a.Overview.FirstPassSeconds != 360 {
		t.Errorf("first pass at 10 an hour: %d s", a.Overview.FirstPassSeconds)
	}
}

// A title deleted since its search still lists, as gone, with no name; the found list caps
// at the limit asked for.
func TestActivityDeletedTitleAndFoundLimit(t *testing.T) {
	c := newPaceClock(t)
	ctx := context.Background()
	for id := int64(1); id <= 3; id++ {
		addSizedFilm(t, c, id, 100*id)
		exec(t, c.db, `UPDATE movies SET cache_state = 'equivalent' WHERE id = ?`, id)
		exec(t, c.db, `INSERT INTO debrid_equivalents (kind, row_id, info_hash, release_title, found_at) VALUES ('movie', ?, ?, ?, 5)`, id, h(byte('a'+id)), "Rel."+string(rune('0'+id)))
	}
	c.s.recordActivity(ctx, equivActivity{unit: EquivUnit{Media: MediaMovie, TitleID: 99}, source: SourceLibrary, outcome: OutcomeNone})
	c.s.recordActivity(ctx, equivActivity{unit: EquivUnit{Media: MediaSeries, TitleID: 98, Season: 2}, source: SourceCheck, outcome: OutcomeNone})
	a, err := c.s.EquivActivity(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range a.Recent {
		if !r.Gone || r.Title != "" {
			t.Errorf("deleted title: %+v", r)
		}
	}
	if a.FoundTotal != 3 || len(a.Found) != 2 || a.Found[0].TitleID != 3 || a.Found[0].Release != "Rel.3" || a.Found[0].Releases != 1 {
		t.Errorf("found %d %+v", a.FoundTotal, a.Found)
	}
}

func TestActivityOff(t *testing.T) {
	s, _, _, _ := newService(t)
	if _, err := s.EquivActivity(context.Background(), 0); !errors.Is(err, ErrOff) {
		t.Fatalf("while off: %v", err)
	}
}
