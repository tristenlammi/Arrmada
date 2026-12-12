package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// What the library pages show. Every read here is refused while the switch is Off, so
// nothing reads the debrid columns then.

// TitleCache is one film's or series' files as the indicator counts them.
type TitleCache struct {
	Files      int   `json:"files"`       // files it has
	Exact      int   `json:"exact"`       // of those, cached on TorBox exactly
	None       int   `json:"none"`        // checked and not cached
	ExactBytes int64 `json:"exact_bytes"` // the exact files' size
	// Equivalent: local files TorBox has another release of (recorded).
	Equivalent int `json:"equivalent"`
	// Served: files served from TorBox already (links, not on local disk).
	Served int `json:"served"`
	// Cached: files on TorBox one way or another (served, cached exactly, or another
	// release recorded). Every file cached is "fully cached"; some, "partly".
	Cached int `json:"cached"`
	// Offload / OffloadBytes: the local files Delete (Locally) would take (cached exactly
	// or another release recorded, still on disk), and their size.
	Offload      int   `json:"offload"`
	OffloadBytes int64 `json:"offload_bytes"`
	// ServedBytes is the part of the title's listed Size that plays from TorBox: the
	// lists subtract it to show the size on disk. It is measured the way the Size column
	// is: a film's main file only; a show's regular-season episodes, each counted (as the
	// show's stats sum them).
	ServedBytes int64 `json:"served_bytes"`
}

// LibraryCache is a whole library list's indicator.
type LibraryCache struct {
	Titles map[int64]TitleCache `json:"titles"`
	// ExactBytes is what could be served from TorBox: the size of every exact file.
	ExactBytes int64 `json:"exact_bytes"`
	// ServedBytes is the whole list's served_bytes: what plays from TorBox now.
	ServedBytes int64        `json:"served_bytes"`
	LastSweep   *SweepReport `json:"last_sweep,omitempty"`
}

// MovieLibrary is the Movies list's indicator, per film.
func (s *Service) MovieLibrary(ctx context.Context) (LibraryCache, error) {
	if !s.Active(ctx) {
		return LibraryCache{}, ErrOff
	}
	out := LibraryCache{Titles: map[int64]TitleCache{}, LastSweep: s.lastSweep(ctx)}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT id, cache_state,
		       COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0), source = 'debrid', 1
		  FROM movies WHERE has_file = 1 AND movie_file_path != ''
		UNION ALL
		SELECT movie_id, cache_state, size_bytes, source = 'debrid', 0 FROM movie_versions WHERE has_file = 1 AND file_path != ''`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, size int64
		var state string
		var served, main bool
		if err := rows.Scan(&id, &state, &size, &served, &main); err != nil {
			return out, err
		}
		listed := int64(0) // the list's Size is the main file's
		if main {
			listed = size
		}
		out.add(id, state, size, listed, served)
	}
	return out, rows.Err()
}

// SeriesLibrary is the TV list's indicator, per series. A file serving two episodes
// counts once, and counts as cached only when its episodes all read the same (as Delete
// (Locally) takes such a file only whole). Its served bytes are summed per regular-season
// episode, as the show's Size is.
func (s *Service) SeriesLibrary(ctx context.Context) (LibraryCache, error) {
	if !s.Active(ctx) {
		return LibraryCache{}, ErrOff
	}
	out := LibraryCache{Titles: map[int64]TitleCache{}, LastSweep: s.lastSweep(ctx)}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT series_id, MIN(cache_state), MAX(cache_state), MAX(size_bytes), MAX(source = 'debrid'),
		       COALESCE(SUM(CASE WHEN season_number > 0 THEN size_bytes ELSE 0 END), 0)
		  FROM episodes WHERE has_file = 1 AND file_path != ''
		 GROUP BY series_id, file_path`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, size, listed int64
		var lo, hi string
		var served bool
		if err := rows.Scan(&id, &lo, &hi, &size, &served, &listed); err != nil {
			return out, err
		}
		state := lo
		if lo != hi {
			state = "mixed" // the episodes in one file read differently: not cached as a whole
		}
		out.add(id, state, size, listed, served)
	}
	return out, rows.Err()
}

