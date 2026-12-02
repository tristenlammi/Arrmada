package debrid

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/scheduler"
)

// The paced library search for other cached releases (equivalents).
//
// Most of a library imported by Radarr or Sonarr has no recorded torrent, so the exact
// check can't say anything about it. This search goes through the films and seasons whose
// files aren't exact, biggest first (freeing space is the point), one indexer search at a
// time, at most EquivRate an hour (10 by default, 1 to 60, set on the Debrid card), spread
// out evenly. Where it got to is in the database, so it carries on after a restart. It runs
// while On or Paused, and never while Off (no task, no query). It only ever records what it
// found: nothing is added to TorBox, linked or deleted.
//
// When a film or season is searched again (equivDueAt):
//   - never twice before everything has been searched once (never-searched first);
//   - never while every file it has reads equivalent: what was found is re-checked by the
//     daily library check against TorBox's cache (no indexer), and a release no longer
//     cached is forgotten and its film or season searched again (recheck);
//   - a search that failed: a day later;
//   - a new title (a release date in the last 60 days, or a file imported in the last 30):
//     a day later;
//   - otherwise, after an empty search 30 days, after two in a row 60, then every 90 (a
//     search that found something, or one while the title was new, starts the count again).
//
// Keep local titles are never searched.

// EquivTask is the paced search's task name.
const EquivTask = "debrid-equivalent-search"

// Settings for the search.
const (
	keyEquivRate = "debrid.equiv_rate" // searches an hour
	keyEquivLast = "debrid.equiv_last" // unix seconds of the last search started
	// keyEquivNow is a search asked for now (Check library now); keyEquivNowAt when the last
	// such search ran: at most one a gap, however often it's asked.
	keyEquivNow   = "debrid.equiv_now"
	keyEquivNowAt = "debrid.equiv_now_at"
	// keyEquivNext is the shared clock: when the next indexer search may start (unix
	// seconds). keyEquivTitleAt is when a title's check last searched.
	keyEquivNext    = "debrid.equiv_next"
	keyEquivTitleAt = "debrid.equiv_title_at"
)

// Limits on the search rate.
const (
	EquivRateDefault = 10
	EquivRateMin     = 1
	EquivRateMax     = 60
)

// How long a film or season is left before it's searched again: after a search that found
// nothing, equivEmpty1 (once), equivEmpty2 (twice in a row), then equivEmptyN; a new title
// (equivReleaseWindow / equivImportWindow) and a failed search, equivRetry.
const (
	day                = int64(24 * time.Hour / time.Second)
	equivEmpty1        = 30 * day
	equivEmpty2        = 60 * day
	equivEmptyN        = 90 * day
	equivRetry         = day
	equivReleaseWindow = 60 * day // a release (cinema, digital, disc, or an episode's air date) this recent
	equivImportWindow  = 30 * day // a file imported this recently
	equivTimeout       = 5 * time.Minute
	equivGrace         = 5 // seconds
)

// ErrBadRate is a search rate outside EquivRateMin…EquivRateMax.
var ErrBadRate = errors.New("searches an hour must be between " + strconv.Itoa(EquivRateMin) + " and " + strconv.Itoa(EquivRateMax))

// EquivRate is the searches an hour the library search may make.
func (s *Service) EquivRate(ctx context.Context) int {
	n, err := strconv.Atoi(s.Settings.Get(ctx, keyEquivRate, ""))
	if err != nil || n < EquivRateMin || n > EquivRateMax {
		return EquivRateDefault
	}
	return n
}

