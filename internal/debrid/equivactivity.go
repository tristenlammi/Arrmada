package debrid

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/tristenlammi/arrmada/internal/connstatus"
)

// What the search for other releases did and will do, for the Debrid card
// (docs/roadmap/DEBRID.md, "As built (search info)"). Read only: each search the library
// search or a title check makes is recorded (debrid_equiv_activity, the last
// equivActivityKeep), and the card reads it back with the overview, what's next and what
// was found. Nothing here asks an indexer or TorBox, and nothing acts on what it reads.

// Outcomes of a recorded search.
const (
	OutcomeFound     = "found"     // a cached release was recorded for at least one file
	OutcomeNone      = "none"      // searched, nothing cached that the profile accepts
	OutcomeFailed    = "failed"    // the search failed (tried again in a day)
	OutcomeSkipped   = "skipped"   // a title check that didn't search (Reason says why)
	OutcomeRechecked = "rechecked" // what was found was checked with TorBox, not searched
)

// Why a title check didn't search, or what a re-check found.
const (
	ReasonKeepLocal = "keep_local" // the title is set to Keep local
	ReasonAnime     = "anime"      // anime: only same-file swaps
	ReasonPace      = "pace"       // the pace: a search ran for a title moments ago
	ReasonDropped   = "dropped"    // TorBox no longer has the release found: searched again
)

// Sources of a recorded search.
const (
	SourceLibrary = "library" // the paced library search, and the daily library check
	SourceCheck   = "check"   // a title's Check TorBox
)

// equivActivityKeep is how many recorded searches are kept.
const equivActivityKeep = 500

// NextDueWhileCached is a next_due that means "not searched again while TorBox has what was
// found" (the daily library check re-checks it).
const NextDueWhileCached = -1

// equivActivity is one recorded search.
type equivActivity struct {
	unit    EquivUnit
	source  string
	outcome string
	reason  string
	stats   EquivalentStats
	files   int
	bytes   int64
	err     string
	nextDue int64
	fresh   bool
}

// activityError is a failed search's error as the card shows it: no URL queries or keys,
// and short.
func activityError(err error) string {
	if err == nil {
		return ""
	}
	e := connstatus.Redact(err.Error())
	if r := []rune(e); len(r) > 200 {
		e = string(r[:199]) + "…"
	}
	return e
}