// add counts one file. listed is its share of the title's Size column (see ServedBytes).
func (l *LibraryCache) add(id int64, state string, size, listed int64, served bool) {
	t := l.Titles[id]
	t.Files++
	switch state {
	case CacheExact:
		t.Exact++
		t.ExactBytes += size
		l.ExactBytes += size
	case CacheNone:
		t.None++
	case CacheEquivalent:
		if !served {
			t.Equivalent++
		}
	}
	switch {
	case served:
		t.Served++
		t.Cached++
		t.ServedBytes += listed
		l.ServedBytes += listed
	case state == CacheExact || state == CacheEquivalent:
		t.Cached++
		t.Offload++
		t.OffloadBytes += size
	}
	l.Titles[id] = t
}

// FileCache is one file's indicator on a title page.
type FileCache struct {
	VersionID int64  `json:"version_id,omitempty"` // films: 0 = the default track
	Label     string `json:"label,omitempty"`      // films: the track's label
	Season    int    `json:"season,omitempty"`     // episodes
	Episode   int    `json:"episode,omitempty"`    // episodes
	State     string `json:"state"`
	CheckedAt int64  `json:"checked_at,omitempty"` // unix seconds
	SizeBytes int64  `json:"size_bytes,omitempty"`
	// Served: the file is a link to TorBox (source = 'debrid'), not on local disk.
	Served bool `json:"served,omitempty"`
	// BringingBack: an admin asked for it on local disk again (Phase 4); its link stays
	// until the local file is imported.
	BringingBack bool `json:"bringing_back,omitempty"`
	// Other is the other release TorBox has cached for an equivalent file: what Delete
	// (Locally) would swap it for.
	Other *EquivalentRelease `json:"other,omitempty"`
	rowID int64
}

// TitleFiles is a title page's indicator.
type TitleFiles struct {
	Files []FileCache `json:"files"`
	// KeepLocal: the title never goes to TorBox (Phase 3).
	KeepLocal bool `json:"keep_local"`
	// EquivNote says why a check didn't search for other releases this time (the pace, Keep
	// local), or which seasons it left to the library search.
	EquivNote string `json:"equivalents_note,omitempty"`
	// EquivSearch is what a check's search for other releases found (only on a check that
	// searched).
	EquivSearch *EquivSearchSummary `json:"equivalents_search,omitempty"`
}

