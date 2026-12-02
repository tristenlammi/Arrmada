package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/tristenlammi/arrmada/internal/store"
)

// Equivalents (🟡): a file TorBox hasn't cached exactly, but another release that meets the
// title's quality profile is cached. Found by a title's Check TorBox, and by the paced
// library search (equivsearch.go), which works through the films and seasons that aren't
// exact a few an hour. Each search is one indexer search for the film or season, one
// batched cache check, and only releases the profile would grab (Eligible). The best cached
// one per file is recorded (debrid_equivalents), so Delete (Locally) can swap the local
// file for it later, after much stricter checks (offload_equiv.go).

// EquivalentRelease is the cached release found for one file.
type EquivalentRelease struct {
	Hash    string `json:"-"`
	Title   string `json:"release"`
	Indexer string `json:"indexer,omitempty"`
	// FileName and FileSize are the matching file inside the torrent, as TorBox's cache
	// check listed it ("" / 0 when it listed none: found when the torrent is added).
	FileName   string `json:"file_name,omitempty"`
	FileSize   int64  `json:"file_size,omitempty"`
	Quality    string `json:"quality,omitempty"`    // "1080p WEB-DL"
	Resolution string `json:"resolution,omitempty"` // "1080p"
}

// EquivalentRow is a film track or episode a cached release would serve, and that release.
type EquivalentRow struct {
	Kind    RowKind
	ID      int64
	Season  int // an episode's season (0 for a film)
	Release EquivalentRelease
}

// EquivalentQuery is what one search covers: a film (Season ignored), one season of a show,
// or every season of a show with files (Season < 0, a title's Check TorBox).
type EquivalentQuery struct {
	Media  string
	ID     int64
	Season int
}

// EquivalentResult is one search's answer: the rows a cached release would serve, and for
// a show which seasons were searched (Seasons), which seasons' searches failed (Failed) and
// how many indexer searches it made. A season in neither wasn't searched (the per-check
// cap): its equivalents stand, and it isn't stamped as searched.
type EquivalentResult struct {
	Rows    []EquivalentRow
	Seasons []int
	Failed  []int
	Queries int
	// Stats counts what the search saw, for the title panel and the log.
	Stats EquivalentStats
	// SeasonStats is Stats per season searched, for a show's title check (the Debrid card's
	// recent searches list each season). Optional: missing, a season's counts are unknown.
	SeasonStats map[int]EquivalentStats
	// recorded is what findEquivalents recorded, per season (0 for a film).
	recorded map[int]foundCount
}

// foundCount is the local files (and their size) a cached release was recorded for.
type foundCount struct {
	files int
	bytes int64
}

// EquivalentStats is what one search found, step by step: the releases the indexers
// answered, those the quality profile would take (for a show, season packs or bigger),
// those TorBox has cached, and those recorded for at least one file.
type EquivalentStats struct {
	Releases int `json:"releases"`
	Eligible int `json:"eligible"`
	Cached   int `json:"cached"`
	Matched  int `json:"matched"`
}

// EquivSearchSummary is a title check's search for other releases, for its panel: for a
// show, how many of its seasons with files were searched.
type EquivSearchSummary struct {
	EquivalentStats
	SeasonsSearched int `json:"seasons_searched,omitempty"`
	SeasonsTotal    int `json:"seasons_total,omitempty"`
}

// EquivalentFinder searches the indexers for one film or season (the automation's, wired in
// main) and answers the rows with a file that a cached release meeting the profile would
// serve, with the release for each.
type EquivalentFinder func(ctx context.Context, q EquivalentQuery) (EquivalentResult, error)

// SetEquivalentFinder installs the search behind the equivalent state.
func (s *Service) SetEquivalentFinder(f EquivalentFinder) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	s.equivalents = f
}

func (s *Service) equivalentFinder() EquivalentFinder {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	return s.equivalents
}