// recordActivity writes one search and drops all but the most recent equivActivityKeep.
// A failure is logged; the search itself stands.
func (s *Service) recordActivity(ctx context.Context, a equivActivity) {
	fresh := 0
	if a.fresh {
		fresh = 1
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO debrid_equiv_activity
		(media, title_id, season, at, source, outcome, reason, releases, in_profile, cached, matched, matched_files, matched_bytes, error, next_due, fresh)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.unit.Media, a.unit.TitleID, a.unit.Season, s.now().Unix(), a.source, a.outcome, a.reason,
		a.stats.Releases, a.stats.Eligible, a.stats.Cached, a.stats.Matched, a.files, a.bytes, a.err, a.nextDue, fresh); err != nil {
		s.log().Warn("debrid: couldn't record a search for the Debrid card", "err", err)
		return
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_equiv_activity WHERE id <= (SELECT id FROM debrid_equiv_activity ORDER BY id DESC LIMIT 1 OFFSET ?)`, equivActivityKeep); err != nil {
		s.log().Warn("debrid: couldn't prune the recorded searches", "err", err)
	}
}

// recordSearch records a search of one film or season just noted (noteSearched): its
// outcome from what it found, and when it's next due.
func (s *Service) recordSearch(ctx context.Context, source string, u EquivUnit, st EquivalentStats, files int, bytes int64, serr error, fresh bool) {
	a := equivActivity{unit: u, source: source, stats: st, files: files, bytes: bytes, fresh: fresh}
	switch {
	case serr != nil:
		a.outcome, a.err = OutcomeFailed, activityError(serr)
	case files > 0:
		a.outcome = OutcomeFound
	default:
		a.outcome = OutcomeNone
	}
	a.nextDue = s.unitNextDue(ctx, u, fresh)
	s.recordActivity(ctx, a)
}

// unitNextDue is when the search will look at a film or season again, read back from what
// was just noted: NextDueWhileCached when every file reads equivalent, 0 when unknown.
func (s *Service) unitNextDue(ctx context.Context, u EquivUnit, fresh bool) int64 {
	r := unitRow{EquivUnit: u}
	var recheck int
	err := s.DB.QueryRowContext(ctx, `SELECT searched_at, error, found, empty_runs, recheck FROM debrid_equiv_searches
		WHERE media = ? AND title_id = ? AND season = ?`, u.Media, u.TitleID, u.Season).Scan(&r.at, &r.err, &r.found, &r.runs, &recheck)
	if err != nil {
		return 0
	}
	r.recheck = recheck != 0
	r.files, r.equiv = s.unitFiles(ctx, u)
	if r.allFound() {
		return NextDueWhileCached
	}
	return equivDueAt(r, fresh)
}

// unitFiles counts a film's or season's local files that aren't exact, and of those the
// ones reading equivalent, as unitsSQL counts them.
func (s *Service) unitFiles(ctx context.Context, u EquivUnit) (files, equiv int) {
	var q string
	args := []any{u.TitleID}
	if u.Media == MediaMovie {
		q = `SELECT COUNT(*), COALESCE(SUM(eq), 0) FROM (
			SELECT cache_state = 'equivalent' AS eq FROM movies WHERE id = ? AND has_file = 1 AND movie_file_path != '' AND source = 'local' AND cache_state != 'exact'
			UNION ALL
			SELECT cache_state = 'equivalent' FROM movie_versions WHERE movie_id = ? AND has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact')`
		args = append(args, u.TitleID)
	} else {
		q = `SELECT COUNT(*), COALESCE(SUM(eq), 0) FROM (
			SELECT MIN(cache_state = 'equivalent') AS eq FROM episodes
			 WHERE series_id = ? AND season_number = ? AND has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact'
			 GROUP BY file_path)`
		args = append(args, u.Season)
	}
	_ = s.DB.QueryRowContext(ctx, q, args...).Scan(&files, &equiv)
	return files, equiv
}

// foundFor is the local files (and size) of a title that read equivalent now: what a title
// check that couldn't search re-checked with TorBox.
func (s *Service) foundFor(ctx context.Context, media string, id int64) (files int, bytes int64) {
	q := `SELECT COUNT(*), COALESCE(SUM(b), 0) FROM (
		SELECT COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0) AS b
		  FROM movies WHERE id = ?1 AND cache_state = 'equivalent' AND source = 'local' AND has_file = 1
		UNION ALL
		SELECT size_bytes FROM movie_versions WHERE movie_id = ?1 AND cache_state = 'equivalent' AND source = 'local' AND has_file = 1)`
	if media == MediaSeries {
		q = `SELECT COUNT(*), COALESCE(SUM(b), 0) FROM (
			SELECT MAX(size_bytes) AS b FROM episodes WHERE series_id = ?1 AND cache_state = 'equivalent' AND source = 'local' AND has_file = 1
			 GROUP BY season_number, file_path)`
	}
	_ = s.DB.QueryRowContext(ctx, q, id).Scan(&files, &bytes)
	return files, bytes
}

// recordTitleSkip records a title check that didn't search the indexers: Keep local,
// anime, or the pace. With the pace, a title with releases found reads "rechecked" (its
// check asked TorBox about them).
func (s *Service) recordTitleSkip(ctx context.Context, q EquivalentQuery, reason string) {
	u := EquivUnit{Media: q.Media, TitleID: q.ID}
	a := equivActivity{unit: u, source: SourceCheck, outcome: OutcomeSkipped, reason: reason}
	if reason == ReasonPace {
		if a.files, a.bytes = s.foundFor(ctx, q.Media, q.ID); a.files > 0 {
			a.outcome = OutcomeRechecked
		}
	}
	s.recordActivity(ctx, a)
}

// recordDropped records the films and seasons whose release found TorBox no longer has
// (the library check forgot it): each is due for a search again now.
func (s *Service) recordDropped(ctx context.Context, source string, units []EquivUnit) {
	seen := map[unitKey]bool{}
	for _, u := range units {
		if seen[u.key()] {
			continue
		}
		seen[u.key()] = true
		s.recordActivity(ctx, equivActivity{unit: u, source: source, outcome: OutcomeRechecked, reason: ReasonDropped, nextDue: s.now().Unix()})
	}
}

// ---- The card's read ----

// EquivActivity is the Debrid card's view of the search for other releases.
type EquivActivity struct {
	Overview EquivOverview       `json:"overview"`
	Recent   []EquivSearchRecord `json:"recent"`
	Next     []EquivNextUnit     `json:"next"`
	Found    []EquivFoundUnit    `json:"found"`
	// FoundTotal is every film and season found (Found is capped by the limit asked for).
	FoundTotal int `json:"found_total"`
}

// EquivOverview is the progress (EquivProgress), the pace and the first pass's estimate.
type EquivOverview struct {
	EquivProgress
	State State `json:"state"`
	// NextAt is when the pace clock lets the next search start (unix seconds; 0: now).
	NextAt int64 `json:"next_at,omitempty"`
	// FirstPassSeconds is how long searching everything never searched takes at the rate
	// (0 when everything was searched once).
	FirstPassSeconds int64 `json:"first_pass_seconds"`
	// Waiting says why the search can't run now ("" when it can).
	Waiting string `json:"waiting,omitempty"`
	// LastCheckAt is the last daily library check, which re-checks what was found.
	LastCheckAt int64 `json:"last_check_at,omitempty"`
}

// EquivTitle names the film or season a row is about, read at the time of the read.
type EquivTitle struct {
	Media   string `json:"media"`
	TitleID int64  `json:"title_id"`
	Season  int    `json:"season"`
	Title   string `json:"title"`
	Year    int    `json:"year,omitempty"`
	// Gone: the title is no longer in the library.
	Gone bool `json:"gone,omitempty"`
}

// EquivSearchRecord is one recorded search.
type EquivSearchRecord struct {
	EquivTitle
	At           int64  `json:"at"`
	Source       string `json:"source"`
	Outcome      string `json:"outcome"`
	Reason       string `json:"reason,omitempty"`
	Releases     int    `json:"releases"`
	InProfile    int    `json:"in_profile"`
	Cached       int    `json:"cached"`
	Matched      int    `json:"matched"`
	MatchedFiles int    `json:"matched_files"`
	MatchedBytes int64  `json:"matched_bytes"`
	Error        string `json:"error,omitempty"`
	NextDue      int64  `json:"next_due"`
	Fresh        bool   `json:"fresh,omitempty"`
}

// EquivNextUnit is a film or season the search will pick, in order, and when by the pace.
type EquivNextUnit struct {
	EquivTitle
	Bytes      int64 `json:"bytes"`
	SearchedAt int64 `json:"searched_at,omitempty"` // its last search (0: never)
	At         int64 `json:"at"`                    // when it's expected to be searched
}

// EquivFoundUnit is a film or season another cached release was found for.
type EquivFoundUnit struct {
	EquivTitle
	Release  string `json:"release"`
	Releases int    `json:"releases"` // different releases found across its files
	Files    int    `json:"files"`
	Bytes    int64  `json:"bytes"`
	FoundAt  int64  `json:"found_at,omitempty"`
}

// How many rows the card's lists hold.
const (
	equivRecentShown   = 25
	equivNextShown     = 5
	EquivFoundDefault  = 20
	EquivFoundMaxLimit = 200
)

// EquivActivity reads the card's view: no indexer and no TorBox call. foundLimit caps the
// found list (EquivFoundDefault when 0 or less). Only while On or Paused.
func (s *Service) EquivActivity(ctx context.Context, foundLimit int) (*EquivActivity, error) {
	if !s.Active(ctx) {
		return nil, ErrOff
	}
	if foundLimit <= 0 {
		foundLimit = EquivFoundDefault
	}
	foundLimit = min(foundLimit, EquivFoundMaxLimit)
	out := &EquivActivity{Recent: []EquivSearchRecord{}, Next: []EquivNextUnit{}, Found: []EquivFoundUnit{}}
	if p := s.EquivProgress(ctx); p != nil {
		out.Overview.EquivProgress = *p
	}
	ov := &out.Overview
	ov.State = s.State(ctx)
	now := s.now().Unix()
	if next := s.equivNext(ctx); next > now && next-now <= equivSkew {
		ov.NextAt = next
	}
	ov.FirstPassSeconds = int64(ov.NeverSearched) * s.equivGap(ctx)
	ov.Waiting = s.equivWaiting()
	if last := s.lastSweep(ctx); last != nil {
		ov.LastCheckAt = last.At
	}
	var err error
	if out.Recent, err = s.recentSearches(ctx, equivRecentShown); err != nil {
		return nil, err
	}
	if out.Next, err = s.cachedUpcoming(ctx); err != nil {
		return nil, err
	}
	if out.Found, err = s.foundUnits(ctx, foundLimit); err != nil {
		return nil, err
	}
	out.FoundTotal = ov.Found
	return out, nil
}

// equivWaiting says why the search can't run now, from what it last saw (no call is made).
func (s *Service) equivWaiting() string {
	if s.equivalentFinder() == nil {
		return "The search isn't available in this build."
	}
	if s.outage() {
		return "TorBox isn't answering; the search waits until it does."
	}
	s.equiv.amu.Lock()
	bad := s.equiv.acctBad
	s.equiv.amu.Unlock()
	if bad {
		return "TorBox's account can't be checked; the search waits and tries again every 15 minutes."
	}
	return ""
}

// titleJoin names a row's film or show: the title shown (display title, else the canonical
// one) and year, NULL when the title is gone.
const titleJoin = `
	LEFT JOIN movies m ON %[1]s.media = 'movie' AND m.id = %[1]s.title_id
	LEFT JOIN series s ON %[1]s.media = 'series' AND s.id = %[1]s.title_id`

const titleCols = `COALESCE(NULLIF(m.display_title, ''), m.title, NULLIF(s.display_title, ''), s.title), COALESCE(m.year, s.year, 0)`

func joinTitles(alias string) string { return strings.ReplaceAll(titleJoin, "%[1]s", alias) }

func scanTitle(t *EquivTitle, name sql.NullString, year int) {
	t.Title, t.Year = name.String, year
	t.Gone = !name.Valid
}

// recentSearches is the last n recorded searches, newest first.
func (s *Service) recentSearches(ctx context.Context, n int) ([]EquivSearchRecord, error) {
	out := []EquivSearchRecord{}
	rows, err := s.DB.QueryContext(ctx, `SELECT a.media, a.title_id, a.season, a.at, a.source, a.outcome, a.reason,
		a.releases, a.in_profile, a.cached, a.matched, a.matched_files, a.matched_bytes, a.error, a.next_due, a.fresh, `+titleCols+`
		FROM debrid_equiv_activity a`+joinTitles("a")+`
		ORDER BY a.id DESC LIMIT ?`, n)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var r EquivSearchRecord
		var name sql.NullString
		var year int
		if err := rows.Scan(&r.Media, &r.TitleID, &r.Season, &r.At, &r.Source, &r.Outcome, &r.Reason,
			&r.Releases, &r.InProfile, &r.Cached, &r.Matched, &r.MatchedFiles, &r.MatchedBytes, &r.Error, &r.NextDue, &r.Fresh, &name, &year); err != nil {
			return out, err
		}
		scanTitle(&r.EquivTitle, name, year)
		out = append(out, r)
	}
	return out, rows.Err()
}

