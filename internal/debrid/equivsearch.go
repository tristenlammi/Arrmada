package debrid

import (
	"context"
	"errors"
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
// time, at most EquivRate an hour (30 by default, 1 to 60, set on the Debrid card), spread
// out evenly. A film or season searched in the last 14 days is skipped. Where it got to is
// in the database, so it carries on after a restart. It runs while On or Paused, and never
// while Off (no task, no query). It only ever records what it found: nothing is added to
// TorBox, linked or deleted.

// EquivTask is the paced search's task name.
const EquivTask = "debrid-equivalent-search"

// Settings for the search.
const (
	keyEquivRate = "debrid.equiv_rate" // searches an hour
	keyEquivLast = "debrid.equiv_last" // unix seconds of the last search started
)

// Limits on the search rate.
const (
	EquivRateDefault = 30
	EquivRateMin     = 1
	EquivRateMax     = 60
)

// equivSearchEvery is how long a film or season searched is left before it's searched
// again, and equivRetry how long one whose search failed waits.
const (
	equivSearchEvery = int64(14 * 24 * time.Hour / time.Second)
	equivRetry       = int64(24 * time.Hour / time.Second)
	equivTimeout     = 5 * time.Minute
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
	return s.Settings.Set(ctx, keyEquivRate, strconv.Itoa(n))
}

// equivState is the in-memory side of the search: one search at a time (the library
// search's or a title check's).
type equivState struct {
	once sync.Once
	sem  chan struct{}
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
// titles left out), with their size, and when each was last searched.
const unitsSQL = `
WITH files AS (
	SELECT 'movie' AS media, id AS title_id, 0 AS season,
	       COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0) AS bytes
	  FROM movies WHERE has_file = 1 AND movie_file_path != '' AND source = 'local' AND cache_state != 'exact'
	UNION ALL
	SELECT 'movie', movie_id, 0, size_bytes
	  FROM movie_versions WHERE has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact'
	UNION ALL
	SELECT 'series', series_id, season_number, MAX(size_bytes)
	  FROM episodes WHERE has_file = 1 AND file_path != '' AND source = 'local' AND cache_state != 'exact' AND season_number > 0
	 GROUP BY series_id, season_number, file_path
), units AS (
	SELECT media, title_id, season, SUM(bytes) AS bytes FROM files
	 WHERE NOT EXISTS (SELECT 1 FROM debrid_keep_local k WHERE k.media = files.media AND k.title_id = files.title_id)
	 GROUP BY media, title_id, season
)
SELECT u.media, u.title_id, u.season, u.bytes, COALESCE(x.searched_at, 0), COALESCE(x.error, '')
  FROM units u LEFT JOIN debrid_equiv_searches x ON x.media = u.media AND x.title_id = u.title_id AND x.season = u.season`

// due reports whether a unit last searched at (with error e) is due now.
func equivDue(now, at int64, e string) bool {
	if at == 0 {
		return true
	}
	if e != "" {
		return now-at >= equivRetry
	}
	return now-at >= equivSearchEvery
}

// nextEquivUnit is the biggest film or season due for a search, ok false when none is.
func (s *Service) nextEquivUnit(ctx context.Context) (EquivUnit, bool, error) {
	rows, err := s.DB.QueryContext(ctx, unitsSQL+` ORDER BY u.bytes DESC, u.media, u.title_id, u.season`)
	if err != nil {
		return EquivUnit{}, false, err
	}
	defer rows.Close()
	now := s.now().Unix()
	for rows.Next() {
		var u EquivUnit
		var at int64
		var e string
		if err := rows.Scan(&u.Media, &u.TitleID, &u.Season, &u.Bytes, &at, &e); err != nil {
			return EquivUnit{}, false, err
		}
		if equivDue(now, at, e) {
			return u, true, nil
		}
	}
	return EquivUnit{}, false, rows.Err()
}

// EquivProgress is the library search's progress, for the Debrid card.
type EquivProgress struct {
	PerHour int `json:"per_hour"`
	// Total is the films and seasons with a file that isn't cached exactly; Searched how
	// many of them have been searched in the last 14 days.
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
}

// EquivProgress reads the search's progress. Only while On or Paused.
func (s *Service) EquivProgress(ctx context.Context) *EquivProgress {
	if !s.Active(ctx) {
		return nil
	}
	p := &EquivProgress{PerHour: s.EquivRate(ctx)}
	p.LastAt, _ = strconv.ParseInt(s.Settings.Get(ctx, keyEquivLast, ""), 10, 64)
	rows, err := s.DB.QueryContext(ctx, unitsSQL)
	if err != nil {
		return p
	}
	now := s.now().Unix()
	for rows.Next() {
		var u EquivUnit
		var at int64
		var e string
		if rows.Scan(&u.Media, &u.TitleID, &u.Season, &u.Bytes, &at, &e) != nil {
			continue
		}
		p.Total++
		if at > 0 && !equivDue(now, at, e) {
			if e != "" {
				p.Failed++
			} else {
				p.Searched++
			}
		}
	}
	rows.Close()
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

// noteSearched records a search of one film or season.
func (s *Service) noteSearched(ctx context.Context, u EquivUnit, found int, serr error) {
	e := ""
	if serr != nil {
		e = serr.Error()
		if len(e) > 300 {
			e = e[:300]
		}
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO debrid_equiv_searches (media, title_id, season, searched_at, found, error)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(media, title_id, season) DO UPDATE SET searched_at = excluded.searched_at, found = excluded.found, error = excluded.error`,
		u.Media, u.TitleID, u.Season, s.now().Unix(), found, e); err != nil {
		s.log().Warn("debrid: couldn't record a search for other releases", "err", err)
	}
}

// noteTitleSearched records a title's Check TorBox as a search of each of its films or
// seasons, so the library search doesn't do it again soon.
func (s *Service) noteTitleSearched(ctx context.Context, q EquivalentQuery, serr error) {
	if q.Media == MediaMovie {
		s.noteSearched(ctx, EquivUnit{Media: MediaMovie, TitleID: q.ID}, 0, serr)
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT season_number FROM episodes WHERE series_id = ? AND has_file = 1 AND season_number > 0`, q.ID)
	if err != nil {
		return
	}
	var seasons []int
	for rows.Next() {
		var n int
		if rows.Scan(&n) == nil {
			seasons = append(seasons, n)
		}
	}
	rows.Close()
	for _, n := range seasons {
		s.noteSearched(ctx, EquivUnit{Media: MediaSeries, TitleID: q.ID, Season: n}, 0, serr)
	}
}

// SearchEquivalentsIfDue is the task: at most one search, when the last one was at least
// an hour / EquivRate ago. Never while Off. Run now from the Tasks page searches at once.
func (s *Service) SearchEquivalentsIfDue(ctx context.Context) error {
	if !s.Active(ctx) || s.equivalentFinder() == nil {
		return nil
	}
	if !s.equiv.try() {
		return nil // one is running
	}
	defer s.equiv.release()
	now := s.now().Unix()
	last, _ := strconv.ParseInt(s.Settings.Get(ctx, keyEquivLast, ""), 10, 64)
	gap := int64(3600 / s.EquivRate(ctx))
	if scheduler.TriggerOf(ctx) != scheduler.TriggerManual && last > 0 && now-last < gap && now >= last {
		return nil
	}
	u, ok, err := s.nextEquivUnit(ctx)
	if err != nil || !ok {
		return err
	}
	// Recorded before the search, so a crash or a search that hangs never makes the next
	// tick search again at once.
	if err := s.Settings.Set(ctx, keyEquivLast, strconv.FormatInt(now, 10)); err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, equivTimeout)
	defer cancel()
	q := EquivalentQuery{Media: u.Media, ID: u.TitleID, Season: u.Season}
	n, bytes, serr := s.findEquivalents(sctx, q)
	if serr != nil && ctx.Err() != nil {
		return ctx.Err() // stopped (Off, shutdown): not a failed search
	}
	s.noteSearched(context.WithoutCancel(ctx), u, n, serr)
	s.log().Info("debrid: searched for other cached releases", "media", u.Media, "id", u.TitleID, "season", u.Season,
		"found_files", n, "found_bytes", bytes, "err", serr)
	return nil
}

// ContinueEquivalents lets the next tick search at once ("Check library now").
func (s *Service) ContinueEquivalents(ctx context.Context) {
	if s.Active(ctx) {
		_ = s.Settings.Set(ctx, keyEquivLast, "")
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
			scheduler.Description("Searches your indexers, a few films or seasons an hour (set on the Debrid card), for another release TorBox has cached that your quality profile accepts, for files TorBox doesn't have exactly. Biggest first; each is searched again after 14 days. Information only: it never downloads, links or deletes anything. Only listed while TorBox is on or paused."))
		s.equivRegistered = true
	case !active && s.equivRegistered:
		s.serveSched.Unregister(EquivTask)
		s.equivRegistered = false
	}
}
