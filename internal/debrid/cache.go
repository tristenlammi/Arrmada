package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/scheduler"
	"github.com/tristenlammi/arrmada/internal/store"
)

// The cache indicator (Phase 1, read only).
//
// For every film track and episode with a file, the sweep collects the info hashes of the
// torrents that file could have come from: the import recorded at its path
// (imports.target_path), the imports and grabs recorded for that film track, and for an
// episode the series' imported grabs whose release covers its season. Those hashes go to
// TorBox's cache check, fifty a call, with the cached torrents' file lists. A file is:
//
//   - exact: one of its torrents is cached AND TorBox lists a file in it of exactly the
//     local file's size. Always both: a cached torrent whose files TorBox doesn't list
//     proves nothing, because an import row isn't retired when a file is replaced at the
//     same path (an upgrade in place, a Convert).
//   - none: it has recorded torrents, and none of them is cached with a listed file of
//     that size (a cached torrent with no file list included).
//   - '' (unchecked): it has no recorded torrent at all (a library scan adopted it, it came
//     from Usenet, or its import predates hash recording), or its local size isn't
//     known. It can never be exact, so it isn't counted as checked: cache_checked_at
//     stays 0. A file replaced while debrid is on is reset to this too (migration 0357's
//     triggers), until the next check.
//
// The size match is what makes "exact" safe: a file Convert re-encoded, or one replaced by
// hand since the grab, no longer matches, so it reads none rather than claiming TorBox
// would serve the same file.
//
// Equivalents (a different cached release that meets the profile) are found by a title's
// check and the paced library search (equivalent.go, equivsearch.go); the daily sweep never
// searches indexers. It does ask TorBox again about the releases recorded for them, in the
// same batched calls: one no longer cached is forgotten (the file reads unchecked, then
// whatever the exact check says) and its film or season is due for a search again.

// Cache states.
const (
	CacheExact      = "exact"
	CacheEquivalent = "equivalent"
	CacheNone       = "none"
	CacheUnchecked  = ""
)

// fileKind is which table a file's row lives in.
type fileKind int

const (
	kindMovie   fileKind = iota // movies (the default track)
	kindVersion                 // movie_versions (another track)
	kindEpisode                 // episodes
)

func (k fileKind) table() string {
	switch k {
	case kindVersion:
		return "movie_versions"
	case kindEpisode:
		return "episodes"
	}
	return "movies"
}

// libFile is one file the sweep looks at.
type libFile struct {
	kind   fileKind
	id     int64 // the row's id
	parent int64 // the film or series
	season int   // episodes only
	path   string
	size   int64
	cands  []candidate
}

// candidate is a torrent a file may have come from.
type candidate struct {
	hash string
}

// Scope limits a sweep to one title; the zero Scope is the whole library.
type Scope struct {
	MovieID  int64
	SeriesID int64
}

func (sc Scope) all() bool { return sc.MovieID == 0 && sc.SeriesID == 0 }

// SweepReport is what one sweep found.
type SweepReport struct {
	At         int64 `json:"at"` // unix seconds
	Files      int   `json:"files"`
	Exact      int   `json:"exact"`
	None       int   `json:"none"`
	NoHash     int   `json:"no_hash"` // files with no recorded torrent (left unchecked)
	Hashes     int   `json:"hashes"`
	Cached     int   `json:"cached"` // hashes TorBox has cached
	ExactBytes int64 `json:"exact_bytes"`
	// Equivalents: files with another release recorded whose release was asked about
	// again; EquivDropped of those TorBox no longer has (forgotten, searched for again).
	Equivalents  int `json:"equivalents,omitempty"`
	EquivDropped int `json:"equiv_dropped,omitempty"`
}

// equivRecorded is a file reading equivalent and the release recorded for it.
type equivRecorded struct {
	kind     RowKind
	id       int64
	hash     string
	fileSize int64
	unit     EquivUnit // the film (season 0) or season it belongs to
}

