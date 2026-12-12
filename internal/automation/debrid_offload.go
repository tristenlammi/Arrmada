package automation

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/safego"
	"github.com/tristenlammi/arrmada/internal/series"
)

// Delete (Locally) and Bring back locally, Phase 4 of docs/roadmap/DEBRID.md.
//
// Delete (Locally) is an admin's explicit choice, title by title: each chosen film track or
// episode whose file TorBox has cached exactly is re-checked, added to the account (or
// reused), swapped for a link at the same path and its local file deleted the normal way
// (debrid.Service.Offload). File by file: one that fails stays local, untouched, and the
// rest go on. It is the only path in Arrmada that removes a local file because of TorBox.
//
// Bring back locally marks files served from TorBox to come back to local disk. The grabs
// then treat them as wanted, never offer them to TorBox, and the local file's import
// replaces the link the normal way; the link stays until then.

// DeletedLocally starts the history line of a file Delete (Locally) swapped for TorBox's.
const DeletedLocally = "Deleted locally (now from TorBox)"

// ErrNotMonitored is a Bring back locally of a file that isn't searched for: it would
// never come back.
var ErrNotMonitored = errors.New("only monitored files are searched for, so this one would never come back")

// ErrLocalDeleteBusy is a Delete (Locally) of a title that already has one running.
var ErrLocalDeleteBusy = errors.New("a Delete (Locally) is already running for this title")