// SetEquivRate saves the searches an hour (only while On or Paused).
func (s *Service) SetEquivRate(ctx context.Context, n int) error {
	if !s.Active(ctx) {
		return ErrOff
	}
	if n < EquivRateMin || n > EquivRateMax {
		return ErrBadRate
	}
	if err := s.Settings.Set(ctx, keyEquivRate, strconv.Itoa(n)); err != nil {
		return err
	}
	defer s.forgetEquivProgress() // up next's times follow the pace
	// A faster pace counts from the last search at once, not from the clock the slower one
	// set.
	last, _ := strconv.ParseInt(s.Settings.Get(ctx, keyEquivLast, ""), 10, 64)
	if next := s.equivNext(ctx); last > 0 && next > last+s.equivGap(ctx) {
		_ = s.Settings.Set(ctx, keyEquivNext, strconv.FormatInt(last+s.equivGap(ctx), 10))
	}
	return nil
}

// equivState is the in-memory side of the search: one search at a time (the library
// search's or a title check's).
type equivState struct {
	once sync.Once
	sem  chan struct{}
	// The account check's back-off while it fails (accountUsable).
	amu       sync.Mutex
	acctRetry time.Time
	acctBad   bool
	// The card's progress, kept a minute (EquivProgress).
	pmu        sync.Mutex
	progress   *EquivProgress
	progressAt time.Time
	// The card's up next, kept as long (it walks the whole library too).
	next   []EquivNextUnit
	nextAt time.Time
}

func (e *equivState) init() { e.once.Do(func() { e.sem = make(chan struct{}, 1) }) }

