package automation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/series"
)

// EpisodeChoice is what a person said one file is, in Manual import: its season and
// episode(s) and, when its name doesn't say, its quality ("1080p WEB-DL"; "" is as named).
type EpisodeChoice struct {
	Season   int
	Episodes []int
	Quality  string
}

var reChosenQuality = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 .-]{0,39}$`)

// ManualImportSeriesAs imports one file into a show as the episode(s) a person chose,
// whatever its name says (#156). The quality gate isn't applied: they chose the file, and
// an episode's earlier file goes to the recycle bin, as when mapping a held download's
// files. A choice that can't be used is ErrBadMapping, before anything is touched.
func (c *Coordinator) ManualImportSeriesAs(ctx context.Context, seriesID int64, path string, ch EpisodeChoice) error {
	if c.series == nil || c.imp == nil {
		return fmt.Errorf("series module not ready")
	}
	s, err := c.series.Get(ctx, seriesID)
	if err != nil {
		return err
	}
	name := filepath.Base(path)
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() || !isVideoName(path) {
		return badMapping("%q isn't a video file", name)
	}
	eps := append([]int(nil), ch.Episodes...)
	slices.Sort(eps)
	eps = slices.Compact(eps)
	if ch.Season < 0 || len(eps) == 0 {
		return badMapping("choose a season and at least one episode")
	}
	for _, ep := range eps {
		if ep <= 0 || !c.series.EpisodeExists(ctx, s.ID, ch.Season, ep) {
			return badMapping("%s has no S%02dE%02d", s.Title, ch.Season, ep)
		}
	}
	rel, source := parser.Parse(name), name
	if q := strings.TrimSpace(ch.Quality); q != "" {
		if !reChosenQuality.MatchString(q) {
			return badMapping("%q isn't a quality", q)
		}
		// Recorded as a release name that says the chosen quality, since that is what
		// upgrades and the profile read; the file's own codec and group stay in it.
		source = fmt.Sprintf("%s S%02dE%02d %s %s", s.Title, ch.Season, eps[0], q, rel.Codec)
		if source = strings.TrimSpace(source); rel.Group != "" {
			source += "-" + rel.Group
		}
		chosen := parser.Parse(source)
		if chosen.Resolution == parser.ResUnknown && chosen.Source == parser.SourceUnknown {
			return badMapping("%q isn't a quality", q)
		}
		rel.Resolution, rel.ResolutionInferred = chosen.Resolution, chosen.ResolutionInferred
		rel.Source, rel.SourceInferred = chosen.Source, chosen.SourceInferred
	}
	imp, folder, err := c.seriesImportPlacement(ctx, s)
	if err != nil {
		return err
	}
	ei, ok, err := imp.ImportEpisodeAsRelease(folder, s.Title, s.Year, ch.Season, eps[0], path, rel)
	if err != nil {
		return err
	}
	if !ok {
		return badMapping("%q is empty", name)
	}
	var placed []series.EpisodeRef
	var failed error
	for _, ep := range eps {
		if err := c.series.SupersedeEpisodeFile(ctx, s.ID, ch.Season, ep, ei.TargetPath, ei.SizeBytes, source); err != nil {
			failed = errors.Join(failed, fmt.Errorf("S%02dE%02d: %w", ch.Season, ep, err))
			continue
		}
		placed = append(placed, series.EpisodeRef{Season: ch.Season, Episode: ep})
	}
	if len(placed) > 0 {
		c.series.AddEvent(ctx, s.ID, "imported", fmt.Sprintf("Imported S%02dE%02d by hand from %s", ch.Season, eps[0], name))
		c.seriesImported(ctx, s.ID, placed)
	}
	if failed == nil {
		c.recordHashForContentPath(ctx, path, 0) // a single-file download, now dealt with
	}
	return failed
}