// upcomingEquivUnits is the next n films and seasons the search will pick, in the order it
// picks them (equivCandidates, the task's own walk), each with when the pace clock lets it
// start: one a gap from the clock's next slot, later for one not due by then. Title checks
// take slots too, so the times are the earliest it can be.
func (s *Service) upcomingEquivUnits(ctx context.Context, n int) ([]EquivNextUnit, error) {
	type cand struct {
		r   unitRow
		due int64
	}
	var cands []cand
	never := 0
	err := s.equivCandidates(ctx, func(r unitRow, due int64) bool {
		cands = append(cands, cand{r, due})
		if r.at == 0 {
			never++
		}
		// Never-searched ones come first and are due at once: n of them are the answer.
		return never < n
	})
	if err != nil {
		return nil, err
	}
	now := s.now().Unix()
	gap := s.equivGap(ctx)
	t := now
	if next := s.equivNext(ctx); next > now && next-now <= equivSkew {
		t = next
	}
	picked := make([]bool, len(cands))
	units := []EquivNextUnit{}
	for len(units) < n {
		// The first in order due by t (as the task picks at t), else wait for the soonest due.
		i, soonest := -1, int64(-1)
		for j, c := range cands {
			if picked[j] {
				continue
			}
			if c.due <= t {
				i = j
				break
			}
			if soonest < 0 || c.due < soonest {
				soonest = c.due
			}
		}
		if i < 0 {
			if soonest < 0 {
				break
			}
			t = soonest
			continue
		}
		picked[i] = true
		c := cands[i]
		units = append(units, EquivNextUnit{EquivTitle: EquivTitle{Media: c.r.Media, TitleID: c.r.TitleID, Season: c.r.Season},
			Bytes: c.r.Bytes, SearchedAt: c.r.at, At: t})
		t += gap
	}
	if err := s.nameUnits(ctx, units); err != nil {
		return nil, err
	}
	return units, nil
}

