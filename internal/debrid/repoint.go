package debrid

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// RepointTask is the repoint sweep's task name.
const RepointTask = "debrid-repoint"

// RepointReport is what one repoint sweep did.
type RepointReport struct {
	Links   int `json:"links"`   // debrid links looked at
	Moved   int `json:"moved"`   // moved to TorBox's own mount
	Waiting int `json:"waiting"` // still on Arrmada's mount: TorBox's WebDAV doesn't list them yet
}

// Repoint moves each link that points into Arrmada's mount to its twin under TorBox's
// own mount, once that path exists with the file's exact size, so steady-state playback
// doesn't depend on Arrmada. The swap is atomic (a new link renamed over the old one), so
// the media server never sees the file missing. Only symlinks into Arrmada's mount are
// touched: a regular file is never replaced, and nothing under a mount is changed.
func (s *Service) Repoint(ctx context.Context) (RepointReport, error) {
	var rep RepointReport
	if !s.Active(ctx) {
		return rep, ErrOff
	}
	roots := s.Roots(ctx)
	rows, err := s.DB.QueryContext(ctx, `SELECT t.path, f.path, f.size, i.name FROM (
		SELECT movie_file_path AS path, debrid_file_id FROM movies WHERE source = 'debrid' AND debrid_file_id > 0 AND movie_file_path <> ''
		UNION SELECT file_path, debrid_file_id FROM movie_versions WHERE source = 'debrid' AND debrid_file_id > 0 AND file_path <> ''
		UNION SELECT file_path, debrid_file_id FROM episodes WHERE source = 'debrid' AND debrid_file_id > 0 AND file_path <> ''
	) t JOIN debrid_files f ON f.id = t.debrid_file_id JOIN debrid_items i ON i.id = f.item_id`)
	if err != nil {
		return rep, err
	}
	type link struct {
		lib, name, item string
		size            int64
	}
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.lib, &l.name, &l.size, &l.item); err != nil {
			rows.Close()
			return rep, err
		}
		links = append(links, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}
	seen := map[string]bool{}
	for _, l := range links {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if seen[l.lib] {
			continue
		}
		seen[l.lib] = true
		fi, err := os.Lstat(l.lib)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			continue // not a link (yet, or any more): nothing to repoint
		}
		t, err := os.Readlink(l.lib)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(l.lib), t)
		}
		if !debridpath.Within(t, debridpath.Roots{Arrmada: roots.Arrmada}) {
			continue // already on TorBox's mount, or not ours
		}
		rep.Links++
		twin, ok := torboxTwin(roots.TorBox, l.item, l.name, l.size)
		if !ok {
			rep.Waiting++
			continue
		}
		// Only while it's still the link to Arrmada's mount that was read above: a delete or
		// an import since leaves it as it is (SwapLink checks under the path's lock).
		if err := debridpath.SwapLink(l.lib, t, twin); err != nil {
			if errors.Is(err, debridpath.ErrNotLink) {
				rep.Links--
				continue // deleted or replaced since it was read: nothing to do
			}
			s.log().Warn("debrid: couldn't move a link to TorBox's mount", "path", l.lib, "err", err)
			rep.Waiting++
			continue
		}
		rep.Moved++
	}
	// A crash's leftover temp links beside the library links (only ours, pointing into a
	// mount, an hour old).
	dirs := map[string]bool{}
	for _, l := range links {
		dirs[filepath.Dir(l.lib)] = true
	}
	for d := range dirs {
		debridpath.SweepTemps(d, time.Hour)
	}
	// A Delete (Locally) a crash interrupted: the local file goes back (offload.go).
	s.RecoverOffloads(ctx)
	// Rows still recorded as served from TorBox whose file is a local one now, and
	// bring-back marks that are done (bringback.go).
	s.settleLocal(ctx)
	s.PruneBringBack(ctx)
	// TorBox files no film or episode uses any more (a title deleted while its link wasn't
	// at its recorded path): forgotten, their items removed from the account.
	s.pruneOrphans(ctx)
	// Items Arrmada added but never linked or discarded (a crash, a lost answer).
	s.sweepAdding(ctx)
	// Turning off: the next step of the chosen way, and Off once nothing is left.
	if s.TurningOff(ctx) {
		s.ContinueTurnOff(ctx)
	}
	if rep.Moved > 0 {
		s.log().Info("debrid: moved links to TorBox's own mount", "moved", rep.Moved, "waiting", rep.Waiting)
	}
	return rep, nil
}

// RepointIfActive is the task's body: a no-op while Off (the task isn't registered then
// anyway).
func (s *Service) RepointIfActive(ctx context.Context) error {
	if !s.Active(ctx) {
		return nil
	}
	_, err := s.Repoint(ctx)
	return err
}