// LocalDeleteResult is one file's outcome.
type LocalDeleteResult struct {
	Label     string `json:"label"`
	VersionID int64  `json:"version_id,omitempty"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
	Done      bool   `json:"done"`
	Reason    string `json:"reason,omitempty"` // why it stayed local
	Bytes     int64  `json:"bytes,omitempty"`  // freed
	// Note: done, but its space isn't free yet (another copy of the file, still seeding).
	Note string `json:"note,omitempty"`
	// Release: the other release the file was swapped for (an equivalent), "" for the
	// same file.
	Release string `json:"release,omitempty"`
}

// LocalDeleteSummary is a Delete (Locally) run's outcome, file by file.
type LocalDeleteSummary struct {
	Results    []LocalDeleteResult `json:"results"`
	Moved      int                 `json:"moved"`
	Stayed     int                 `json:"stayed"`
	FreedBytes int64               `json:"freed_bytes"`
}

func (s *LocalDeleteSummary) add(r LocalDeleteResult) {
	s.Results = append(s.Results, r)
	if r.Done {
		s.Moved++
		if r.Note == "" {
			s.FreedBytes += r.Bytes
		}
	} else {
		s.Stayed++
	}
}

// offloadBusy holds the titles with a Delete (Locally) running.
var (
	offloadMu   sync.Mutex
	offloadBusy = map[string]bool{}
)

func claimOffload(key string) (release func(), ok bool) {
	offloadMu.Lock()
	defer offloadMu.Unlock()
	if offloadBusy[key] {
		return nil, false
	}
	offloadBusy[key] = true
	return func() {
		offloadMu.Lock()
		delete(offloadBusy, key)
		offloadMu.Unlock()
	}, true
}

// offloadUnit is one file to swap: its rows (two for a double episode) at one path.
type offloadUnit struct {
	rows    []debrid.RowRef
	path    string
	result  LocalDeleteResult
	seconds int
	// equivalent: TorBox has another release cached, not this file (debrid_equiv.go).
	equivalent        bool
	movieID, seriesID int64
}

// DeleteMovieLocally runs Delete (Locally) on a film's tracks: versionIDs (0 = the main
// file), or every track TorBox has cached exactly when there are none.
func (c *Coordinator) DeleteMovieLocally(ctx context.Context, movieID int64, versionIDs []int64) (LocalDeleteSummary, error) {
	var sum LocalDeleteSummary
	if c.debrid == nil || !c.debrid.OffloadOn(ctx) || c.movies == nil {
		return sum, debrid.ErrNotOn
	}
	release, ok := claimOffload(fmt.Sprint("movie:", movieID))
	if !ok {
		return sum, ErrLocalDeleteBusy
	}
	defer release()
	m, err := c.movies.Get(ctx, movieID)
	if err != nil {
		return sum, err
	}
	state, err := c.debrid.MovieFiles(ctx, movieID)
	if err != nil {
		return sum, err
	}
	versions, err := c.movies.VersionRows(ctx, movieID)
	if err != nil {
		return sum, err
	}
	want := map[int64]bool{}
	for _, id := range versionIDs {
		want[id] = true
	}
	files := map[int64]debrid.FileCache{}
	for _, f := range state.Files {
		files[f.VersionID] = f
	}
	var units []offloadUnit
	for _, v := range versions {
		vid := v.ID
		if v.IsDefault {
			vid = 0
		}
		if !v.HasFile || v.FilePath == "" || (len(want) > 0 && !want[vid]) {
			continue
		}
		label := v.Label
		if v.IsDefault || label == "" {
			label = "Main file"
		}
		res := LocalDeleteResult{Label: label, VersionID: vid}
		f := files[vid]
		if len(want) == 0 && offloadRefusal(f) != "" {
			continue // the whole film: only what can go
		}
		kind, rid := movieRow(m, v)
		units = append(units, offloadUnit{rows: []debrid.RowRef{{Kind: kind, ID: rid}}, path: v.FilePath, result: res, seconds: c.recordedSeconds(ctx, kind, rid),
			equivalent: f.State == debrid.CacheEquivalent, movieID: m.ID})
		if why := offloadRefusal(f); why != "" {
			units[len(units)-1].result.Reason = why
		}
	}
	for _, id := range versionIDs {
		if !slicesHasVersion(units, id) {
			sum.add(LocalDeleteResult{Label: fmt.Sprint("Track ", id), VersionID: id, Reason: "no file for that track"})
		}
	}
	for i, u := range units {
		reportFiles(ctx, i, len(units))
		r := c.offloadUnit(ctx, u)
		if r.Done && !u.equivalent { // an equivalent's line names its release (afterEquivSwap)
			c.movies.AddEvent(ctx, m.ID, "deleted_locally", DeletedLocally+": "+filepath.Base(u.path))
		}
		sum.add(r)
	}
	reportFiles(ctx, len(units), len(units))
	return sum, nil
}

func slicesHasVersion(us []offloadUnit, vid int64) bool {
	for _, u := range us {
		if u.result.VersionID == vid {
			return true
		}
	}
	return false
}

// offloadRefusal is why a file can't be deleted locally, by its indicator state ("" when
// it can): TorBox has it cached exactly, or another release of it (an equivalent).
func offloadRefusal(f debrid.FileCache) string {
	switch {
	case f.Served:
		return "already served from TorBox"
	case f.State != debrid.CacheExact && f.State != debrid.CacheEquivalent:
		return "TorBox doesn't have this file or another release of it cached"
	}
	return ""
}

// DeleteSeriesLocally runs Delete (Locally) on a show's episodes: one episode (season and
// episode), a season (episode 0), or every season (season -1). Only episodes TorBox has
// cached exactly go; each is reported.
func (c *Coordinator) DeleteSeriesLocally(ctx context.Context, seriesID int64, season, episode int) (LocalDeleteSummary, error) {
	var sum LocalDeleteSummary
	if c.debrid == nil || !c.debrid.OffloadOn(ctx) || c.series == nil {
		return sum, debrid.ErrNotOn
	}
	release, ok := claimOffload(fmt.Sprint("series:", seriesID))
	if !ok {
		return sum, ErrLocalDeleteBusy
	}
	defer release()
	s, err := c.series.Get(ctx, seriesID)
	if err != nil {
		return sum, err
	}
	state, err := c.debrid.SeriesFiles(ctx, seriesID)
	if err != nil {
		return sum, err
	}
	files := map[[2]int]debrid.FileCache{}
	for _, f := range state.Files {
		files[[2]int{f.Season, f.Episode}] = f
	}
	// Every episode file, with every episode recording it (a double episode is two rows at
	// one path): a file goes with all its episodes or not at all.
	type group struct {
		unit    offloadUnit
		inScope bool // one of its episodes was asked for
		canGo   bool // one of the asked-for episodes can go
		why     string
		states  map[string]bool
	}
	byPath := map[string]*group{}
	var order []string
	for _, sn := range s.Seasons {
		for _, e := range sn.Episodes {
			if !e.HasFile || e.FilePath == "" {
				continue
			}
			g := byPath[e.FilePath]
			if g == nil {
				g = &group{unit: offloadUnit{path: e.FilePath, seriesID: s.ID, result: LocalDeleteResult{Season: e.SeasonNumber, Episode: e.EpisodeNumber,
					Label: fmt.Sprintf("S%02dE%02d", e.SeasonNumber, e.EpisodeNumber)}}, states: map[string]bool{}}
				byPath[e.FilePath] = g
				order = append(order, e.FilePath)
			} else {
				g.unit.result.Label += fmt.Sprintf("-E%02d", e.EpisodeNumber)
			}
			g.unit.rows = append(g.unit.rows, debrid.RowRef{Kind: debrid.RowEpisode, ID: e.ID})
			fc := files[[2]int{e.SeasonNumber, e.EpisodeNumber}]
			g.states[fc.State] = true
			why := offloadRefusal(fc)
			if why != "" && g.why == "" {
				g.why = why
			}
			if (season < 0 || sn.SeasonNumber == season) && (episode == 0 || e.EpisodeNumber == episode) {
				g.inScope = true
				g.canGo = g.canGo || why == ""
			}
		}
	}
	var picked []string
	for _, p := range order {
		g := byPath[p]
		switch {
		case !g.inScope:
			continue
		case episode == 0 && !g.canGo:
			continue // a season or show: only what can go
		}
		if g.why != "" && len(g.unit.rows) > 1 && g.canGo {
			g.why = "another episode in the same file can't go with it (" + g.why + ")"
		}
		if g.why == "" && len(g.states) > 1 {
			g.why = "the episodes in this file aren't cached the same way on TorBox (one exactly, one as another release)"
		}
		g.unit.equivalent = g.states[debrid.CacheEquivalent] && len(g.states) == 1
		g.unit.result.Reason = g.why
		picked = append(picked, p)
	}
	if len(picked) == 0 && episode > 0 {
		sum.add(LocalDeleteResult{Season: season, Episode: episode, Label: fmt.Sprintf("S%02dE%02d", season, episode), Reason: "no file for that episode"})
	}
	sort.SliceStable(picked, func(i, j int) bool {
		a, b := byPath[picked[i]].unit.result, byPath[picked[j]].unit.result
		return a.Season < b.Season || (a.Season == b.Season && a.Episode < b.Episode)
	})
	for i, p := range picked {
		reportFiles(ctx, i, len(picked))
		u := byPath[p].unit
		r := c.offloadUnit(ctx, u)
		if r.Done && !u.equivalent { // an equivalent's line names its release (afterEquivSwap)
			c.series.AddEvent(ctx, s.ID, "file.deleted_locally", r.Label+" "+lowerFirst(DeletedLocally))
		}
		sum.add(r)
	}
	reportFiles(ctx, len(picked), len(picked))
	return sum, nil
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return string(s[0]|0x20) + s[1:]
}

// offloadUnit runs one file through Delete (Locally), isolated: a failure or a panic stays
// with this file (it stays local) and the caller goes on to the next.
func (c *Coordinator) offloadUnit(ctx context.Context, u offloadUnit) LocalDeleteResult {
	r := u.result
	if r.Reason != "" {
		return r
	}
	var res debrid.OffloadResult
	var release string
	err := safego.Call(c.log, "debrid: Delete (Locally)", func() error {
		var err error
		if u.equivalent {
			res, release, err = c.offloadEquivalentFile(ctx, u)
		} else {
			res, err = c.offloadFile(ctx, u)
		}
		return err
	})
	if err != nil {
		r.Reason = offloadReason(err)
		c.log.Info("debrid: Delete (Locally) left a file local", "path", u.path, "err", err)
		return r
	}
	r.Done, r.Bytes, r.Release = true, res.Freed, release
	if res.Shared {
		r.Note = "No space freed yet: another copy (seeding) still uses it."
	}
	return r
}

// offloadReason is a failure in a sentence for the summary.
func offloadReason(err error) string {
	switch {
	case errors.Is(err, debrid.ErrNotExact):
		return "TorBox doesn't have this exact file cached any more"
	case errors.Is(err, debrid.ErrSharedFile):
		return "another episode or track uses the same file and can't go with it"
	case errors.Is(err, debrid.ErrNotLocal):
		return "it isn't a local file at its recorded path (it changed meanwhile)"
	case errors.Is(err, debrid.ErrNotOn):
		return debrid.ErrNotOn.Error()
	}
	return err.Error()
}

// offloadFile is one file's Delete (Locally): re-check, add, match, swap, delete.
func (c *Coordinator) offloadFile(ctx context.Context, u offloadUnit) (debrid.OffloadResult, error) {
	pick, err := c.debrid.ExactSource(ctx, u.rows[0])
	if err != nil {
		return debrid.OffloadResult{}, err
	}
	debridStep("offload-checked")
	acq, err := c.debrid.Acquire(ctx, pick.Hash)
	if err != nil {
		return debrid.OffloadResult{}, fmt.Errorf("couldn't add it to TorBox: %w", err)
	}
	keep := false
	defer func() {
		if !keep {
			c.debrid.Discard(acq)
		}
	}()
	debridStep("offload-acquired")
	for try := 0; ; try++ {
		file, ok := debrid.MatchFile(acq.Item.Files, pick.Size, pick.Name)
		if !ok {
			return debrid.OffloadResult{}, fmt.Errorf("%w: TorBox's copy lists no file of the same size", debrid.ErrNotExact)
		}
		res, err := c.debrid.Offload(ctx, debrid.OffloadRequest{
			Rows: u.rows, LibraryPath: u.path, Item: acq.Item, File: file, Reused: !acq.Added,
			RecordedSeconds: u.seconds, Checked: pick.Info,
			Remove: func(aside, orig string) error {
				dst, err := library.RemoveToBinAs(c.bin(), aside, orig)
				if err == nil && dst != "" {
					c.log.Info("moved to recycle bin", "from", orig, "to", dst)
				}
				return err
			},
		})
		if errors.Is(err, debrid.ErrItemRemoved) && try == 0 {
			// The item is being removed from the account: add the hash again.
			again, aerr := c.debrid.Acquire(ctx, pick.Hash)
			if aerr != nil {
				return debrid.OffloadResult{}, aerr
			}
			c.debrid.Discard(acq)
			acq = again
			continue
		}
		if err != nil {
			return debrid.OffloadResult{}, err
		}
		keep = true
		return res, nil
	}
}

// recordedSeconds is the duration the library recorded for a film track (0 unknown).
func (c *Coordinator) recordedSeconds(ctx context.Context, kind debrid.RowKind, id int64) int {
	table := map[debrid.RowKind]string{debrid.RowMovie: "movies", debrid.RowVersion: "movie_versions"}[kind]
	if table == "" {
		return 0
	}
	var n int
	_ = c.db.QueryRowContext(ctx, `SELECT COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.duration_sec') END, 0) FROM `+table+` WHERE id = ?`, id).Scan(&n)
	return n
}