// cachedUpcoming is upcomingEquivUnits for the card, reused for equivProgressTTL (it walks
// the whole library) unless a search or a title check changed things since.
func (s *Service) cachedUpcoming(ctx context.Context) ([]EquivNextUnit, error) {
	s.equiv.pmu.Lock()
	if n := s.equiv.next; n != nil && s.now().Sub(s.equiv.nextAt) < equivProgressTTL && !s.now().Before(s.equiv.nextAt) {
		out := append([]EquivNextUnit{}, n...)
		s.equiv.pmu.Unlock()
		return out, nil
	}
	s.equiv.pmu.Unlock()
	units, err := s.upcomingEquivUnits(ctx, equivNextShown)
	if err != nil {
		return nil, err
	}
	s.equiv.pmu.Lock()
	s.equiv.next, s.equiv.nextAt = append([]EquivNextUnit{}, units...), s.now()
	s.equiv.pmu.Unlock()
	return units, nil
}

// nameUnits fills in the titles of the next films and seasons.
func (s *Service) nameUnits(ctx context.Context, units []EquivNextUnit) error {
	for i := range units {
		u := &units[i]
		var name sql.NullString
		var year int
		q := `SELECT COALESCE(NULLIF(display_title, ''), title), year FROM movies WHERE id = ?`
		if u.Media == MediaSeries {
			q = `SELECT COALESCE(NULLIF(display_title, ''), title), year FROM series WHERE id = ?`
		}
		err := s.DB.QueryRowContext(ctx, q, u.TitleID).Scan(&name, &year)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		scanTitle(&u.EquivTitle, name, year)
	}
	return nil
}