// MovieFiles is one film's tracks with files.
func (s *Service) MovieFiles(ctx context.Context, movieID int64) (TitleFiles, error) {
	if !s.Active(ctx) {
		return TitleFiles{}, ErrOff
	}
	out := TitleFiles{Files: []FileCache{}}
	var hasFile int
	var f FileCache
	err := s.DB.QueryRowContext(ctx, `SELECT has_file = 1 AND movie_file_path != '', cache_state, cache_checked_at,
		COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0), source = 'debrid',
		source = 'debrid' AND EXISTS (SELECT 1 FROM debrid_bring_back b WHERE b.kind = 'movie' AND b.row_id = movies.id)
		FROM movies WHERE id = ?`, movieID).Scan(&hasFile, &f.State, &f.CheckedAt, &f.SizeBytes, &f.Served, &f.BringingBack)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if hasFile == 1 {
		f.rowID = movieID
		if f.State == CacheEquivalent {
			f.Other = s.equivalentsOf(ctx, RowMovie, []int64{movieID})[movieID]
		}
		out.Files = append(out.Files, f)
	}
	out.KeepLocal = s.KeepLocal(ctx, MediaMovie, movieID)
	rows, err := s.DB.QueryContext(ctx, `SELECT id, label, cache_state, cache_checked_at, size_bytes, source = 'debrid',
		source = 'debrid' AND EXISTS (SELECT 1 FROM debrid_bring_back b WHERE b.kind = 'version' AND b.row_id = movie_versions.id)
		FROM movie_versions WHERE movie_id = ? AND has_file = 1 AND file_path != '' ORDER BY id`, movieID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var v FileCache
		if err := rows.Scan(&v.VersionID, &v.Label, &v.State, &v.CheckedAt, &v.SizeBytes, &v.Served, &v.BringingBack); err != nil {
			return out, err
		}
		v.rowID = v.VersionID
		out.Files = append(out.Files, v)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	s.attachOthers(ctx, out.Files, RowVersion, func(f FileCache) bool { return f.VersionID != 0 })
	return out, nil
}

// attachOthers fills in the other release recorded for each equivalent file of kind.
func (s *Service) attachOthers(ctx context.Context, files []FileCache, kind RowKind, mine func(FileCache) bool) {
	var ids []int64
	for _, f := range files {
		if f.State == CacheEquivalent && mine(f) {
			ids = append(ids, f.rowID)
		}
	}
	if len(ids) == 0 {
		return
	}
	got := s.equivalentsOf(ctx, kind, ids)
	for i, f := range files {
		if f.State == CacheEquivalent && mine(f) {
			files[i].Other = got[f.rowID]
		}
	}
}

// SeriesFiles is one series' episodes with files.
func (s *Service) SeriesFiles(ctx context.Context, seriesID int64) (TitleFiles, error) {
	if !s.Active(ctx) {
		return TitleFiles{}, ErrOff
	}
	out := TitleFiles{Files: []FileCache{}}
	var one int
	if err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM series WHERE id = ?`, seriesID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	} else if err != nil {
		return out, err
	}
	out.KeepLocal = s.KeepLocal(ctx, MediaSeries, seriesID)
	rows, err := s.DB.QueryContext(ctx, `SELECT id, season_number, episode_number, cache_state, cache_checked_at, size_bytes, source = 'debrid',
		source = 'debrid' AND EXISTS (SELECT 1 FROM debrid_bring_back b WHERE b.kind = 'episode' AND b.row_id = episodes.id)
		FROM episodes WHERE series_id = ? AND has_file = 1 AND file_path != '' ORDER BY season_number, episode_number`, seriesID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var e FileCache
		if err := rows.Scan(&e.rowID, &e.Season, &e.Episode, &e.State, &e.CheckedAt, &e.SizeBytes, &e.Served, &e.BringingBack); err != nil {
			return out, err
		}
		out.Files = append(out.Files, e)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows.Close()
	s.attachOthers(ctx, out.Files, RowEpisode, func(FileCache) bool { return true })
	return out, nil
}

// CheckMovie checks one film now (exact hashes, then equivalents) and returns its files'
// states.
func (s *Service) CheckMovie(ctx context.Context, movieID int64) (TitleFiles, error) {
	if _, err := s.MovieFiles(ctx, movieID); err != nil {
		return TitleFiles{}, err
	}
	if _, err := s.Sweep(ctx, Scope{MovieID: movieID}); err != nil {
		return TitleFiles{}, err
	}
	note, sum := s.checkEquivalents(ctx, EquivalentQuery{Media: MediaMovie, ID: movieID})
	actx, cancel := answerContext(ctx)
	defer cancel()
	out, err := s.MovieFiles(actx, movieID)
	out.EquivNote, out.EquivSearch = note, sum
	return out, err
}

// CheckSeries checks one series now (exact hashes, then equivalents) and returns its
// episodes' states.
func (s *Service) CheckSeries(ctx context.Context, seriesID int64) (TitleFiles, error) {
	if _, err := s.SeriesFiles(ctx, seriesID); err != nil {
		return TitleFiles{}, err
	}
	if _, err := s.Sweep(ctx, Scope{SeriesID: seriesID}); err != nil {
		return TitleFiles{}, err
	}
	note, sum := s.checkEquivalents(ctx, EquivalentQuery{Media: MediaSeries, ID: seriesID, Season: -1})
	actx, cancel := answerContext(ctx)
	defer cancel()
	out, err := s.SeriesFiles(actx, seriesID)
	out.EquivNote, out.EquivSearch = note, sum
	return out, err
}

// answerContext is for reading a check's answer back: a search that used up the request's
// time still answers with what the check recorded.
func answerContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

// seasonsWithLocalFiles counts a show's seasons (not specials) with a file on disk: the
// seasons a title check's search for other releases covers.
func (s *Service) seasonsWithLocalFiles(ctx context.Context, id int64) int {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(DISTINCT season_number) FROM episodes
		WHERE series_id = ? AND season_number > 0 AND has_file = 1 AND file_path != '' AND source = 'local'`, id).Scan(&n)
	return n
}