// ---- Bring back locally ----

// BringBackMovie marks a film's tracks served from TorBox (versionIDs, 0 = the main file;
// none = all of them) to come back to local disk, and answers how many were marked. The
// caller starts the film's search.
func (c *Coordinator) BringBackMovie(ctx context.Context, movieID int64, versionIDs []int64) (int, error) {
	if c.debrid == nil || c.movies == nil {
		return 0, debrid.ErrOff
	}
	m, err := c.movies.Get(ctx, movieID)
	if err != nil {
		return 0, err
	}
	versions, err := c.movies.VersionRows(ctx, movieID)
	if err != nil {
		return 0, err
	}
	want := map[int64]bool{}
	for _, id := range versionIDs {
		want[id] = true
	}
	var rows []debrid.RowRef
	for _, v := range versions {
		vid := v.ID
		if v.IsDefault {
			vid = 0
		}
		if len(want) > 0 && !want[vid] {
			continue
		}
		kind, rid := movieRow(m, v)
		// Only a monitored track is searched for, so an unmonitored one would never come
		// back (and its mark never clear).
		if !v.Monitored && c.debrid.RowServed(ctx, kind, rid, v.FilePath) {
			label := v.Label
			if v.IsDefault || label == "" {
				label = "the main file"
			}
			return 0, fmt.Errorf("%w: turn monitoring on for %s first", ErrNotMonitored, label)
		}
		rows = append(rows, debrid.RowRef{Kind: kind, ID: rid})
	}
	n, err := c.debrid.MarkBringBack(ctx, debrid.MediaMovie, movieID, rows)
	if err == nil && n > 0 {
		c.movies.AddEvent(ctx, movieID, "bring_back", fmt.Sprintf("Bringing back locally: %d file%s (the TorBox link stays until it's downloaded)", n, plural(n)))
	}
	return n, err
}