// foundUnits is the films and seasons with another release cached, biggest first, at most
// limit.
func (s *Service) foundUnits(ctx context.Context, limit int) ([]EquivFoundUnit, error) {
	out := []EquivFoundUnit{}
	rows, err := s.DB.QueryContext(ctx, `
		WITH f AS (
			SELECT 'movie' AS media, id AS title_id, 0 AS season, 'movie' AS kind, id AS row_id,
			       COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0) AS bytes
			  FROM movies WHERE cache_state = 'equivalent' AND source = 'local' AND has_file = 1
			UNION ALL
			SELECT 'movie', movie_id, 0, 'version', id, size_bytes FROM movie_versions WHERE cache_state = 'equivalent' AND source = 'local' AND has_file = 1
			UNION ALL
			SELECT 'series', series_id, season_number, 'episode', MIN(id), MAX(size_bytes) FROM episodes
			 WHERE cache_state = 'equivalent' AND source = 'local' AND has_file = 1 GROUP BY series_id, season_number, file_path
		), u AS (
			SELECT f.media, f.title_id, f.season, COUNT(*) AS files, SUM(f.bytes) AS bytes,
			       COALESCE(MAX(e.release_title), '') AS release, COUNT(DISTINCT e.info_hash) AS releases, COALESCE(MAX(e.found_at), 0) AS found_at
			  FROM f LEFT JOIN debrid_equivalents e ON e.kind = f.kind AND e.row_id = f.row_id
			 GROUP BY f.media, f.title_id, f.season
		)
		SELECT u.media, u.title_id, u.season, u.files, u.bytes, u.release, u.releases, u.found_at, `+titleCols+`
		  FROM u`+joinTitles("u")+`
		 ORDER BY u.bytes DESC, u.media, u.title_id, u.season LIMIT ?`, limit)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var r EquivFoundUnit
		var name sql.NullString
		var year int
		if err := rows.Scan(&r.Media, &r.TitleID, &r.Season, &r.Files, &r.Bytes, &r.Release, &r.Releases, &r.FoundAt, &name, &year); err != nil {
			return out, err
		}
		scanTitle(&r.EquivTitle, name, year)
		out = append(out, r)
	}
	return out, rows.Err()
}

// equivSkippedSQL counts the films and seasons not cached exactly that the search skips:
// Keep local titles, and anime seasons (not kept local).
const equivSkippedSQL = `
WITH f AS (
	SELECT 'movie' AS media, id AS title_id, 0 AS season FROM movies
	 WHERE has_file = 1 AND movie_file_path != '' AND source = 'local' AND cache_state != 'exact'
	UNION
	SELECT 'movie', movie_id, 0 FROM movie_versions WHERE has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact'
	UNION
	SELECT 'series', series_id, season_number FROM episodes
	 WHERE has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact' AND season_number > 0
), k AS (
	SELECT f.*, EXISTS (SELECT 1 FROM debrid_keep_local k WHERE k.media = f.media AND k.title_id = f.title_id) AS kept FROM f
)
SELECT COALESCE(SUM(kept), 0),
       COALESCE(SUM(NOT kept AND media = 'series' AND title_id IN (SELECT id FROM series WHERE series_type = 'anime')), 0)
  FROM k`
