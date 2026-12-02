package automation

import (
	"context"
	"errors"
	"fmt"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

// Bulk Delete (Locally): an admin's selection on the Movies or TV list, run title by title
// through the very same Delete (Locally) a title's page runs (DeleteMovieLocally /
// DeleteSeriesLocally with no narrower scope: every file TorBox has cached exactly or has
// another release recorded for). Nothing here deletes anything itself, and nothing new
// decides which files go: per file the single-title checks run unchanged, and a file
// TorBox has neither exactly nor as another release is never tried, so it stays on disk.
//
// A restart mid-run leaves no more than a single title's run would: the file being swapped
// is put right by the offload journal's recovery, the titles done are done, and the job
// is marked interrupted (jobs don't resume), so the titles not reached are untouched.

// MaxBulkLocalDelete is the most titles one bulk Delete (Locally) takes.
const MaxBulkLocalDelete = 2000

// BulkLocalDeleteTitle is one title's outcome in a bulk Delete (Locally).
type BulkLocalDeleteTitle struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	// Skipped says why nothing was tried for it ("nothing cached on TorBox", …).
	Skipped string `json:"skipped,omitempty"`
	// Kept: its files TorBox has neither exactly nor as another release; they stay on disk
	// and weren't tried.
	Kept    int                 `json:"kept,omitempty"`
	Summary *LocalDeleteSummary `json:"summary,omitempty"`
}

// BulkLocalDeleteSummary is a bulk Delete (Locally)'s outcome, title by title (the job's
// result).
type BulkLocalDeleteSummary struct {
	Titles     []BulkLocalDeleteTitle `json:"titles"`
	Moved      int                    `json:"moved"`   // files now served from TorBox
	Stayed     int                    `json:"stayed"`  // files tried that stayed local
	Skipped    int                    `json:"skipped"` // titles with nothing tried
	FreedBytes int64                  `json:"freed_bytes"`
	// Stopped: the run stopped before the end (TorBox paused or turned off, the job
	// cancelled); the titles after it weren't touched.
	Stopped string `json:"stopped,omitempty"`
}

func (s *BulkLocalDeleteSummary) add(t BulkLocalDeleteTitle) {
	s.Titles = append(s.Titles, t)
	if t.Summary == nil {
		s.Skipped++
		return
	}
	s.Moved += t.Summary.Moved
	s.Stayed += t.Summary.Stayed
	s.FreedBytes += t.Summary.FreedBytes
}

// DeleteLocallyBulk runs Delete (Locally) on each of a selection of films (media "movie")
// or shows ("series"), one title at a time. progress, when set, hears each title as it
// starts. Only while TorBox is On; it stops (leaving the rest untouched) if it's paused or
// turned off meanwhile.
func (c *Coordinator) DeleteLocallyBulk(ctx context.Context, media string, ids []int64, progress func(done, total int, title string)) (BulkLocalDeleteSummary, error) {
	sum := BulkLocalDeleteSummary{Titles: []BulkLocalDeleteTitle{}}
	if c.debrid == nil || !c.debrid.OffloadOn(ctx) {
		return sum, debrid.ErrNotOn
	}
	if media != debrid.MediaMovie && media != debrid.MediaSeries {
		return sum, fmt.Errorf("unknown kind of title %q", media)
	}
	seen := map[int64]bool{}
	var list []int64
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			list = append(list, id)
		}
	}
	for i, id := range list {
		name := c.bulkTitleName(ctx, media, id)
		if progress != nil {
			progress(i, len(list), name)
		}
		if sum.Stopped == "" {
			switch {
			case ctx.Err() != nil:
				sum.Stopped = "the job was stopped"
			case !c.debrid.OffloadOn(ctx):
				sum.Stopped = debrid.ErrNotOn.Error()
			}
		}
		if sum.Stopped != "" {
			sum.add(BulkLocalDeleteTitle{ID: id, Title: name, Skipped: "not reached: " + sum.Stopped})
			continue
		}
		sum.add(c.deleteTitleLocally(ctx, media, id, name))
	}
	if progress != nil {
		progress(len(list), len(list), "")
	}
	return sum, nil
}

// deleteTitleLocally is one title of a bulk run: skipped when nothing of it is cached,
// else the title's own Delete (Locally).
func (c *Coordinator) deleteTitleLocally(ctx context.Context, media string, id int64, name string) BulkLocalDeleteTitle {
	out := BulkLocalDeleteTitle{ID: id, Title: name}
	var files debrid.TitleFiles
	var err error
	if media == debrid.MediaMovie {
		files, err = c.debrid.MovieFiles(ctx, id)
	} else {
		files, err = c.debrid.SeriesFiles(ctx, id)
	}
	if err != nil {
		out.Skipped = bulkSkipReason(err)
		return out
	}
	can := 0
	for _, f := range files.Files {
		switch {
		case f.Served:
		case offloadRefusal(f) == "":
			can++
		default:
			out.Kept++
		}
	}
	if can == 0 {
		out.Skipped = "nothing cached on TorBox"
		return out
	}
	var s LocalDeleteSummary
	if media == debrid.MediaMovie {
		s, err = c.DeleteMovieLocally(ctx, id, nil)
	} else {
		s, err = c.DeleteSeriesLocally(ctx, id, -1, 0)
	}
	if err != nil {
		out.Skipped = bulkSkipReason(err)
		return out
	}
	out.Summary = &s
	return out
}

func bulkSkipReason(err error) string {
	switch {
	case errors.Is(err, debrid.ErrNotFound):
		return "not in the library any more"
	case errors.Is(err, ErrLocalDeleteBusy):
		return ErrLocalDeleteBusy.Error()
	}
	return offloadReason(err)
}

// bulkTitleName is a title's name for the summary ("" when it can't be read).
func (c *Coordinator) bulkTitleName(ctx context.Context, media string, id int64) string {
	if media == debrid.MediaMovie && c.movies != nil {
		if m, err := c.movies.Get(ctx, id); err == nil {
			return m.Shown()
		}
	}
	if media == debrid.MediaSeries && c.series != nil {
		if s, err := c.series.Get(ctx, id); err == nil {
			return s.Title
		}
	}
	return fmt.Sprintf("#%d", id)
}