// BringBackSeries marks a show's episodes served from TorBox (one episode, a season with
// episode 0, every season with season -1) to come back to local disk.
func (c *Coordinator) BringBackSeries(ctx context.Context, seriesID int64, season, episode int) (int, error) {
	if c.debrid == nil || c.series == nil {
		return 0, debrid.ErrOff
	}
	s, err := c.series.Get(ctx, seriesID)
	if err != nil {
		return 0, err
	}
	var rows []debrid.RowRef
	for _, sn := range s.Seasons {
		if season >= 0 && sn.SeasonNumber != season {
			continue
		}
		for _, e := range sn.Episodes {
			if episode > 0 && e.EpisodeNumber != episode {
				continue
			}
			served := e.HasFile && c.debrid.RowServed(ctx, debrid.RowEpisode, e.ID, e.FilePath)
			// Only a monitored episode of a monitored season of a show whose searching is on
			// is searched for; anything else would never come back (and its mark never clear).
			if served && (!s.Monitored || !sn.Monitored || !e.Monitored) {
				what := "the show's searching"
				switch {
				case s.Monitored && !sn.Monitored:
					what = fmt.Sprintf("monitoring for season %d", sn.SeasonNumber)
				case s.Monitored:
					what = fmt.Sprintf("monitoring for S%02dE%02d", e.SeasonNumber, e.EpisodeNumber)
				}
				return 0, fmt.Errorf("%w: turn %s on first", ErrNotMonitored, what)
			}
			rows = append(rows, debrid.RowRef{Kind: debrid.RowEpisode, ID: e.ID})
		}
	}
	n, err := c.debrid.MarkBringBack(ctx, debrid.MediaSeries, seriesID, rows)
	if err == nil && n > 0 {
		c.series.AddEvent(ctx, seriesID, "bring_back", fmt.Sprintf("Bringing back locally: %d episode%s (the TorBox links stay until they're downloaded)", n, plural(n)))
	}
	return n, err
}