// try takes the turn if it's free.
func (e *equivState) try() bool {
	e.init()
	select {
	case e.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// wait takes the turn, giving up when ctx ends.
func (e *equivState) wait(ctx context.Context) bool {
	e.init()
	select {
	case e.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *equivState) release() { <-e.sem }

// EquivUnit is one film or season the search may look at.
type EquivUnit struct {
	Media   string
	TitleID int64
	Season  int
	Bytes   int64
}

// unitsSQL lists the films and seasons with a local file that isn't exact (keep-local
// titles left out), with their size, how many files they have and how many of those read
// equivalent, and their last search.
const unitsSQL = `
WITH files AS (
	SELECT 'movie' AS media, id AS title_id, 0 AS season,
	       COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0) AS bytes,
	       cache_state = 'equivalent' AS eq
	  FROM movies WHERE has_file = 1 AND movie_file_path != '' AND source = 'local' AND cache_state != 'exact'
	UNION ALL
	SELECT 'movie', movie_id, 0, size_bytes, cache_state = 'equivalent'
	  FROM movie_versions WHERE has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact'
	UNION ALL
	SELECT 'series', series_id, season_number, MAX(size_bytes), MIN(cache_state = 'equivalent')
	  FROM episodes WHERE has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact' AND season_number > 0
	   AND series_id NOT IN (SELECT id FROM series WHERE series_type = 'anime') -- only same-file swaps for anime
	 GROUP BY series_id, season_number, file_path
), units AS (
	SELECT media, title_id, season, SUM(bytes) AS bytes, COUNT(*) AS n, SUM(eq) AS eq FROM files
	 WHERE NOT EXISTS (SELECT 1 FROM debrid_keep_local k WHERE k.media = files.media AND k.title_id = files.title_id)
	 GROUP BY media, title_id, season
)
SELECT u.media, u.title_id, u.season, u.bytes, u.n, u.eq, COALESCE(x.searched_at, 0), COALESCE(x.error, ''),
       COALESCE(x.found, 0), COALESCE(x.empty_runs, 0), COALESCE(x.recheck, 0)
  FROM units u LEFT JOIN debrid_equiv_searches x ON x.media = u.media AND x.title_id = u.title_id AND x.season = u.season`

// unitRow is one row of unitsSQL.
type unitRow struct {
	EquivUnit
	files, equiv int   // files, and of those how many read equivalent
	at           int64 // last searched (0: never)
	err          string
	found        int
	runs         int // empty searches in a row
	recheck      bool
}

func scanUnit(rows *sql.Rows) (unitRow, error) {
	var r unitRow
	var recheck int
	err := rows.Scan(&r.Media, &r.TitleID, &r.Season, &r.Bytes, &r.files, &r.equiv, &r.at, &r.err, &r.found, &r.runs, &recheck)
	r.recheck = recheck != 0
	return r, err
}

// allFound reports a film or season whose every file reads equivalent: it isn't searched
// on the indexers again; the daily library check re-checks what was found.
func (r unitRow) allFound() bool { return r.files > 0 && r.equiv >= r.files }

// equivBackoff is how long a film or season waits after runs empty searches in a row (0:
// the last one found something).
func equivBackoff(runs int) int64 {
	switch {
	case runs <= 1:
		return equivEmpty1
	case runs == 2:
		return equivEmpty2
	}
	return equivEmptyN
}

// equivDueAt is when a unit is due for a search (unix seconds; 0 at once). fresh: the title
// is new (equivReleaseWindow / equivImportWindow).
func equivDueAt(r unitRow, fresh bool) int64 {
	switch {
	case r.at == 0 || r.recheck:
		return 0
	case r.err != "" || fresh:
		return r.at + equivRetry
	}
	return r.at + equivBackoff(r.runs)
}

// unitKey names a film (season 0) or a season.
type unitKey struct {
	media  string
	id     int64
	season int
}

func (u EquivUnit) key() unitKey { return unitKey{u.Media, u.TitleID, u.Season} }

// sqlTime is a time as SQLite's CURRENT_TIMESTAMP writes it (UTC).
func sqlTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

// freshUnits is the films and seasons that are new now: a film with a cinema, digital or
// disc release (or its main release date) in the last equivReleaseWindow, a season with an
// episode that aired then, or either with a file imported in the last equivImportWindow. A
// read that fails counts as "not new" (the normal pace).
func (s *Service) freshUnits(ctx context.Context, now time.Time) map[unitKey]bool {
	out := map[unitKey]bool{}
	from := now.Add(-time.Duration(equivReleaseWindow) * time.Second).UTC().Format("2006-01-02")
	to := now.UTC().Format("2006-01-02")
	date := func(path string) string {
		return `substr(COALESCE(json_extract(extra_json, '` + path + `'), ''), 1, 10) BETWEEN ?1 AND ?2`
	}
	if rows, err := s.DB.QueryContext(ctx, `SELECT id FROM movies WHERE extra_json != '' AND json_valid(extra_json) AND (`+
		date("$.release_date")+` OR `+date("$.releases.cinema.date")+` OR `+date("$.releases.digital.date")+` OR `+date("$.releases.physical.date")+`)`, from, to); err == nil {
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				out[unitKey{MediaMovie, id, 0}] = true
			}
		}
		rows.Close()
	}
	if rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT series_id, season_number FROM episodes
		WHERE season_number > 0 AND air_date != '' AND substr(air_date, 1, 10) BETWEEN ? AND ?`, from, to); err == nil {
		for rows.Next() {
			var id int64
			var n int
			if rows.Scan(&id, &n) == nil {
				out[unitKey{MediaSeries, id, n}] = true
			}
		}
		rows.Close()
	}
	// Recent imports: a film's by its track, else by the path the import placed (a file, or
	// the folder a season pack went into).
	rows, err := s.DB.QueryContext(ctx, `SELECT target_path, movie_id FROM imports
		WHERE removed = 0 AND imported_at BETWEEN ? AND ?`, sqlTime(now.Add(-time.Duration(equivImportWindow)*time.Second)), sqlTime(now))
	if err != nil {
		return out
	}
	paths := map[string]bool{}
	for rows.Next() {
		var p string
		var movie int64
		if rows.Scan(&p, &movie) != nil {
			continue
		}
		if movie > 0 {
			out[unitKey{MediaMovie, movie, 0}] = true
		} else if p != "" {
			paths[filepath.Clean(p)] = true
		}
	}
	rows.Close()
	if len(paths) == 0 {
		return out
	}
	// under reports a path that is an import's target or inside one.
	under := func(p string) bool {
		for p = filepath.Clean(p); ; {
			if paths[p] {
				return true
			}
			up := filepath.Dir(p)
			if up == p {
				return false
			}
			p = up
		}
	}
	for _, q := range []struct {
		sql    string
		series bool
	}{
		{`SELECT id, 0, movie_file_path FROM movies WHERE has_file = 1 AND movie_file_path != ''`, false},
		{`SELECT movie_id, 0, file_path FROM movie_versions WHERE has_file = 1 AND file_path != ''`, false},
		{`SELECT series_id, season_number, file_path FROM episodes WHERE has_file = 1 AND file_path != '' AND season_number > 0`, true},
	} {
		rows, err := s.DB.QueryContext(ctx, q.sql)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id int64
			var n int
			var p string
			if rows.Scan(&id, &n, &p) != nil {
				continue
			}
			switch {
			case q.series && under(p):
				out[unitKey{MediaSeries, id, n}] = true
			case !q.series && paths[filepath.Clean(p)]:
				out[unitKey{MediaMovie, id, 0}] = true
			}
		}
		rows.Close()
	}
	return out
}

// equivPickOrder is the order the search picks in: never searched first, then the longest
// ago, then the biggest. A big library's first pass reaches everything before anything is
// searched twice.
const equivPickOrder = ` ORDER BY COALESCE(x.searched_at, 0) > 0, COALESCE(x.searched_at, 0), u.bytes DESC, u.media, u.title_id, u.season`

// equivCandidates walks the films and seasons in the order the search picks them, calling
// visit with each one the search may pick and when it's due (0: at once). Films and seasons
// whose every file reads equivalent are left out: the daily library check re-checks them.
// The titles that are new are read once, and only when a searched one is reached. visit
// answers false to stop.
func (s *Service) equivCandidates(ctx context.Context, visit func(r unitRow, due int64) bool) error {
	rows, err := s.DB.QueryContext(ctx, unitsSQL+equivPickOrder)
	if err != nil {
		return err
	}
	defer rows.Close()
	var fresh map[unitKey]bool
	for rows.Next() {
		r, err := scanUnit(rows)
		if err != nil {
			return err
		}
		if r.allFound() {
			continue // re-checked by the daily library check, not searched again
		}
		var due int64
		if r.at != 0 {
			if fresh == nil {
				fresh = s.freshUnits(ctx, s.now()) // read once, and only when everything was searched once
			}
			due = equivDueAt(r, fresh[r.key()])
		}
		if !visit(r, due) {
			return nil
		}
	}
	return rows.Err()
}

// nextEquivUnit is the film or season due for a search, ok false when none is.
func (s *Service) nextEquivUnit(ctx context.Context) (EquivUnit, bool, error) {
	now := s.now().Unix()
	var out EquivUnit
	ok := false
	err := s.equivCandidates(ctx, func(r unitRow, due int64) bool {
		if now >= due {
			out, ok = r.EquivUnit, true
			return false
		}
		return true
	})
	if err != nil {
		return EquivUnit{}, false, err
	}
	return out, ok, nil
}

// EquivProgress is the library search's progress, for the Debrid card.
type EquivProgress struct {
	PerHour int `json:"per_hour"`
	// Total is the films and seasons with a file that isn't cached exactly; Searched how
	// many of them have been searched and aren't due again yet.
	Total    int `json:"total"`
	Searched int `json:"searched"`
	// Found is how many films and seasons have a cached copy of another release, and
	// FoundFiles / FoundBytes the files (local size) it would serve.
	Found      int   `json:"found"`
	FoundFiles int   `json:"found_files"`
	FoundBytes int64 `json:"found_bytes"`
	LastAt     int64 `json:"last_at,omitempty"` // unix seconds of the last search
	// Failed: how many of the recent searches failed (they're tried again in a day).
	Failed int `json:"failed,omitempty"`
	// Of Total: never searched yet (the first pass), searched before and due again now, and
	// searched, nothing found and not due again yet.
	NeverSearched int `json:"never_searched,omitempty"`
	Due           int `json:"due,omitempty"`
	Empty         int `json:"empty,omitempty"`
	// Films and seasons not cached exactly that the search skips (not in Total): Keep local
	// titles, and anime seasons (only same-file swaps).
	KeepLocal int `json:"keep_local,omitempty"`
	Anime     int `json:"anime,omitempty"`
}

// equivProgressTTL is how long the card's progress is reused: it reads the whole library.
const equivProgressTTL = time.Minute

// EquivProgress reads the search's progress (at most once a minute; the rate is always
// current). Only while On or Paused.
func (s *Service) EquivProgress(ctx context.Context) *EquivProgress {
	if !s.Active(ctx) {
		return nil
	}
	s.equiv.pmu.Lock()
	defer s.equiv.pmu.Unlock()
	if p := s.equiv.progress; p != nil && s.now().Sub(s.equiv.progressAt) < equivProgressTTL && !s.now().Before(s.equiv.progressAt) {
		out := *p
		out.PerHour = s.EquivRate(ctx)
		out.LastAt, _ = strconv.ParseInt(s.Settings.Get(ctx, keyEquivLast, ""), 10, 64)
		return &out
	}
	p := s.readEquivProgress(ctx)
	s.equiv.progress, s.equiv.progressAt = p, s.now()
	cp := *p
	return &cp
}

// forgetEquivProgress drops the cached progress (a search or a title check changed it).
func (s *Service) forgetEquivProgress() {
	s.equiv.pmu.Lock()
	s.equiv.progress = nil
	s.equiv.next = nil
	s.equiv.pmu.Unlock()
}

func (s *Service) readEquivProgress(ctx context.Context) *EquivProgress {
	p := &EquivProgress{PerHour: s.EquivRate(ctx)}
	p.LastAt, _ = strconv.ParseInt(s.Settings.Get(ctx, keyEquivLast, ""), 10, 64)
	nowT := s.now()
	now := nowT.Unix()
	fresh := s.freshUnits(ctx, nowT)
	rows, err := s.DB.QueryContext(ctx, unitsSQL)
	if err != nil {
		return p
	}
	for rows.Next() {
		r, err := scanUnit(rows)
		if err != nil {
			continue
		}
		p.Total++
		switch {
		case r.allFound():
			p.Searched++
		case r.at > 0 && now < equivDueAt(r, fresh[r.key()]):
			switch {
			case r.err != "":
				p.Failed++
			case r.found == 0:
				p.Searched++
				p.Empty++
			default:
				p.Searched++
			}
		case r.at == 0:
			p.NeverSearched++
		default:
			p.Due++
		}
	}
	rows.Close()
	_ = s.DB.QueryRowContext(ctx, equivSkippedSQL).Scan(&p.KeepLocal, &p.Anime)
	// What's been found: files reading equivalent with a recorded release, and the films and
	// seasons they belong to.
	_ = s.DB.QueryRowContext(ctx, `
		WITH f AS (
			SELECT 'movie' AS media, id AS title_id, 0 AS season,
			       COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0) AS bytes
			  FROM movies WHERE cache_state = 'equivalent' AND source = 'local' AND has_file = 1
			UNION ALL
			SELECT 'movie', movie_id, 0, size_bytes FROM movie_versions WHERE cache_state = 'equivalent' AND source = 'local' AND has_file = 1
			UNION ALL
			SELECT 'series', series_id, season_number, MAX(size_bytes) FROM episodes
			 WHERE cache_state = 'equivalent' AND source = 'local' AND has_file = 1 GROUP BY series_id, season_number, file_path
		)
		SELECT COUNT(DISTINCT media || ':' || title_id || ':' || season), COUNT(*), COALESCE(SUM(bytes), 0) FROM f`).Scan(&p.Found, &p.FoundFiles, &p.FoundBytes)
	return p
}

// noteSearched records a search of one film or season. fresh: the title is new, so an empty
// search doesn't count towards the longer waits.
func (s *Service) noteSearched(ctx context.Context, u EquivUnit, found int, serr error, fresh bool) {
	e := ""
	if serr != nil {
		e = serr.Error()
		if len(e) > 300 {
			e = e[:300]
		}
	}
	// Empty searches in a row: a failed search doesn't count either way; one that found
	// something, or one while the title is new, starts the count again.
	runs := 1
	if e != "" || found > 0 || fresh {
		runs = 0
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO debrid_equiv_searches (media, title_id, season, searched_at, found, error, empty_runs, recheck)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT(media, title_id, season) DO UPDATE SET searched_at = excluded.searched_at, found = excluded.found,
			error = excluded.error, recheck = 0,
			empty_runs = CASE WHEN excluded.error != '' THEN debrid_equiv_searches.empty_runs
			                  WHEN excluded.found > 0 OR ? THEN 0
			                  ELSE debrid_equiv_searches.empty_runs + 1 END`,
		u.Media, u.TitleID, u.Season, s.now().Unix(), found, e, runs, fresh); err != nil {
		s.log().Warn("debrid: couldn't record a search for other releases", "err", err)
	}
}

