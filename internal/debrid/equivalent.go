package debrid

import (
	"context"
	"time"
)

// Equivalents (🟡, Phase 3): a file TorBox hasn't cached exactly, but a release that
// meets the title's quality profile is cached. Found only on demand, when a title is
// checked (CheckMovie, CheckSeries): it searches the indexers, so the daily sweep never
// does it. Information only, like the rest of the indicator.

// EquivalentRow is a film track or episode a cached release would serve.
type EquivalentRow struct {
	Kind RowKind
	ID   int64
}

// EquivalentFinder searches the indexers for one title (media MediaMovie or MediaSeries)
// and answers the rows with a file that a cached release meeting the profile would serve
// (the automation's, wired in main). It may call PickCached.
type EquivalentFinder func(ctx context.Context, media string, id int64) ([]EquivalentRow, error)

// equivalentKeep is how long the daily sweep leaves an equivalent found on demand as it is.
const equivalentKeep = int64(7 * 24 * time.Hour / time.Second)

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

// findEquivalents marks the title's files that aren't exact but that a cached release
// would serve. A search or TorBox that fails leaves the exact check's answer as it is.
func (s *Service) findEquivalents(ctx context.Context, media string, id int64) {
	f := s.equivalentFinder()
	if f == nil || !s.Active(ctx) || s.Provider == nil {
		return
	}
	rows, err := f(ctx, media, id)
	if err != nil {
		s.log().Warn("debrid: couldn't look for similar cached releases", "media", media, "id", id, "err", err)
		return
	}
	now := s.now().Unix()
	for _, r := range rows {
		var q string
		switch r.Kind {
		case RowMovie:
			q = `UPDATE movies SET cache_state = ?, cache_checked_at = ? WHERE id = ? AND has_file = 1 AND movie_file_path != '' AND cache_state != ?`
		case RowVersion:
			q = `UPDATE movie_versions SET cache_state = ?, cache_checked_at = ? WHERE id = ? AND has_file = 1 AND file_path != '' AND cache_state != ?`
		case RowEpisode:
			q = `UPDATE episodes SET cache_state = ?, cache_checked_at = ? WHERE id = ? AND has_file = 1 AND file_path != '' AND cache_state != ?`
		default:
			continue
		}
		if _, err := s.DB.ExecContext(ctx, q, CacheEquivalent, now, r.ID, CacheExact); err != nil {
			s.log().Warn("debrid: couldn't record a similar cached release", "err", err)
			return
		}
	}
}