// bringingBack reports whether a film track or episode row is to come back locally.
// Off (or not wired), false with nothing read.
func (c *Coordinator) bringingBack(ctx context.Context, kind debrid.RowKind, id int64) bool {
	return c.debrid != nil && c.debrid.BringingBack(ctx, kind, id)
}

// bringBackVersion reports whether film track v of movie movieID is to come back locally:
// marked (Bring back, turning off), or on a TorBox item the keeper couldn't add back.
func (c *Coordinator) bringBackVersion(ctx context.Context, movieID int64, v movies.Version) bool {
	if c.debrid == nil || !v.HasFile {
		return false
	}
	if v.IsDefault || v.ID == 0 {
		return c.bringingBack(ctx, debrid.RowMovie, movieID)
	}
	return c.bringingBack(ctx, debrid.RowVersion, v.ID)
}

// bringBackMarkedVersion reports whether film track v is marked to come back locally, so
// it never goes to TorBox again. A track that's only lost (the keeper couldn't add its item
// back) may: TorBox under the profile's policy, or a local download.
func (c *Coordinator) bringBackMarkedVersion(ctx context.Context, movieID int64, v movies.Version) bool {
	if c.debrid == nil || !v.HasFile {
		return false
	}
	if v.IsDefault || v.ID == 0 {
		return c.debrid.BringBackMarked(ctx, debrid.RowMovie, movieID)
	}
	return c.debrid.BringBackMarked(ctx, debrid.RowVersion, v.ID)
}