// noteTitleSearched records a title's Check TorBox as a search of its film, or of each of
// its seasons that was searched (a failed one gets the day's retry; one the cap left out
// isn't stamped), so the library search doesn't do them again soon.
func (s *Service) noteTitleSearched(ctx context.Context, q EquivalentQuery, res EquivalentResult, serr error) {
	fresh := s.freshUnits(ctx, s.now())
	if q.Media == MediaMovie {
		u := EquivUnit{Media: MediaMovie, TitleID: q.ID}
		s.noteSearched(ctx, u, len(res.Rows), serr, fresh[u.key()])
		if res.Queries > 0 || serr != nil {
			rec := res.recorded[0]
			s.recordSearch(ctx, SourceCheck, u, res.Stats, rec.files, rec.bytes, serr, fresh[u.key()])
		}
		return
	}
	found := map[int]int{}
	if serr == nil {
		for _, r := range res.Rows {
			found[r.Season]++
		}
	}
	for _, n := range res.Seasons {
		// Searched, but what came after (TorBox's check, the record) failed: retried in a day.
		u := EquivUnit{Media: MediaSeries, TitleID: q.ID, Season: n}
		s.noteSearched(ctx, u, found[n], serr, fresh[u.key()])
		st, ok := res.SeasonStats[n]
		if !ok && len(res.Seasons) == 1 {
			st = res.Stats
		}
		rec := res.recorded[n]
		if serr != nil {
			rec = foundCount{}
		}
		s.recordSearch(ctx, SourceCheck, u, st, rec.files, rec.bytes, serr, fresh[u.key()])
	}
	for _, n := range res.Failed {
		u := EquivUnit{Media: MediaSeries, TitleID: q.ID, Season: n}
		failed := errors.New("the search failed")
		s.noteSearched(ctx, u, 0, failed, false)
		s.recordSearch(ctx, SourceCheck, u, EquivalentStats{}, 0, 0, errors.New("the indexer search failed"), false)
	}
}

