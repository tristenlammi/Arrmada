package debrid

import (
	"context"
	"fmt"
	"io/fs"
	"os"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Bring back locally (Phase 4): an admin wants files served from TorBox on local disk
// again. The rows are marked (debrid_bring_back); the grabbing side (internal/automation)
// then treats each marked row that's still served from TorBox as wanted, never offers it
// to TorBox, and lets the local file's import replace the link the normal way. The link
// stays until then: nothing here touches a file. A mark is dropped once its row is no
// longer served from TorBox (PruneBringBack).

// MarkBringBack marks rows of a title to be brought back locally. Only rows served from
// TorBox now are marked; it answers how many. While On or Paused (Paused is the "stop
// using TorBox" state, so bringing files back is exactly what it's for).
func (s *Service) MarkBringBack(ctx context.Context, media string, titleID int64, rows []RowRef) (int, error) {
	if !s.Active(ctx) {
		return 0, ErrOff
	}
	if media != MediaMovie && media != MediaSeries {
		return 0, fmt.Errorf("unknown media %q", media)
	}
	n := 0
	for _, r := range rows {
		table, _, ok := rowTable(r.Kind)
		if !ok {
			continue
		}
		res, err := s.DB.ExecContext(ctx, `INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at)
			SELECT ?, id, ?, ?, ? FROM `+table+` WHERE id = ? AND source = 'debrid'
			ON CONFLICT (kind, row_id) DO NOTHING`, string(r.Kind), media, titleID, s.now().Unix(), r.ID)
		if err != nil {
			return n, err
		}
		if c, _ := res.RowsAffected(); c > 0 {
			n++
		}
	}
	return n, nil
}

// lostFile is the SQL for "the TorBox file a row (alias t) is served by is on an item the
// keeper couldn't add back" (keeper.go): such a row is wanted, like a bring-back mark.
const lostFile = `EXISTS (SELECT 1 FROM debrid_files lf JOIN debrid_items li ON li.id = lf.item_id WHERE lf.id = t.debrid_file_id AND li.status = 'lost')`

// BringingBack reports whether a row served from TorBox is wanted on local disk: marked
// to come back (an admin's Bring back, or turning off), or on a TorBox item the keeper
// couldn't add back (its link stays until something replaces it). Off, it's false and
// nothing is read.
func (s *Service) BringingBack(ctx context.Context, kind RowKind, id int64) bool {
	if s == nil || !s.Active(ctx) {
		return false
	}
	table, _, ok := rowTable(kind)
	if !ok {
		return false
	}
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` t WHERE t.id = ? AND t.source = 'debrid' AND (
		EXISTS (SELECT 1 FROM debrid_bring_back b WHERE b.kind = ? AND b.row_id = t.id) OR `+lostFile+`)`, id, string(kind)).Scan(&n)
	return err == nil && n > 0
}