// bringBackMovies is the films with tracks still to bring back, for the missing sweep.
func (c *Coordinator) bringBackMovies(ctx context.Context, have []movies.Movie) []movies.Movie {
	if c.debrid == nil || c.movies == nil {
		return have
	}
	ids, err := c.debrid.BringBackTitles(ctx, debrid.MediaMovie)
	if err != nil || len(ids) == 0 {
		return have
	}
	for _, m := range have {
		delete(ids, m.ID)
	}
	keys := make([]int64, 0, len(ids))
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, id := range keys {
		if m, err := c.movies.Get(ctx, id); err == nil {
			have = append(have, m)
		}
	}
	return have
}

// withBringBack is s with the episodes to bring back read as missing, so the search plans
// releases for them. Only the search's own copy changes; nothing is written.
func (c *Coordinator) withBringBack(ctx context.Context, s series.Series) series.Series {
	if c.debrid == nil {
		return s
	}
	marked := c.debrid.BringBackEpisodes(ctx, s.ID)
	if len(marked) == 0 {
		return s
	}
	seasons := make([]series.Season, len(s.Seasons))
	for i, sn := range s.Seasons {
		eps := make([]series.Episode, len(sn.Episodes))
		copy(eps, sn.Episodes)
		for j := range eps {
			if marked[eps[j].ID] && debridpath.IsLink(eps[j].FilePath) {
				eps[j].HasFile = false
			}
		}
		sn.Episodes = eps
		seasons[i] = sn
	}
	s.Seasons = seasons
	return s
}

// seriesBringingBack reports whether a show has episodes to bring back.
func (c *Coordinator) seriesBringingBack(ctx context.Context, seriesID int64) bool {
	return c.debrid != nil && len(c.debrid.BringBackEpisodes(ctx, seriesID)) > 0
}

// seasonsBringingBack reports whether any of a release's seasons (every season for a
// complete-series release) has an episode to bring back.
func (c *Coordinator) seasonsBringingBack(ctx context.Context, s series.Series, complete bool, seasons []int) bool {
	if c.debrid == nil {
		return false
	}
	marked := c.debrid.MarkedEpisodes(ctx, s.ID)
	if len(marked) == 0 {
		return false
	}
	for _, sn := range s.Seasons {
		if !complete && !slices.Contains(seasons, sn.SeasonNumber) {
			continue
		}
		for _, e := range sn.Episodes {
			if marked[e.ID] {
				return true
			}
		}
	}
	return false
}

// episodeBringBack reports whether an episode is to come back locally and its recorded
// file is still a TorBox link: a local file of it is always welcome (the import gate).
func (c *Coordinator) episodeBringBack(ctx context.Context, seriesID int64, season, episode int, path string) bool {
	if c.debrid == nil || !c.debrid.Active(ctx) || !debridpath.IsLink(path) {
		return false
	}
	id, err := c.episodeRowID(ctx, seriesID, season, episode)
	return err == nil && c.bringingBack(ctx, debrid.RowEpisode, id)
}

// bringBackLinked reports whether film track v is being brought back and its file is
// still the TorBox link (the import gate takes any local copy over it).
func (c *Coordinator) bringBackLinked(ctx context.Context, movieID int64, v movies.Version) bool {
	return c.bringBackVersion(ctx, movieID, v) && debridpath.IsLink(v.FilePath)
}