// forgetSearches forgets when a title's film or seasons were last searched, so the library
// search takes it up again among the never-searched (Keep local taken off).
func (s *Service) forgetSearches(ctx context.Context, media string, id int64) {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_equiv_searches WHERE media = ? AND title_id = ?`, media, id); err != nil {
		s.log().Warn("debrid: couldn't reset the search for other releases", "err", err)
	}
	s.forgetEquivProgress()
}

// The pace is one shared clock (keyEquivNext: when the next search may start), moved on by
// every indexer search the library search or a title check makes: an hour / EquivRate per
// search. A search asked for now (Run now, Check library now) may start early, at most once
// a gap, and moves the clock on like any other.

// equivSkew is how far in the future a recorded next time may be before it's taken for a
// changed clock and ignored.
const equivSkew = int64(2 * 24 * time.Hour / time.Second)

// accountRetry is how long the library search waits before asking TorBox's account again
// after the check failed.
const accountRetry = 15 * time.Minute

func (s *Service) equivGap(ctx context.Context) int64 { return int64(3600 / s.EquivRate(ctx)) }

func (s *Service) equivNext(ctx context.Context) int64 {
	n, _ := strconv.ParseInt(s.Settings.Get(ctx, keyEquivNext, ""), 10, 64)
	return n
}

// paceDue reports whether a search may start now by the shared clock.
func (s *Service) paceDue(ctx context.Context, now int64) bool {
	next := s.equivNext(ctx)
	return next <= 0 || now >= next-equivGrace || next-now > equivSkew
}

// stampPace moves the shared clock on by queries searches made now.
func (s *Service) stampPace(ctx context.Context, now int64, queries int) {
	if queries < 1 {
		queries = 1
	}
	next := s.equivNext(ctx)
	if next < now || next-now > equivSkew {
		next = now
	}
	next += int64(queries) * s.equivGap(ctx)
	if err := s.Settings.Set(ctx, keyEquivNext, strconv.FormatInt(next, 10)); err != nil {
		s.log().Warn("debrid: couldn't record the search pace", "err", err)
	}
	_ = s.Settings.Set(ctx, keyEquivLast, strconv.FormatInt(now, 10))
}

// accountUsable reports whether TorBox can be asked now: no outage pause, and the account
// check passes (asked at most every accountRetry while it's failing). A change either way
// is logged once.
func (s *Service) accountUsable(ctx context.Context) bool {
	now := s.now()
	s.equiv.amu.Lock()
	retry := s.equiv.acctRetry
	s.equiv.amu.Unlock()
	ok, why := true, ""
	switch {
	case s.outage():
		ok, why = false, "TorBox isn't answering"
	case now.Before(retry):
		return false
	default:
		actx, cancel := context.WithTimeout(ctx, pickTimeout)
		acct, err := s.Provider.Account(actx)
		cancel()
		switch {
		case err != nil:
			ok, why = false, err.Error()
		case !acct.Paid:
			ok, why = false, ErrFreePlan.Error()
		}
	}
	s.equiv.amu.Lock()
	defer s.equiv.amu.Unlock()
	if ok {
		if s.equiv.acctBad {
			s.log().Info("debrid: TorBox answers again; the search for other releases carries on")
		}
		s.equiv.acctBad, s.equiv.acctRetry = false, time.Time{}
		return true
	}
	if !s.equiv.acctBad {
		s.log().Warn("debrid: the search for other releases waits: TorBox's account can't be checked", "err", why)
	}
	s.equiv.acctBad = true
	if why != "TorBox isn't answering" {
		s.equiv.acctRetry = now.Add(accountRetry)
	}
	return false
}

// SearchEquivalentsIfDue is the task: at most one search, when the shared clock allows.
// Never while Off. Run now (or Check library now) searches at once, at most once a gap.
func (s *Service) SearchEquivalentsIfDue(ctx context.Context) error {
	if !s.Active(ctx) || s.equivalentFinder() == nil {
		return nil
	}
	if !s.equiv.try() {
		return nil // one is running
	}
	defer s.equiv.release()
	now := s.now().Unix()
	gap := s.equivGap(ctx)
	due := s.paceDue(ctx, now)
	asked := scheduler.TriggerOf(ctx) == scheduler.TriggerManual || s.Settings.Get(ctx, keyEquivNow, "") != ""
	if !due {
		nowAt, _ := strconv.ParseInt(s.Settings.Get(ctx, keyEquivNowAt, ""), 10, 64)
		if !asked {
			return nil
		}
		if nowAt > 0 && now >= nowAt && now-nowAt < gap-equivGrace {
			// Asked again within the gap: answered (too soon), not kept for later.
			_ = s.Settings.Set(ctx, keyEquivNow, "")
			return nil
		}
	}
	// TorBox out, or the account not usable: no indexer search is spent on a check that
	// can't be made, and nothing is stamped.
	if !s.accountUsable(ctx) {
		return nil
	}
	u, ok, err := s.nextEquivUnit(ctx)
	if err != nil {
		return err
	}
	if !ok {
		if asked {
			_ = s.Settings.Set(ctx, keyEquivNow, "") // nothing to search: the ask is spent
		}
		return nil
	}
	// The clock moves on before the search, so a crash or a search that hangs never makes
	// the next tick search again at once.
	s.stampPace(ctx, now, 1)
	if asked {
		_ = s.Settings.Set(ctx, keyEquivNow, "")
		if !due {
			_ = s.Settings.Set(ctx, keyEquivNowAt, strconv.FormatInt(now, 10))
		}
	}
	defer s.forgetEquivProgress()
	sctx, cancel := context.WithTimeout(ctx, equivTimeout)
	defer cancel()
	q := EquivalentQuery{Media: u.Media, ID: u.TitleID, Season: u.Season}
	n, bytes, res, serr := s.findEquivalents(sctx, q)
	if serr != nil && ctx.Err() != nil {
		return ctx.Err() // stopped (Off, shutdown): not a failed search
	}
	if res.Queries > 1 {
		s.stampPace(context.WithoutCancel(ctx), now, res.Queries-1)
	}
	bg := context.WithoutCancel(ctx)
	fresh := s.freshUnits(bg, s.now())[u.key()]
	s.noteSearched(bg, u, n, serr, fresh)
	s.recordSearch(bg, SourceLibrary, u, res.Stats, n, bytes, serr, fresh)
	st := res.Stats
	s.log().Info("debrid: searched for other cached releases", "media", u.Media, "id", u.TitleID, "season", u.Season,
		"releases", st.Releases, "in_profile", st.Eligible, "cached_on_torbox", st.Cached, "matched", st.Matched,
		"found_files", n, "found_bytes", bytes, "err", serr)
	return nil
}

// titleCheckWait is how long a title's Check TorBox must wait before it may search the
// indexers for other releases again (one a gap, whatever title), 0 when it may now.
func (s *Service) titleCheckWait(ctx context.Context, now int64) int64 {
	at, _ := strconv.ParseInt(s.Settings.Get(ctx, keyEquivTitleAt, ""), 10, 64)
	gap := s.equivGap(ctx)
	if at <= 0 || now < at || now-at >= gap-equivGrace {
		return 0
	}
	return gap - (now - at)
}

// ContinueEquivalents asks the next tick to search at once ("Check library now"): at most
// one such search a gap, however often it's asked.
func (s *Service) ContinueEquivalents(ctx context.Context) {
	if s.Active(ctx) {
		_ = s.Settings.Set(ctx, keyEquivNow, "1")
	}
}

// syncEquivTask registers or unregisters the search task with the switch, on the serving
// scheduler beside the keeper (the caller holds taskMu).
func (s *Service) syncEquivTask(active bool) {
	switch {
	case active && !s.equivRegistered:
		// Ticks every minute; each tick searches only when the rate allows (EquivRate).
		s.serveSched.Register(EquivTask, time.Minute, false, s.SearchEquivalentsIfDue,
			scheduler.Label("Search for other TorBox copies"),
			scheduler.Description("Searches your indexers, a few films or seasons an hour (set on the Debrid card), for another release TorBox has cached that your quality profile accepts, for files TorBox doesn't have exactly. Everything is searched once before anything twice, biggest first. Where nothing was found it looks again after 30 days, then 60, then every 90 (a day for new titles); where something was found it doesn't search again while TorBox still has it (the daily library check looks). Keep local titles are skipped. Information only: it never downloads, links or deletes anything. Only listed while TorBox is on or paused."))
		s.equivRegistered = true
	case !active && s.equivRegistered:
		s.serveSched.Unregister(EquivTask)
		s.equivRegistered = false
	}
}