// findEquivalents searches for q and records what it found: each found file becomes
// equivalent (unless it's exact) with its release, and a file in q's scope that was
// equivalent and wasn't found again goes back to unchecked. A search or TorBox that fails
// changes nothing. It answers how many files and bytes have a cached copy now.
func (s *Service) findEquivalents(ctx context.Context, q EquivalentQuery) (int, int64, EquivalentResult, error) {
	f := s.equivalentFinder()
	if f == nil || !s.Active(ctx) || s.Provider == nil {
		return 0, 0, EquivalentResult{}, nil
	}
	res, err := f(ctx, q)
	if err != nil {
		s.log().Warn("debrid: couldn't look for other cached releases", "media", q.Media, "id", q.ID, "season", q.Season, "err", err)
		return 0, 0, res, err
	}
	n, b, per, err := s.recordEquivalents(ctx, q, res)
	res.recorded = per
	return n, b, res, err
}

// recordEquivalents writes a search's answer (findEquivalents).
func (s *Service) recordEquivalents(ctx context.Context, q EquivalentQuery, res EquivalentResult) (n int, bytes int64, per map[int]foundCount, err error) {
	found := res.Rows
	now := s.now().Unix()
	err = store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
		n, bytes, per = 0, 0, map[int]foundCount{}
		keep := map[RowRef]bool{}
		for _, r := range found {
			table, col, ok := rowTable(r.Kind)
			if !ok || r.Release.Hash == "" {
				continue
			}
			var path string
			var size int64
			err := tx.QueryRowContext(ctx, `SELECT `+col+`, `+sizeExpr(r.Kind)+` FROM `+table+`
				WHERE id = ? AND has_file = 1 AND `+col+` != '' AND source = 'local' AND cache_state != ?`, r.ID, CacheExact).Scan(&path, &size)
			if errors.Is(err, sql.ErrNoRows) {
				continue // exact, served from TorBox, or no file: nothing to record
			}
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET cache_state = ?, cache_checked_at = ? WHERE id = ?`, CacheEquivalent, now, r.ID); err != nil {
				return err
			}
			rel := r.Release
			if _, err := tx.ExecContext(ctx, `INSERT INTO debrid_equivalents
				(kind, row_id, info_hash, release_title, indexer, file_name, file_size, quality, resolution, local_path, local_size, found_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(kind, row_id) DO UPDATE SET info_hash = excluded.info_hash, release_title = excluded.release_title,
					indexer = excluded.indexer, file_name = excluded.file_name, file_size = excluded.file_size, quality = excluded.quality,
					resolution = excluded.resolution, local_path = excluded.local_path, local_size = excluded.local_size, found_at = excluded.found_at`,
				string(r.Kind), r.ID, normHash(rel.Hash), rel.Title, rel.Indexer, rel.FileName, rel.FileSize, rel.Quality, rel.Resolution,
				path, size, now); err != nil {
				return err
			}
			if !keep[RowRef{Kind: r.Kind, ID: r.ID}] {
				keep[RowRef{Kind: r.Kind, ID: r.ID}] = true
				n++
				bytes += size
				c := per[r.Season]
				c.files++
				c.bytes += size
				per[r.Season] = c
			}
		}
		// What was equivalent in scope and wasn't found again isn't any more.
		for _, st := range equivScope(q, res) {
			rows, err := tx.QueryContext(ctx, st.sql, st.args...)
			if err != nil {
				return err
			}
			var stale []RowRef
			for rows.Next() {
				var k string
				var id int64
				if err := rows.Scan(&k, &id); err != nil {
					rows.Close()
					return err
				}
				if r := (RowRef{Kind: RowKind(k), ID: id}); !keep[r] {
					stale = append(stale, r)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for _, r := range stale {
				table, _, _ := rowTable(r.Kind)
				if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET cache_state = '', cache_checked_at = 0 WHERE id = ? AND cache_state = ?`, r.ID, CacheEquivalent); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM debrid_equivalents WHERE kind = ? AND row_id = ?`, string(r.Kind), r.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		s.log().Warn("debrid: couldn't record other cached releases", "err", err)
	}
	return n, bytes, per, err
}

// equivScope is the rows (kind, id) in a search's scope that read equivalent now: a film's,
// or a show's in the seasons actually searched (a season whose search failed, or that the
// cap left out, keeps what it had).
func equivScope(q EquivalentQuery, res EquivalentResult) []stmt {
	if q.Media == MediaSeries {
		var out []stmt
		for _, n := range res.Seasons {
			out = append(out, stmt{`SELECT 'episode', id FROM episodes WHERE series_id = ? AND season_number = ? AND cache_state = 'equivalent'`, []any{q.ID, n}})
		}
		return out
	}
	switch q.Media {
	case MediaMovie:
		return []stmt{
			{`SELECT 'movie', id FROM movies WHERE id = ? AND cache_state = 'equivalent'`, []any{q.ID}},
			{`SELECT 'version', id FROM movie_versions WHERE movie_id = ? AND cache_state = 'equivalent'`, []any{q.ID}},
		}
	}
	return nil
}

// EquivalentRecord is the release recorded for a file read as equivalent, and the local
// file it was found for.
type EquivalentRecord struct {
	EquivalentRelease
	LocalPath string
	LocalSize int64
	FoundAt   int64
}

// ErrNoEquivalent is a file with no other release recorded (or one recorded for a file
// that has changed since).
var ErrNoEquivalent = errors.New("no other cached release is recorded for this file; check TorBox again")

// EquivalentFor is the release recorded for row, which must still read equivalent with
// the same local file it was found for. Only while On or Paused.
func (s *Service) EquivalentFor(ctx context.Context, row RowRef) (EquivalentRecord, error) {
	if !s.Active(ctx) {
		return EquivalentRecord{}, ErrOff
	}
	table, col, ok := rowTable(row.Kind)
	if !ok {
		return EquivalentRecord{}, ErrBadLink
	}
	var r EquivalentRecord
	var path, state string
	var size int64
	err := s.DB.QueryRowContext(ctx, `SELECT e.info_hash, e.release_title, e.indexer, e.file_name, e.file_size, e.quality, e.resolution,
		e.local_path, e.local_size, e.found_at, t.`+col+`, `+qualified("t", sizeExpr(row.Kind))+`, t.cache_state
		FROM debrid_equivalents e JOIN `+table+` t ON t.id = e.row_id
		WHERE e.kind = ? AND e.row_id = ?`, string(row.Kind), row.ID).Scan(
		&r.Hash, &r.Title, &r.Indexer, &r.FileName, &r.FileSize, &r.Quality, &r.Resolution,
		&r.LocalPath, &r.LocalSize, &r.FoundAt, &path, &size, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNoEquivalent
	}
	if err != nil {
		return r, err
	}
	if state != CacheEquivalent || path != r.LocalPath || size != r.LocalSize || !validHash(r.Hash) {
		return r, fmt.Errorf("%w (the file changed since it was found)", ErrNoEquivalent)
	}
	return r, nil
}

// qualified prefixes sizeExpr's column names with a table alias.
func qualified(alias, expr string) string {
	switch expr {
	case `size_bytes`:
		return alias + `.size_bytes`
	}
	return `COALESCE(CASE WHEN json_valid(` + alias + `.media_json) THEN json_extract(` + alias + `.media_json, '$.size_bytes') END, 0)`
}

// equivalentsOf is the release recorded per row of one table, for a title's panel.
func (s *Service) equivalentsOf(ctx context.Context, kind RowKind, ids []int64) map[int64]*EquivalentRelease {
	out := map[int64]*EquivalentRelease{}
	if len(ids) == 0 {
		return out
	}
	q := `SELECT row_id, release_title, indexer, file_name, file_size, quality, resolution FROM debrid_equivalents WHERE kind = ? AND row_id IN (`
	args := []any{string(kind)}
	for i, id := range ids {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, id)
	}
	rows, err := s.DB.QueryContext(ctx, q+`)`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r EquivalentRelease
		if rows.Scan(&id, &r.Title, &r.Indexer, &r.FileName, &r.FileSize, &r.Quality, &r.Resolution) == nil {
			out[id] = &r
		}
	}
	return out
}
