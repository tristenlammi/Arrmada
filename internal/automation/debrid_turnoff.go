package automation

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

// Turning TorBox off by dropping its files (Phase 5 of docs/roadmap/DEBRID.md): the debrid
// service removes each link (only the link; never a file) and then asks here to record
// the film track or episode as having no file, the way a file found missing from disk is
// recorded. A monitored title is then wanted, and once TorBox is Off the normal searches
// find it. Nothing here touches the disk.

// debridDropped records a dropped TorBox file's film track or episode as having no file.
func (c *Coordinator) debridDropped(ctx context.Context, r debrid.DropRow) error {
	name := filepath.Base(r.Path)
	switch r.Kind {
	case debrid.RowMovie, debrid.RowVersion:
		if c.movies == nil {
			return debrid.ErrNoRecorder
		}
		vid := int64(0)
		if r.Kind == debrid.RowVersion {
			vid = r.ID
		}
		// It checks the file really is gone from disk first, and never touches it.
		if err := c.movies.ForgetMissingFile(ctx, r.TitleID, vid); err != nil {
			return err
		}
		c.movies.AddEvent(ctx, r.TitleID, "debrid_dropped", "Dropped from TorBox (TorBox turned off): "+name)
		return nil
	case debrid.RowEpisode:
		if c.series == nil {
			return debrid.ErrNoRecorder
		}
		_, err := c.series.ForgetEpisodeFileAt(ctx, r.TitleID, r.Season, r.Episode, r.Path,
			fmt.Sprintf("S%02dE%02d dropped from TorBox (TorBox turned off): %s", r.Season, r.Episode, name))
		return err
	}
	return fmt.Errorf("unknown row kind %q", r.Kind)
}