// BringBackMarked reports whether a row served from TorBox is marked to come back locally
// (not merely lost): such a row never goes to TorBox again. Off, false with nothing read.
func (s *Service) BringBackMarked(ctx context.Context, kind RowKind, id int64) bool {
	if s == nil || !s.Active(ctx) {
		return false
	}
	table, _, ok := rowTable(kind)
	if !ok {
		return false
	}
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_bring_back b JOIN `+table+` t ON t.id = b.row_id
		WHERE b.kind = ? AND b.row_id = ? AND t.source = 'debrid'`, string(kind), id).Scan(&n)
	return err == nil && n > 0
}

// BringBackTitles is the titles of media with rows still to bring back (marked, or on a
// TorBox item the keeper couldn't add back), by id. Off, it's empty and nothing is read.
func (s *Service) BringBackTitles(ctx context.Context, media string) (map[int64]bool, error) {
	out := map[int64]bool{}
	if s == nil || !s.Active(ctx) {
		return out, nil
	}
	q := `SELECT DISTINCT b.title_id FROM debrid_bring_back b
		LEFT JOIN movies m ON b.kind = 'movie' AND m.id = b.row_id
		LEFT JOIN movie_versions v ON b.kind = 'version' AND v.id = b.row_id
		LEFT JOIN episodes e ON b.kind = 'episode' AND e.id = b.row_id
		WHERE b.media = ? AND COALESCE(m.source, v.source, e.source) = 'debrid'`
	if media == MediaMovie {
		q += ` UNION SELECT t.id FROM movies t WHERE t.source = 'debrid' AND ` + lostFile +
			` UNION SELECT t.movie_id FROM movie_versions t WHERE t.source = 'debrid' AND ` + lostFile
	} else {
		q += ` UNION SELECT t.series_id FROM episodes t WHERE t.source = 'debrid' AND ` + lostFile
	}
	rows, err := s.DB.QueryContext(ctx, q, media)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// BringBackEpisodes is a show's episode rows still to bring back (marked, or on a TorBox
// item the keeper couldn't add back), by id.
func (s *Service) BringBackEpisodes(ctx context.Context, seriesID int64) map[int64]bool {
	return s.episodesWhere(ctx, seriesID, `EXISTS (SELECT 1 FROM debrid_bring_back b WHERE b.kind = 'episode' AND b.row_id = t.id) OR `+lostFile)
}

// MarkedEpisodes is a show's episode rows marked to come back locally (not merely lost):
// a season with any never goes to TorBox.
func (s *Service) MarkedEpisodes(ctx context.Context, seriesID int64) map[int64]bool {
	return s.episodesWhere(ctx, seriesID, `EXISTS (SELECT 1 FROM debrid_bring_back b WHERE b.kind = 'episode' AND b.row_id = t.id)`)
}

func (s *Service) episodesWhere(ctx context.Context, seriesID int64, cond string) map[int64]bool {
	out := map[int64]bool{}
	if s == nil || !s.Active(ctx) {
		return out
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT t.id FROM episodes t WHERE t.series_id = ? AND t.source = 'debrid' AND (`+cond+`)`, seriesID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// PruneBringBack drops marks whose row is no longer served from TorBox (its local file
// landed, or the row went).
func (s *Service) PruneBringBack(ctx context.Context) {
	for _, q := range []string{
		`DELETE FROM debrid_bring_back WHERE kind = 'movie' AND NOT EXISTS (SELECT 1 FROM movies t WHERE t.id = row_id AND t.source = 'debrid')`,
		`DELETE FROM debrid_bring_back WHERE kind = 'version' AND NOT EXISTS (SELECT 1 FROM movie_versions t WHERE t.id = row_id AND t.source = 'debrid')`,
		`DELETE FROM debrid_bring_back WHERE kind = 'episode' AND NOT EXISTS (SELECT 1 FROM episodes t WHERE t.id = row_id AND t.source = 'debrid')`,
	} {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			s.log().Warn("debrid: couldn't tidy the bring-back list", "err", err)
		}
	}
}

// settleLocal makes rows recorded as served from TorBox local again when their file is a
// regular file now (a local import replaced the link under another path's rules, or a
// file took the link's place). Each is looked at under its path's lock, so a Delete
// (Locally) swapping a link in right now is never undone here. Only the database changes.
func (s *Service) settleLocal(ctx context.Context) {
	type row struct {
		table, path string
		id, file    int64
	}
	var rows []row
	for _, q := range []struct{ table, col string }{{"movies", "movie_file_path"}, {"movie_versions", "file_path"}, {"episodes", "file_path"}} {
		rs, err := s.DB.QueryContext(ctx, `SELECT id, `+q.col+`, debrid_file_id FROM `+q.table+` WHERE source = 'debrid' AND `+q.col+` <> ''`)
		if err != nil {
			return
		}
		for rs.Next() {
			r := row{table: q.table}
			if rs.Scan(&r.id, &r.path, &r.file) == nil {
				rows = append(rows, r)
			}
		}
		rs.Close()
	}
	for _, r := range rows {
		func() {
			unlock := debridpath.Lock(r.path)
			defer unlock()
			fi, err := os.Lstat(r.path)
			if err != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				return
			}
			s.cleanupMu.Lock()
			defer s.cleanupMu.Unlock()
			if _, err := s.DB.ExecContext(ctx, `UPDATE `+r.table+` SET source = 'local', debrid_file_id = 0 WHERE id = ? AND source = 'debrid' AND debrid_file_id = ?`, r.id, r.file); err != nil {
				return
			}
			s.log().Info("debrid: a file served from TorBox is a local file now", "path", r.path)
			if err := s.dropUnusedFileLocked(ctx, r.file); err != nil {
				s.log().Warn("debrid: couldn't forget an unused TorBox file", "err", err)
			}
		}()
	}
}