// stillCached reports whether TorBox still has the recorded release: its torrent cached,
// and, when TorBox lists its files and the record names a size, a file of that size in it.
func (e equivRecorded) stillCached(cached map[string]Cached) bool {
	cd, ok := cached[e.hash]
	if !ok {
		return false
	}
	if len(cd.Files) == 0 || e.fileSize <= 0 {
		return true
	}
	return slices.ContainsFunc(cd.Files, func(cf CachedFile) bool { return cf.Size == e.fileSize })
}

// gatherEquivalents lists the files in scope reading equivalent (still local) with the
// release recorded for each.
func (s *Service) gatherEquivalents(ctx context.Context, sc Scope) ([]equivRecorded, error) {
	var out []equivRecorded
	for _, q := range []struct {
		kind  RowKind
		sql   string
		scope string
		id    int64
	}{
		{RowMovie, `SELECT e.row_id, e.info_hash, e.file_size, t.id, 0 FROM debrid_equivalents e JOIN movies t ON t.id = e.row_id
			WHERE e.kind = 'movie' AND t.cache_state = 'equivalent' AND t.source = 'local' AND t.has_file = 1`, "t.id", sc.MovieID},
		{RowVersion, `SELECT e.row_id, e.info_hash, e.file_size, t.movie_id, 0 FROM debrid_equivalents e JOIN movie_versions t ON t.id = e.row_id
			WHERE e.kind = 'version' AND t.cache_state = 'equivalent' AND t.source = 'local' AND t.has_file = 1`, "t.movie_id", sc.MovieID},
		{RowEpisode, `SELECT e.row_id, e.info_hash, e.file_size, t.series_id, t.season_number FROM debrid_equivalents e JOIN episodes t ON t.id = e.row_id
			WHERE e.kind = 'episode' AND t.cache_state = 'equivalent' AND t.source = 'local' AND t.has_file = 1`, "t.series_id", sc.SeriesID},
	} {
		movie := q.kind != RowEpisode
		if (movie && sc.SeriesID != 0) || (!movie && sc.MovieID != 0) {
			continue
		}
		query, args := q.sql, []any{}
		if q.id != 0 {
			query += ` AND ` + q.scope + ` = ?`
			args = append(args, q.id)
		}
		rows, err := s.DB.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("read other releases: %w", err)
		}
		for rows.Next() {
			e := equivRecorded{kind: q.kind}
			if err := rows.Scan(&e.id, &e.hash, &e.fileSize, &e.unit.TitleID, &e.unit.Season); err != nil {
				rows.Close()
				return nil, err
			}
			e.hash = normHash(e.hash)
			if !validHash(e.hash) {
				continue
			}
			e.unit.Media = MediaMovie
			if !movie {
				e.unit.Media = MediaSeries
			}
			out = append(out, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// validHash reports whether h is a v1 info hash (40 hex). A Usenet download's id and
// anything else that isn't one never goes to TorBox.
func validHash(h string) bool {
	if len(h) != 40 {
		return false
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func normHash(h string) string { return strings.ToLower(strings.TrimSpace(h)) }

// Sweep checks the library (or one title) against TorBox's cache and records each file's
// state. It does nothing while the switch is Off. It only ever writes cache_state and
// cache_checked_at; no file is touched.
func (s *Service) Sweep(ctx context.Context, sc Scope) (SweepReport, error) {
	if !s.Active(ctx) {
		return SweepReport{}, ErrOff
	}
	if err := s.lockSweep(ctx); err != nil {
		return SweepReport{}, err
	}
	defer s.unlockSweep()
	files, err := s.gather(ctx, sc)
	if err != nil {
		return SweepReport{}, err
	}
	rep := SweepReport{At: s.now().Unix()}
	var hashes []string
	seen := map[string]bool{}
	for _, f := range files {
		for _, c := range f.cands {
			if !seen[c.hash] {
				seen[c.hash] = true
				hashes = append(hashes, c.hash)
			}
		}
	}
	// The other releases recorded for files in scope are asked about in the same calls: one
	// TorBox no longer has is forgotten and its film or season searched again.
	equivs, err := s.gatherEquivalents(ctx, sc)
	if err != nil {
		return SweepReport{}, err
	}
	for _, e := range equivs {
		if !seen[e.hash] {
			seen[e.hash] = true
			hashes = append(hashes, e.hash)
		}
	}
	rep.Hashes = len(hashes)
	cached := map[string]Cached{}
	if len(hashes) > 0 {
		// Any failure stops the sweep before a single row is written: a half-answered
		// check must not mark files "none".
		cached, err = s.Provider.CheckCached(ctx, hashes)
		if err != nil {
			return rep, fmt.Errorf("TorBox cache check: %w", err)
		}
	}
	rep.Cached = len(cached)
	states := make([]string, len(files))
	for i, f := range files {
		rep.Files++
		switch st := decide(f, cached); st {
		case CacheExact:
			rep.Exact++
			rep.ExactBytes += f.size
			states[i] = st
		case CacheNone:
			rep.None++
			states[i] = st
		default:
			rep.NoHash++
		}
	}
	var dropped []equivRecorded
	for _, e := range equivs {
		rep.Equivalents++
		if !e.stillCached(cached) {
			dropped = append(dropped, e)
		}
	}
	rep.EquivDropped = len(dropped)
	forgotten, err := s.write(ctx, sc, files, states, rep.At, dropped)
	if err != nil {
		return rep, err
	}
	if len(forgotten) > 0 {
		source := SourceLibrary
		if !sc.all() {
			source = SourceCheck
		}
		s.recordDropped(ctx, source, forgotten)
	}
	if len(dropped) > 0 {
		s.forgetEquivProgress()
		s.log().Info("debrid: other releases TorBox no longer has cached were forgotten; their films and seasons will be searched again",
			"files", len(dropped))
	}
	if sc.all() {
		if b, err := json.Marshal(rep); err == nil {
			if err := s.Settings.Set(ctx, keyLastSweep, string(b)); err != nil {
				s.log().Warn("debrid: couldn't save the sweep summary", "err", err)
			}
		}
	}
	return rep, nil
}

// SweepIfDue is the scheduled sweep: it runs at most once a day, and never while Off. A
// Run now from the Tasks page always sweeps.
func (s *Service) SweepIfDue(ctx context.Context) error {
	if !s.Active(ctx) {
		return nil
	}
	forced := scheduler.TriggerOf(ctx) == scheduler.TriggerManual
	if last := s.lastSweep(ctx); !forced && last != nil && s.now().Unix()-last.At < sweepEvery {
		return nil
	}
	rep, err := s.Sweep(ctx, Scope{})
	if err != nil {
		return err
	}
	s.log().Info("debrid: cache sweep", "files", rep.Files, "exact", rep.Exact, "none", rep.None, "no_hash", rep.NoHash,
		"hashes", rep.Hashes, "cached", rep.Cached, "exact_bytes", rep.ExactBytes)
	return nil
}

// sweepEvery is how often the library sweep runs (a little under a day, so an hourly
// tick that lands just short of 24 h doesn't push it to 25).
const sweepEvery = 23 * 60 * 60

func (s *Service) lastSweep(ctx context.Context) *SweepReport {
	raw := s.Settings.Get(ctx, keyLastSweep, "")
	if raw == "" {
		return nil
	}
	var r SweepReport
	if json.Unmarshal([]byte(raw), &r) != nil {
		return nil
	}
	return &r
}

// decide is one file's state from the cache answer. Exact needs a listed file of the
// local file's exact size, always.
func decide(f libFile, cached map[string]Cached) string {
	if len(f.cands) == 0 || f.size <= 0 {
		return CacheUnchecked
	}
	for _, c := range f.cands {
		cd, ok := cached[c.hash]
		if ok && slices.ContainsFunc(cd.Files, func(cf CachedFile) bool { return cf.Size == f.size }) {
			return CacheExact
		}
	}
	return CacheNone
}

// write records the states in one transaction. Files with no recorded torrent go back
// to unchecked, and so does any row in scope that no longer has a file. It answers the
// films and seasons whose other release was forgotten (due for a search again).
func (s *Service) write(ctx context.Context, sc Scope, files []libFile, states []string, at int64, dropped []equivRecorded) ([]EquivUnit, error) {
	var forgotten []EquivUnit
	err := store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
		forgotten = nil
		// Other releases TorBox no longer has: the file goes back to unchecked (the exact
		// state below is then written over it), the record goes, and its film or season is
		// due for a search again. Only the database changes; no file is touched.
		for _, e := range dropped {
			table, _, _ := rowTable(e.kind)
			// Only while that very release is still the one recorded (a search may have
			// recorded another since).
			res, err := tx.ExecContext(ctx, `UPDATE `+table+` SET cache_state = '', cache_checked_at = 0 WHERE id = ? AND cache_state = ?
				AND EXISTS (SELECT 1 FROM debrid_equivalents WHERE kind = ? AND row_id = ? AND info_hash = ?)`,
				e.id, CacheEquivalent, string(e.kind), e.id, e.hash)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM debrid_equivalents WHERE kind = ? AND row_id = ? AND info_hash = ?`, string(e.kind), e.id, e.hash); err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_equiv_searches (media, title_id, season, recheck) VALUES (?, ?, ?, 1)
				ON CONFLICT(media, title_id, season) DO UPDATE SET recheck = 1`, e.unit.Media, e.unit.TitleID, e.unit.Season); err != nil {
				return err
			}
			forgotten = append(forgotten, e.unit)
		}
		for i, f := range files {
			checked := at
			if states[i] == CacheUnchecked {
				checked = 0
			}
			q := `UPDATE ` + f.kind.table() + ` SET cache_state = ?, cache_checked_at = ?
				WHERE id = ? AND (cache_state != ? OR cache_checked_at != ?)`
			args := []any{states[i], checked, f.id, states[i], checked}
			if states[i] != CacheExact {
				// The exact check says nothing about other releases. An equivalent stands
				// until the search for other releases looks at its film or season again
				// (a title's check does, when the pace allows) or its file changes.
				q += ` AND cache_state != ?`
				args = append(args, CacheEquivalent)
			}
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return err
			}
		}
		// Rows without a file keep no stale state.
		for _, q := range noFileResets(sc) {
			if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		if sc.all() {
			// Other releases recorded for files that no longer read equivalent (replaced,
			// deleted, their title gone), and searches of titles no longer in the library.
			for _, q := range []string{
				`DELETE FROM debrid_equivalents WHERE
					(kind = 'movie' AND row_id NOT IN (SELECT id FROM movies WHERE cache_state = 'equivalent')) OR
					(kind = 'version' AND row_id NOT IN (SELECT id FROM movie_versions WHERE cache_state = 'equivalent')) OR
					(kind = 'episode' AND row_id NOT IN (SELECT id FROM episodes WHERE cache_state = 'equivalent'))`,
				`DELETE FROM debrid_equiv_searches WHERE
					(media = 'movie' AND title_id NOT IN (SELECT id FROM movies)) OR
					(media = 'series' AND title_id NOT IN (SELECT id FROM series))`,
			} {
				if _, err := tx.ExecContext(ctx, q); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return forgotten, err
}

type stmt struct {
	sql  string
	args []any
}

func noFileResets(sc Scope) []stmt {
	const set = `SET cache_state = '', cache_checked_at = 0`
	const stale = `(cache_state != '' OR cache_checked_at != 0)`
	switch {
	case sc.MovieID != 0:
		return []stmt{
			{`UPDATE movies ` + set + ` WHERE id = ? AND (has_file = 0 OR movie_file_path = '') AND ` + stale, []any{sc.MovieID}},
			{`UPDATE movie_versions ` + set + ` WHERE movie_id = ? AND (has_file = 0 OR file_path = '') AND ` + stale, []any{sc.MovieID}},
		}
	case sc.SeriesID != 0:
		return []stmt{{`UPDATE episodes ` + set + ` WHERE series_id = ? AND (has_file = 0 OR file_path = '') AND ` + stale, []any{sc.SeriesID}}}
	}
	return []stmt{
		{`UPDATE movies ` + set + ` WHERE (has_file = 0 OR movie_file_path = '') AND ` + stale, nil},
		{`UPDATE movie_versions ` + set + ` WHERE (has_file = 0 OR file_path = '') AND ` + stale, nil},
		{`UPDATE episodes ` + set + ` WHERE (has_file = 0 OR file_path = '') AND ` + stale, nil},
	}
}

// gather lists the files in scope with the torrents each may have come from.
func (s *Service) gather(ctx context.Context, sc Scope) ([]libFile, error) {
	imps, err := s.imports(ctx)
	if err != nil {
		return nil, fmt.Errorf("read imports: %w", err)
	}
	var files []libFile
	if sc.SeriesID == 0 {
		mf, err := s.movieFiles(ctx, sc.MovieID)
		if err != nil {
			return nil, fmt.Errorf("read films: %w", err)
		}
		grabs, err := s.movieGrabs(ctx, sc.MovieID, imps)
		if err != nil {
			return nil, fmt.Errorf("read film grabs: %w", err)
		}
		for _, f := range mf {
			track := int64(0)
			if f.kind == kindVersion {
				track = f.id
			}
			for _, hs := range [][]string{imps.byPath[f.path], imps.byTrack[trackKey{f.parent, track}], grabs[trackKey{f.parent, track}]} {
				for _, h := range hs {
					f.cands = addCand(f.cands, h)
				}
			}
			files = append(files, f)
		}
	}
	if sc.MovieID == 0 {
		ef, err := s.episodeFiles(ctx, sc.SeriesID)
		if err != nil {
			return nil, fmt.Errorf("read episodes: %w", err)
		}
		grabs, err := s.seriesGrabs(ctx, sc.SeriesID, imps)
		if err != nil {
			return nil, fmt.Errorf("read series grabs: %w", err)
		}
		for _, f := range ef {
			for _, h := range imps.byPath[f.path] {
				f.cands = addCand(f.cands, h)
			}
			for _, g := range grabs[f.parent] {
				if g.covers(f.season) {
					f.cands = addCand(f.cands, g.hash)
				}
			}
			files = append(files, f)
		}
	}
	return files, nil
}

func addCand(cs []candidate, h string) []candidate {
	for _, c := range cs {
		if c.hash == h {
			return cs
		}
	}
	return append(cs, candidate{hash: h})
}

type trackKey struct {
	movie, track int64 // track 0 = the default track
}

// importIndex is the imports table by what a file can be joined on.
type importIndex struct {
	byPath  map[string][]string   // target_path → hashes
	byTrack map[trackKey][]string // film track the import was placed for → hashes
	hashes  map[string]bool       // every imported torrent's hash
}

func (s *Service) imports(ctx context.Context) (importIndex, error) {
	idx := importIndex{byPath: map[string][]string{}, byTrack: map[trackKey][]string{}, hashes: map[string]bool{}}
	rows, err := s.DB.QueryContext(ctx, `SELECT download_hash, target_path, movie_id, version_id FROM imports WHERE download_hash != ''`)
	if err != nil {
		return idx, err
	}
	defer rows.Close()
	for rows.Next() {
		var h, path string
		var movie, version int64
		if err := rows.Scan(&h, &path, &movie, &version); err != nil {
			return idx, err
		}
		h = normHash(h)
		if !validHash(h) {
			continue
		}
		idx.hashes[h] = true
		if path != "" {
			idx.byPath[path] = append(idx.byPath[path], h)
		}
		if movie > 0 && version >= 0 {
			k := trackKey{movie, version}
			idx.byTrack[k] = append(idx.byTrack[k], h)
		}
	}
	return idx, rows.Err()
}

// movieFiles is every film track with a file (or one film's).
func (s *Service) movieFiles(ctx context.Context, movieID int64) ([]libFile, error) {
	where, args := "", []any{}
	if movieID != 0 {
		where, args = " AND id = ?", []any{movieID}
	}
	var out []libFile
	rows, err := s.DB.QueryContext(ctx, `SELECT id, movie_file_path,
		COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0)
		FROM movies WHERE has_file = 1 AND movie_file_path != ''`+where, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		f := libFile{kind: kindMovie}
		if err := rows.Scan(&f.id, &f.path, &f.size); err != nil {
			rows.Close()
			return nil, err
		}
		f.parent = f.id
		out = append(out, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if movieID != 0 {
		where = " AND movie_id = ?"
	}
	rows, err = s.DB.QueryContext(ctx, `SELECT id, movie_id, file_path, size_bytes
		FROM movie_versions WHERE has_file = 1 AND file_path != ''`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		f := libFile{kind: kindVersion}
		if err := rows.Scan(&f.id, &f.parent, &f.path, &f.size); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// movieGrabs is each film track's grabs whose torrent was imported.
func (s *Service) movieGrabs(ctx context.Context, movieID int64, imps importIndex) (map[trackKey][]string, error) {
	where, args := "", []any{}
	if movieID != 0 {
		where, args = " AND movie_id = ?", []any{movieID}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT movie_id, version_id, info_hash FROM grabs
		WHERE media_type = 'movie' AND info_hash != ''`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[trackKey][]string{}
	for rows.Next() {
		var k trackKey
		var h string
		if err := rows.Scan(&k.movie, &k.track, &h); err != nil {
			return nil, err
		}
		if h = normHash(h); imps.hashes[h] {
			out[k] = append(out[k], h)
		}
	}
	return out, rows.Err()
}

// episodeFiles is every episode with a file (or one series'). Two episodes sharing one
// file (a double episode) are two rows; each gets the same answer.
func (s *Service) episodeFiles(ctx context.Context, seriesID int64) ([]libFile, error) {
	where, args := "", []any{}
	if seriesID != 0 {
		where, args = " AND series_id = ?", []any{seriesID}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, series_id, season_number, file_path, size_bytes
		FROM episodes WHERE has_file = 1 AND file_path != ''`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []libFile
	for rows.Next() {
		f := libFile{kind: kindEpisode}
		if err := rows.Scan(&f.id, &f.parent, &f.season, &f.path, &f.size); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// seriesGrab is one imported grab of a series, with the seasons its release names.
type seriesGrab struct {
	hash string
	rel  parser.Release
}

// covers reports whether the grab's release could hold an episode of season. A name
// with no season in it (an anime batch by absolute number) could hold any.
func (g seriesGrab) covers(season int) bool {
	r := g.rel
	switch {
	case r.Complete:
		return true
	case len(r.Seasons) > 0:
		return slices.Contains(r.Seasons, season)
	case r.Season > 0 || r.SeasonExplicit:
		return r.Season == season
	}
	return true
}

func (s *Service) seriesGrabs(ctx context.Context, seriesID int64, imps importIndex) (map[int64][]seriesGrab, error) {
	where, args := "", []any{}
	if seriesID != 0 {
		where, args = " AND movie_id = ?", []any{seriesID}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT movie_id, info_hash, title FROM grabs
		WHERE media_type = 'series' AND info_hash != ''`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]seriesGrab{}
	seen := map[string]bool{}
	for rows.Next() {
		var id int64
		var h, title string
		if err := rows.Scan(&id, &h, &title); err != nil {
			return nil, err
		}
		h = normHash(h)
		key := fmt.Sprint(id, ":", h)
		if !imps.hashes[h] || seen[key] {
			continue
		}
		seen[key] = true
		out[id] = append(out[id], seriesGrab{hash: h, rel: parser.Parse(title)})
	}
	return out, rows.Err()
}

// ErrNotFound is a title that isn't in the library.
var ErrNotFound = errors.New("not in the library")