// seriesIsAnime reports a show flagged anime (only same-file swaps are offered for it).
func (s *Service) seriesIsAnime(ctx context.Context, id int64) bool {
	var t string
	_ = s.DB.QueryRowContext(ctx, `SELECT series_type FROM series WHERE id = ?`, id).Scan(&t)
	return t == "anime"
}

// clearSeriesEquivalents forgets every other release recorded for a show's episodes.
func (s *Service) clearSeriesEquivalents(ctx context.Context, id int64) {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_equivalents WHERE kind = 'episode' AND row_id IN (SELECT id FROM episodes WHERE series_id = ?)`, id); err != nil {
		s.log().Warn("debrid: couldn't forget other releases", "err", err)
		return
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE episodes SET cache_state = '', cache_checked_at = 0 WHERE series_id = ? AND cache_state = ?`, id, CacheEquivalent); err != nil {
		s.log().Warn("debrid: couldn't forget other releases", "err", err)
	}
	s.forgetEquivProgress()
}

// checkEquivalents is a title check's search for other cached releases. It counts as the
// library search's look at the title's film or the seasons it searched, so that doesn't
// search them again soon, and it moves the search's shared clock on by the searches it
// made. At most one a gap (whatever title): sooner, it answers when it can run, and the
// check is the exact one only. One search at a time with the library search.
//
// A Keep local title is never searched: its check is the exact one only, and the note says
// why.
func (s *Service) checkEquivalents(ctx context.Context, q EquivalentQuery) (string, *EquivSearchSummary) {
	if s.equivalentFinder() == nil {
		return "", nil
	}
	if !s.equiv.wait(ctx) {
		return "", nil
	}
	defer s.equiv.release()
	now := s.now().Unix()
	if q.Media == MediaSeries && s.seriesIsAnime(ctx, q.ID) {
		// Anime: only same-file swaps. Clearing what was recorded before asks no indexer, so
		// it doesn't wait for the pace, and doesn't move it.
		s.clearSeriesEquivalents(ctx, q.ID)
		s.recordTitleSkip(ctx, q, ReasonAnime)
		return "", nil
	}
	if s.KeepLocal(ctx, q.Media, q.ID) {
		s.recordTitleSkip(ctx, q, ReasonKeepLocal)
		return KeepLocalNote, nil
	}
	if wait := s.titleCheckWait(ctx, now); wait > 0 {
		s.recordTitleSkip(ctx, q, ReasonPace)
		return fmt.Sprintf("The search for other releases ran for a title %s ago, to spare your indexers; it can run again in %s.",
			length(float64(s.equivGap(ctx)-wait)), length(float64(wait))), nil
	}
	_ = s.Settings.Set(ctx, keyEquivTitleAt, strconv.FormatInt(now, 10))
	_, _, res, err := s.findEquivalents(ctx, q)
	if err != nil && ctx.Err() != nil {
		return "", nil
	}
	bg := context.WithoutCancel(ctx)
	if res.Queries > 0 {
		s.stampPace(bg, now, res.Queries)
	}
	s.noteTitleSearched(bg, q, res, err)
	s.forgetEquivProgress()
	if res.Queries == 0 {
		return "", nil
	}
	var sum *EquivSearchSummary
	if err == nil { // a search that failed part way has nothing whole to say
		sum = &EquivSearchSummary{EquivalentStats: res.Stats}
	}
	note := ""
	if q.Media == MediaSeries {
		total, done := s.seasonsWithLocalFiles(bg, q.ID), len(res.Seasons)+len(res.Failed)
		if sum != nil {
			sum.SeasonsSearched, sum.SeasonsTotal = len(res.Seasons), total
		}
		if done < total {
			note = fmt.Sprintf("Searched %d of %d seasons for other releases; the library search does the rest over the next few hours.", done, total)
		}
	}
	return note, sum
}

// KeepLocalNote is a Keep local title's check: the exact check only.
const KeepLocalNote = "Other releases aren't searched for: this title is set to Keep local."
