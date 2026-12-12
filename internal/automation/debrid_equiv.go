package automation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/outbox"
	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/series"
)

// TorBox copies of other releases ("equivalents"), docs/roadmap/DEBRID.md "As built
// (equivalents)".
//
// Finding them (DebridEquivalents, the debrid service's EquivalentFinder): one indexer
// search for a film or one season of a show (a title's Check TorBox searches the whole
// show), the releases the profile would grab (Eligible; for a show only season packs or
// bigger, as requests take them), their hashes read the way requests read them, and one
// batched cache check. Per file the best cached one is recorded, preferring one that passes
// the swap gate below.
//
// Deleting locally onto one (offloadEquivalent): an admin's Delete (Locally) on a file that
// reads equivalent. Stricter than an exact match, because the replacement is a different
// release:
//   - the profile must accept it and rank it no lower than the local file
//     (quality.SwapAcceptable: no lower resolution, nothing avoided added, the upgrade
//     comparator's "no worse");
//   - it must still be cached, and its file found in the torrent (for an episode, mapped
//     the way a season grab maps a pack's files);
//   - the link is probed before anything changes: the same content (a video stream, the
//     length within 2% or 3 minutes), a resolution no lower, and the profile's audio
//     language rules against the local file's tracks;
//   - the link gets the library name an import of that release would get, and the rows the
//     record such an import writes. The swap itself is the debrid service's (journal,
//     locks, recovery), which deletes the local file last, the normal way.

// ---- Finding them ----

// DebridEquivalents finds, for a film or one season of a show (every season for a title
// check), the files a cached release meeting the profile would serve, and the release.
func (c *Coordinator) DebridEquivalents(ctx context.Context, q debrid.EquivalentQuery) (debrid.EquivalentResult, error) {
	if c.debrid == nil {
		return debrid.EquivalentResult{}, nil
	}
	switch q.Media {
	case debrid.MediaMovie:
		rows, stats, err := c.movieEquivalents(ctx, q.ID)
		return debrid.EquivalentResult{Rows: rows, Queries: 1, Stats: stats}, err
	case debrid.MediaSeries:
		return c.seriesEquivalents(ctx, q.ID, q.Season)
	}
	return debrid.EquivalentResult{}, nil
}

// releaseQuality is "1080p WEB-DL" for a release name, and its resolution.
func releaseQuality(name string) (label, res string) {
	pr := parser.Parse(name)
	res = string(pr.Resolution)
	return strings.TrimSpace(res + " " + string(pr.Source)), res
}

// equivRelease is what's recorded for a cached release.
func equivRelease(rel indexer.Release, hash string, f debrid.File) debrid.EquivalentRelease {
	q, res := releaseQuality(rel.Title)
	return debrid.EquivalentRelease{Hash: hash, Title: rel.Title, Indexer: rel.Indexer, FileName: f.Name, FileSize: f.Size, Quality: q, Resolution: res}
}

// localFile reports whether a row's recorded file is local (not served from TorBox).
func localFile(has bool, path string) bool { return has && path != "" && !debridpath.IsLink(path) }

func (c *Coordinator) movieEquivalents(ctx context.Context, id int64) ([]debrid.EquivalentRow, debrid.EquivalentStats, error) {
	var stats debrid.EquivalentStats
	if c.movies == nil {
		return nil, stats, nil
	}
	m, err := c.movies.Get(ctx, id)
	if err != nil {
		return nil, stats, err
	}
	versions, err := c.movies.VersionRows(ctx, m.ID)
	if err != nil {
		return nil, stats, err
	}
	var have []movies.Version
	for _, v := range versions {
		if localFile(v.HasFile, v.FilePath) {
			have = append(have, v)
		}
	}
	if len(have) == 0 {
		return nil, stats, nil
	}
	keys := c.movieKeys(ctx, m)
	// One search, torrent indexers only (TorBox can't use Usenet, and a newznab quota isn't
	// spent for nothing), and none of searchMovie's original-title retry: the pace counts
	// one search per film.
	q := movieQuery(m)
	q.TorrentOnly = true
	result, err := c.search(ctx, q)
	if err != nil {
		return nil, stats, err
	}
	stats.Releases = len(result.Releases)
	byName, cands, err := c.candidatesFrom(ctx, m.ID, matchingMovieReleases(m, keys, result.Releases))
	if err != nil {
		return nil, stats, err
	}
	eligible := map[string]bool{}
	type track struct {
		v       movies.Version
		profile string
		offer   []debrid.Release
		byKey   map[string]indexer.Release
	}
	var tracks []track
	var all []string
	// One .torrent fetch budget for the film, shared by its tracks, and a hash read once.
	budget := &offerBudget{fetches: debridFetches, hashes: map[string]string{}}
	for _, v := range have {
		profile := c.effectiveProfile(ctx, v.QualityProfile, quality.MediaMovie)
		decision := c.quality.Decide(ctx, profile, tagMovie(editionFilter(nil, cands, v, versions), m))
		var rels []indexer.Release
		for _, ev := range decision.Eligible {
			rels = append(rels, byName[ev.Candidate.Name])
			eligible[ev.Candidate.Name] = true
		}
		offer, byKey := c.debridOfferBudget(ctx, rels, budget)
		for _, o := range offer {
			all = append(all, o.Hash)
		}
		tracks = append(tracks, track{v: v, profile: profile, offer: offer, byKey: byKey})
	}
	stats.Eligible = len(eligible)
	if len(all) == 0 {
		return nil, stats, nil
	}
	cached, err := c.debrid.CachedAmong(ctx, all)
	if err != nil {
		return nil, stats, err
	}
	stats.Cached = countCached(all, cached)
	matched := map[string]bool{}
	var out []debrid.EquivalentRow
	for _, t := range tracks {
		cur := c.currentMovieFile(ctx, m, t.v)
		local := localEdition(cur.Release, t.v.FilePath)
		var pick *debrid.EquivalentRelease
		for _, o := range t.offer {
			cd, ok := cached[o.Hash]
			if !ok {
				continue
			}
			rel := t.byKey[o.Key]
			f, _ := movieVideo(cachedFiles(cd))
			// Only a release Delete (Locally) would take is recorded: the same cut, and one
			// the profile ranks at least as high as the file.
			if releaseEdition(rel.Title, f.Name) != local {
				continue
			}
			if ok, _ := c.quality.SwapAcceptable(ctx, t.profile, rel.Title, gbOf(rel.SizeBytes), m.Runtime, cur); ok {
				r := equivRelease(rel, o.Hash, f)
				pick = &r
				break
			}
		}
		if pick != nil {
			kind, rid := movieRow(m, t.v)
			out = append(out, debrid.EquivalentRow{Kind: kind, ID: rid, Release: *pick})
			matched[pick.Hash] = true
		}
	}
	stats.Matched = len(matched)
	return out, stats, nil
}

// countCached is how many distinct hashes among hashes TorBox has cached.
func countCached[T any](hashes []string, cached map[string]T) int {
	seen := map[string]bool{}
	for _, h := range hashes {
		if _, ok := cached[h]; ok {
			seen[h] = true
		}
	}
	return len(seen)
}

// ErrEquivAnime is a swap onto another release for an anime show.
var ErrEquivAnime = errors.New("for anime only the same file is offered from TorBox: its episodes are numbered absolutely or by position and can't be told apart by length")

// errPackNumbering is a pack numbered unlike the show.
var errPackNumbering = errors.New("the season pack is numbered unlike the show")

// packEpisodes maps a season pack's files to the show's episodes for a swap onto another
// release, strictly: a file counts for an episode only when its own name states exactly
// that season and episode (S01E02, 1x02), read by the parser, never by order, position,
// title or alias. The whole pack is refused (errPackNumbering) when any file names an
// episode the show doesn't have, or two files name the same episode: its numbering may be
// another order's (DVD against aired). Files whose names state no episode are left out.
// Anime is refused (ErrEquivAnime).
func (c *Coordinator) packEpisodes(ctx context.Context, s series.Series, files []debrid.File) (map[[2]int]debrid.File, error) {
	return c.mapPackEpisodes(ctx, s, files, false)
}

// errAnimeAmbiguous is an anime pack the manual picker can't map for certain.
var errAnimeAmbiguous = errors.New("for anime, a pack is only used when every file names its season and episode (S01E02) and each season it holds has exactly the show's episodes")

// mapPackEpisodes is packEpisodes; manual (TorBox's manual picker, an admin's pick) maps an
// anime show's pack too, but only when it maps unambiguously: every video file states its
// season and episode (none numbered absolutely or not at all), and each season the pack
// holds has exactly as many files as the show has episodes of that season (aired, or with
// a file). Anything else is refused (errAnimeAmbiguous): another order's seasons would map
// to episodes the show has, and anime episodes can't be told apart by length.
func (c *Coordinator) mapPackEpisodes(ctx context.Context, s series.Series, files []debrid.File, manual bool) (map[[2]int]debrid.File, error) {
	anime := s.IsAnime()
	if anime && !manual {
		return nil, ErrEquivAnime
	}
	out := map[[2]int]debrid.File{}
	for _, f := range files {
		if !library.ListedEpisodeVideo(f.Name, f.Size) {
			continue
		}
		pr := parser.Parse(filepath.Base(filepath.FromSlash(f.Name)))
		if !pr.SeasonExplicit || len(pr.Episodes) == 0 || len(pr.AbsoluteEpisodes) > 0 {
			if anime {
				return nil, fmt.Errorf("%w (%s doesn't)", errAnimeAmbiguous, filepath.Base(filepath.FromSlash(f.Name)))
			}
			continue
		}
		for _, ep := range pr.Episodes {
			if !c.series.EpisodeExists(ctx, s.ID, pr.Season, ep) {
				return nil, fmt.Errorf("%w: it has S%02dE%02d, which the show doesn't", errPackNumbering, pr.Season, ep)
			}
			k := [2]int{pr.Season, ep}
			if _, dup := out[k]; dup {
				return nil, fmt.Errorf("%w: two of its files are S%02dE%02d", errPackNumbering, pr.Season, ep)
			}
			out[k] = f
		}
	}
	if anime {
		per := map[int]int{}
		for k := range out {
			per[k[0]]++
		}
		for sn, n := range per {
			if want := countedEpisodes(s, sn); n != want {
				return nil, fmt.Errorf("%w (it has %d files for season %d, the show %d episodes)", errAnimeAmbiguous, n, sn, want)
			}
		}
	}
	return out, nil
}

// countedEpisodes is how many of season sn's episodes have aired or have a file.
func countedEpisodes(s series.Series, sn int) int {
	n := 0
	for _, season := range s.Seasons {
		if season.SeasonNumber != sn {
			continue
		}
		for _, e := range season.Episodes {
			if episodeCounted(e) {
				n++
			}
		}
	}
	return n
}

// episodeCounted reports an episode that has a file or has aired (by its air date).
func episodeCounted(e series.Episode) bool {
	if e.HasFile {
		return true
	}
	d, err := time.Parse("2006-01-02", strings.TrimSpace(e.AirDate))
	return err == nil && !d.After(time.Now())
}

// episodeSource is the release an episode linked from a pack file is recorded under, as a
// season grab records it: the file's own name, or the pack's when the file's states no
// resolution and the pack's does.
func episodeSource(fileName, releaseName string) string {
	base := filepath.Base(filepath.FromSlash(fileName))
	if base == "" || base == "." || (parser.Parse(base).StatedResolution() == "" && parser.Parse(releaseName).StatedResolution() != "") {
		return releaseName
	}
	return base
}

// coversSeason reports whether a season-level release holds season n.
func coversSeason(pr parser.Release, n int) bool {
	if pr.Complete {
		return true
	}
	for _, sn := range pr.Seasons {
		if sn == n {
			return true
		}
	}
	return false
}

// equivAnswerReserve is the time a show's search for other releases leaves, under a
// deadline, for checking what it found with TorBox and answering.
const equivAnswerReserve = 20 * time.Second

func (c *Coordinator) seriesEquivalents(ctx context.Context, id int64, season int) (res debrid.EquivalentResult, err error) {
	if c.series == nil {
		return res, nil
	}
	s, err := c.series.Get(ctx, id)
	if err != nil {
		return res, err
	}
	seasons := map[int][]series.Episode{}
	for _, sn := range s.Seasons {
		if sn.SeasonNumber <= 0 || (season >= 0 && sn.SeasonNumber != season) {
			continue
		}
		for _, e := range sn.Episodes {
			if localFile(e.HasFile, e.FilePath) {
				seasons[sn.SeasonNumber] = append(seasons[sn.SeasonNumber], e)
			}
		}
	}
	if len(seasons) == 0 {
		return res, nil
	}
	if s.IsAnime() {
		// Anime episodes are numbered absolutely or by position, often only seconds apart
		// in length: nothing proves a pack file is the same episode. Only same-file swaps
		// are offered; nothing is searched, and what was recorded before goes.
		for n := range seasons {
			res.Seasons = append(res.Seasons, n)
		}
		return res, nil
	}
	title := indexerQuery(s.Title)
	// One tvsearch per season (the library search does one season at a time), torrent
	// indexers only.
	want := map[int]bool{}
	for n := range seasons {
		want[n] = true
	}
	var releases []indexer.Release
	seen := map[string]bool{}
	var lastErr error
	// The same counts per season searched, for the Debrid card's recent searches.
	res.SeasonStats = map[int]debrid.EquivalentStats{}
	seasonStat := func(n int, f func(*debrid.EquivalentStats)) {
		st := res.SeasonStats[n]
		f(&st)
		res.SeasonStats[n] = st
	}
	// A title's Check TorBox answers in one request: stop starting season searches early
	// enough to check what they found with TorBox and answer. The seasons left go to the
	// library search.
	sctx := ctx
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		sctx, cancel = context.WithDeadline(ctx, dl.Add(-equivAnswerReserve))
		defer cancel()
	}
	for _, n := range sortedSeasons(want) {
		if res.Queries >= maxSeasonQueries || sctx.Err() != nil {
			break // the rest aren't searched: neither stamped nor cleared
		}
		res.Queries++
		q := seriesQuery(s, title, 100)
		q.Season, q.TorrentOnly = n, true
		sr, err := c.search(sctx, q)
		if err != nil && sctx.Err() != nil && ctx.Err() == nil {
			break // cut off by the time limit, not failed: left for the library search
		}
		if err != nil {
			lastErr = err
			res.Failed = append(res.Failed, n)
			continue
		}
		res.Seasons = append(res.Seasons, n)
		seasonStat(n, func(st *debrid.EquivalentStats) { st.Releases = len(sr.Releases) })
		for _, r := range sr.Releases {
			if !seen[r.Title] {
				seen[r.Title] = true
				releases = append(releases, r)
			}
		}
	}
	if len(res.Seasons) == 0 && lastErr != nil {
		return res, lastErr
	}
	res.Stats.Releases = len(releases)
	blocked, err := c.blockedSetSeries(ctx, s.ID)
	if err != nil {
		return res, err
	}
	fit := c.seriesFit(ctx)
	rts := newRuntimeIndex(s)
	type usableRel struct {
		rel indexer.Release
		pr  parser.Release
	}
	var usable []usableRel
	for _, rel := range c.networks(ctx).usable(ctx, releases) {
		pr := parser.Parse(rel.Title)
		if blocked[normTitle(rel.Title)] || !searchTitleMatches(fit, rel.Title, s) || !seasonLevel(pr) {
			continue
		}
		usable = append(usable, usableRel{rel, pr})
	}
	profile := c.effectiveProfile(ctx, s.QualityProfile, quality.MediaSeries)
	// Per season searched: the packs holding it that the profile would take, best first, and
	// their hashes, with a .torrent fetch budget of its own (debridFetches a season, not a
	// show). A hash read for one season isn't read again for another (a complete-series
	// pack). Fetches stop at the search's time limit, like the searches, so the answer still
	// leaves time for TorBox's check.
	seasonOffer := map[int][]debrid.Release{}
	byKey := map[string]indexer.Release{}
	hashesRead := map[string]string{}
	eligible := map[string]bool{}
	var hashes []string
	offered := map[string]bool{}
	for _, n := range res.Seasons {
		byName := map[string]indexer.Release{}
		var cands []quality.Candidate
		for _, u := range usable {
			if coversSeason(u.pr, n) {
				byName[u.rel.Title] = u.rel
				cands = append(cands, c.newSeriesCandidate(ctx, s, rts, u.rel))
			}
		}
		if len(cands) == 0 {
			continue
		}
		decision := c.quality.Decide(ctx, profile, cands)
		var rels []indexer.Release
		for _, ev := range decision.Eligible {
			rels = append(rels, byName[ev.Candidate.Name])
			eligible[ev.Candidate.Name] = true
		}
		seasonStat(n, func(st *debrid.EquivalentStats) { st.Eligible = len(decision.Eligible) })
		offer, keys := c.debridOfferBudget(sctx, rels, &offerBudget{fetches: debridFetches, hashes: hashesRead})
		seasonOffer[n] = offer
		for _, o := range offer {
			byKey[o.Key] = keys[o.Key]
			if !offered[o.Hash] {
				offered[o.Hash] = true
				hashes = append(hashes, o.Hash)
			}
		}
	}
	res.Stats.Eligible = len(eligible)
	if len(hashes) == 0 {
		return res, nil
	}
	cached, err := c.debrid.CachedAmong(ctx, hashes)
	if err != nil {
		return res, err
	}
	res.Stats.Cached = countCached(hashes, cached)
	for n, offer := range seasonOffer {
		hs := make([]string, 0, len(offer))
		for _, o := range offer {
			hs = append(hs, o.Hash)
		}
		seasonStat(n, func(st *debrid.EquivalentStats) { st.Cached = countCached(hs, cached) })
	}
	// Each cached pack, with its files mapped to episodes when TorBox listed them.
	type pack struct {
		rel   indexer.Release
		hash  string
		pr    parser.Release
		files map[[2]int]debrid.File // nil: TorBox listed no files
	}
	packOf := map[string]*pack{} // by hash; nil: not offered (numbered unlike the show)
	packFor := func(o debrid.Release) *pack {
		if p, ok := packOf[o.Hash]; ok {
			return p
		}
		var p *pack
		if cd, ok := cached[o.Hash]; ok {
			p = &pack{rel: byKey[o.Key], hash: o.Hash, pr: parser.Parse(byKey[o.Key].Title)}
			if len(cd.Files) > 0 {
				files, err := c.packEpisodes(ctx, s, cachedFiles(cd))
				if err != nil {
					p = nil // numbered unlike the show: never offered
				} else {
					p.files = files
				}
			}
		}
		packOf[o.Hash] = p
		return p
	}
	matched := map[string]bool{}
	for _, n := range res.Seasons {
		seasonMatched := map[string]bool{}
		for _, e := range seasons[n] {
			cur := c.currentEpisodeFileOrName(ctx, s, e)
			var pick *debrid.EquivalentRelease
			for _, o := range seasonOffer[n] {
				p := packFor(o)
				if p == nil {
					continue
				}
				var f debrid.File
				if p.files != nil {
					got, ok := p.files[[2]int{e.SeasonNumber, e.EpisodeNumber}]
					if !ok {
						continue // the pack doesn't hold this episode
					}
					f = got
				}
				src := p.rel.Title
				if f.Name != "" {
					src = episodeSource(f.Name, p.rel.Title)
				}
				if releaseEdition(p.rel.Title, f.Name) != localEdition(cur.Release, e.FilePath) {
					continue
				}
				if ok, _ := c.quality.SwapAcceptable(ctx, profile, src, gbOf(f.Size), e.Runtime, cur); ok {
					r := equivRelease(p.rel, p.hash, f)
					pick = &r
					break
				}
			}
			if pick != nil {
				res.Rows = append(res.Rows, debrid.EquivalentRow{Kind: debrid.RowEpisode, ID: e.ID, Season: n, Release: *pick})
				matched[pick.Hash] = true
				seasonMatched[pick.Hash] = true
			}
		}
		seasonStat(n, func(st *debrid.EquivalentStats) { st.Matched = len(seasonMatched) })
	}
	res.Stats.Matched = len(matched)
	return res, nil
}

// currentEpisodeFileOrName is the episode's file as the upgrade decisions judge it, read by
// its file name when no release is recorded (a file Sonarr imported, a scan adopted): the
// name is the only thing that says what it is, and the swap gate never runs on a guess (an
// unknown resolution refuses).
func (c *Coordinator) currentEpisodeFileOrName(ctx context.Context, s series.Series, e series.Episode) quality.CurrentFile {
	cur := c.currentEpisodeFile(ctx, s, e)
	if strings.TrimSpace(cur.Release) == "" && e.FilePath != "" {
		cur.Release = filepath.Base(e.FilePath)
	}
	return cur
}

// ---- Delete (Locally) onto one ----

// Reasons an equivalent's Delete (Locally) stops, each leaving the local file as it was.
var (
	ErrEquivWorse    = errors.New("TorBox's other release isn't as good as the local file under the quality profile")
	ErrEquivGone     = errors.New("TorBox doesn't have that other release cached any more")
	ErrEquivNoFile   = errors.New("TorBox's other release doesn't hold this file")
	ErrEquivNoRecord = errors.New("no other release is recorded for this file; check TorBox again")
	ErrEquivCut      = errors.New("TorBox's other release is a different cut")
	ErrEquivNoBin    = errors.New("the recycle bin is off: a file is only replaced by a different release while the bin can give it back (turn the recycle bin on in Settings → Media management)")
)

// binOff reports whether the recycle bin is off for path (a delete there is for good).
func (c *Coordinator) binOff(path string) bool {
	b := c.bin()
	if b == nil {
		return true
	}
	_, err := b.For(path)
	return errors.Is(err, library.ErrRecycleDisabled)
}

// localEdition is the cut the local file's record or name says.
func localEdition(recorded, path string) string { return releaseEdition(recorded, path) }

func editionWords(local, other string) string {
	name := func(e string) string {
		if e == "" {
			return "the standard cut"
		}
		return "the " + e + " cut"
	}
	return name(other) + " on TorBox, " + name(local) + " here"
}

// equivTitle is what the swap needs to know about the film track or episode.
type equivTitle struct {
	profile  string
	origLang string
	current  quality.CurrentFile
	runtime  int // the title's length in minutes (0 unknown)
	// film
	movie   *movies.Movie
	version movies.Version
	// show
	show *series.Series
	refs []series.EpisodeRef // every episode recorded at the path (a double episode)
}

// offloadEquivalentFile is one file's Delete (Locally) onto the other release recorded for
// it. Any failure leaves the local file where and as it was.
func (c *Coordinator) offloadEquivalentFile(ctx context.Context, u offloadUnit) (debrid.OffloadResult, string, error) {
	rec, err := c.debrid.EquivalentFor(ctx, u.rows[0])
	if err != nil {
		return debrid.OffloadResult{}, "", fmt.Errorf("%w: %v", ErrEquivNoRecord, err)
	}
	for _, r := range u.rows[1:] {
		other, err := c.debrid.EquivalentFor(ctx, r)
		if err != nil || other.Hash != rec.Hash || other.FileName != rec.FileName {
			return debrid.OffloadResult{}, "", fmt.Errorf("%w (its episodes found different releases)", debrid.ErrSharedFile)
		}
	}
	if rec.LocalPath != u.path {
		return debrid.OffloadResult{}, "", ErrEquivNoRecord
	}
	checked, err := os.Lstat(u.path)
	if err != nil || !checked.Mode().IsRegular() || checked.Size() != rec.LocalSize {
		return debrid.OffloadResult{}, "", debrid.ErrNotLocal
	}
	t, err := c.equivTitleOf(ctx, u)
	if err != nil {
		return debrid.OffloadResult{}, "", err
	}
	// The name-level gate first: nothing is added to TorBox for a release that can't go.
	gateName := rec.Title
	if t.show != nil && rec.FileName != "" {
		gateName = episodeSource(rec.FileName, rec.Title)
	}
	if ok, why := c.quality.SwapAcceptable(ctx, t.profile, gateName, gbOf(rec.FileSize), t.runtime, t.current); !ok {
		return debrid.OffloadResult{}, "", fmt.Errorf("%w: %s", ErrEquivWorse, why)
	}
	if le, re := localEdition(t.current.Release, u.path), releaseEdition(rec.Title, rec.FileName); le != re {
		return debrid.OffloadResult{}, "", fmt.Errorf("%w: %s", ErrEquivCut, editionWords(le, re))
	}
	// Another release replaces the file: only while the recycle bin can take it back.
	if c.binOff(u.path) {
		return debrid.OffloadResult{}, "", ErrEquivNoBin
	}
	cached, err := c.debrid.CachedAmong(ctx, []string{rec.Hash})
	if err != nil {
		return debrid.OffloadResult{}, "", fmt.Errorf("TorBox cache check: %w", err)
	}
	if _, ok := cached[rec.Hash]; !ok {
		return debrid.OffloadResult{}, "", ErrEquivGone
	}
	debridStep("equiv-checked")
	acq, err := c.debrid.Acquire(ctx, rec.Hash)
	if err != nil {
		return debrid.OffloadResult{}, "", fmt.Errorf("couldn't add it to TorBox: %w", err)
	}
	keep := false
	defer func() {
		if !keep {
			c.debrid.Discard(acq)
		}
	}()
	debridStep("equiv-acquired")
	for try := 0; ; try++ {
		file, newPath, source, err := c.equivTarget(ctx, t, rec, acq.Item.Files)
		if err != nil {
			return debrid.OffloadResult{}, "", err
		}
		res, err := c.debrid.Offload(ctx, debrid.OffloadRequest{
			Rows: u.rows, LibraryPath: u.path, Item: acq.Item, File: file, Reused: !acq.Added, Checked: checked,
			Remove: func(aside, orig string) error {
				dst, err := library.RemoveToBinAs(c.bin(), aside, orig)
				if err == nil && dst != "" {
					c.log.Info("moved to recycle bin", "from", orig, "to", dst)
				}
				return err
			},
			Equivalent: &debrid.EquivalentSwap{NewPath: newPath, Check: func(ctx context.Context, local, link string) ([]debrid.RowValues, error) {
				return c.equivCheck(ctx, t, u, rec, file, source, newPath, local, link)
			}},
		})
		if errors.Is(err, debrid.ErrItemRemoved) && try == 0 {
			again, aerr := c.debrid.Acquire(ctx, rec.Hash)
			if aerr != nil {
				return debrid.OffloadResult{}, "", aerr
			}
			c.debrid.Discard(acq)
			acq = again
			continue
		}
		if err != nil {
			return debrid.OffloadResult{}, "", err
		}
		keep = true
		c.afterEquivSwap(ctx, t, u, rec, acq.Item, file, newPath)
		return res, rec.Title, nil
	}
}

// equivTitleOf reads the film track or episodes behind a unit.
func (c *Coordinator) equivTitleOf(ctx context.Context, u offloadUnit) (equivTitle, error) {
	return c.equivTitleOfFor(ctx, u, false)
}

// equivTitleOfFor is equivTitleOf; manual (TorBox's manual picker) doesn't refuse an anime
// show here: its pack is mapped strictly, or refused, by mapPackEpisodes.
func (c *Coordinator) equivTitleOfFor(ctx context.Context, u offloadUnit, manual bool) (equivTitle, error) {
	var t equivTitle
	switch u.rows[0].Kind {
	case debrid.RowMovie, debrid.RowVersion:
		if c.movies == nil {
			return t, debrid.ErrNotLocal
		}
		m, err := c.movies.Get(ctx, u.movieID)
		if err != nil {
			return t, err
		}
		versions, err := c.movies.VersionRows(ctx, m.ID)
		if err != nil {
			return t, err
		}
		for _, v := range versions {
			if k, id := movieRow(m, v); k == u.rows[0].Kind && id == u.rows[0].ID {
				t.movie, t.version = &m, v
			}
		}
		if t.movie == nil || t.version.FilePath != u.path {
			return t, debrid.ErrNotLocal
		}
		t.profile = c.effectiveProfile(ctx, t.version.QualityProfile, quality.MediaMovie)
		t.origLang = movieOrigLanguage(m)
		t.current = c.currentMovieFile(ctx, m, t.version)
		t.runtime = m.Runtime
	case debrid.RowEpisode:
		if c.series == nil {
			return t, debrid.ErrNotLocal
		}
		s, err := c.series.Get(ctx, u.seriesID)
		if err != nil {
			return t, err
		}
		if s.IsAnime() && !manual {
			return t, ErrEquivAnime
		}
		t.show = &s
		var first *series.Episode
		for _, sn := range s.Seasons {
			for i := range sn.Episodes {
				e := sn.Episodes[i]
				if e.HasFile && e.FilePath == u.path {
					t.refs = append(t.refs, series.EpisodeRef{Season: e.SeasonNumber, Episode: e.EpisodeNumber})
					if first == nil {
						first = &e
					}
				}
			}
		}
		if first == nil {
			return t, debrid.ErrNotLocal
		}
		t.profile = c.effectiveProfile(ctx, s.QualityProfile, quality.MediaSeries)
		t.origLang = seriesOrigLanguage(s)
		t.current = c.currentEpisodeFileOrName(ctx, s, *first)
		t.runtime = first.Runtime
	default:
		return t, debrid.ErrBadLink
	}
	return t, nil
}

// equivTarget finds the file in the added torrent and the library path an import of it
// would use. For a film: the recorded file (else the torrent's film). For episodes: every
// episode at the path must map to one and the same file of the pack.
func (c *Coordinator) equivTarget(ctx context.Context, t equivTitle, rec debrid.EquivalentRecord, files []debrid.File) (file debrid.File, newPath, source string, err error) {
	return c.equivTargetFor(ctx, t, rec, files, false)
}

// equivTargetFor is equivTarget; manual maps a pack as the manual picker does
// (mapPackEpisodes).
func (c *Coordinator) equivTargetFor(ctx context.Context, t equivTitle, rec debrid.EquivalentRecord, files []debrid.File, manual bool) (file debrid.File, newPath, source string, err error) {
	if t.movie != nil {
		f, ok := debrid.File{}, false
		if rec.FileName != "" {
			f, ok = sameFile(files, debrid.File{Name: rec.FileName, Size: rec.FileSize})
		}
		if !ok {
			f, ok = movieVideo(files)
		}
		if !ok {
			return file, "", "", fmt.Errorf("%w: no video in the torrent", ErrEquivNoFile)
		}
		_, target, err := c.movies.ImportTarget(ctx, t.movie.ID, t.version.ID, f.Name)
		if err != nil {
			return file, "", "", err
		}
		return f, target, rec.Title, nil
	}
	s := *t.show
	mapped, err := c.mapPackEpisodes(ctx, s, files, manual)
	if err != nil {
		return file, "", "", fmt.Errorf("%w: %v", ErrEquivNoFile, err)
	}
	var f debrid.File
	for i, r := range t.refs {
		got, ok := mapped[[2]int{r.Season, r.Episode}]
		if !ok {
			return file, "", "", fmt.Errorf("%w: the season pack has no file for S%02dE%02d", ErrEquivNoFile, r.Season, r.Episode)
		}
		if i > 0 && got.ID != f.ID {
			return file, "", "", fmt.Errorf("%w: the pack splits S%02dE%02d's file", ErrEquivNoFile, r.Season, r.Episode)
		}
		f = got
	}
	// Episodes the pack file holds must all be the ones recorded at this path, or the swap
	// would leave a sibling on a file it doesn't record.
	for k, g := range mapped {
		if g.ID != f.ID {
			continue
		}
		in := false
		for _, r := range t.refs {
			in = in || (r.Season == k[0] && r.Episode == k[1])
		}
		if !in {
			return file, "", "", fmt.Errorf("%w (the pack's file also holds S%02dE%02d)", debrid.ErrSharedFile, k[0], k[1])
		}
	}
	source = episodeSource(f.Name, rec.Title)
	imp, folder, err := c.seriesImportPlacement(ctx, s)
	if err != nil {
		return file, "", "", err
	}
	first := t.refs[0]
	rel := inheritQuality(parser.Parse(filepath.Base(filepath.FromSlash(f.Name))), parser.Parse(rec.Title))
	target, err := imp.EpisodeImportTarget(folder, s.Title, s.Year, first.Season, first.Episode, rel, filepath.Ext(f.Name))
	if err != nil {
		return file, "", "", err
	}
	return f, target, source, nil
}

// equivCheck probes the local file and TorBox's copy (the link at a temp name) and answers
// each row's new record: what an import of the release writes.
func (c *Coordinator) equivCheck(ctx context.Context, t equivTitle, u offloadUnit, rec debrid.EquivalentRecord, file debrid.File, source, newPath, local, link string) ([]debrid.RowValues, error) {
	a, err := c.debrid.ProbeLayout(ctx, local)
	if err != nil {
		return nil, fmt.Errorf("%w: the local file can't be read (%v)", debrid.ErrProbe, err)
	}
	b, err := c.debrid.ProbeLayout(ctx, link)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", debrid.ErrProbe, err)
	}
	if !a.HasVideo() {
		return nil, fmt.Errorf("%w: the local file has no video stream", debrid.ErrProbe)
	}
	if err := debrid.SameContent(a, b, t.show != nil); err != nil {
		return nil, err
	}
	// The profile again, now that the length is known: the bitrate window and ceiling, as a
	// grab of this release would be judged.
	gateName := rec.Title
	if t.show != nil {
		gateName = source
	}
	if ok, why := c.quality.SwapAcceptable(ctx, t.profile, gateName, gbOf(file.Size), int(b.Seconds/60), t.current); !ok {
		return nil, fmt.Errorf("%w: %s", ErrEquivWorse, why)
	}
	if why := c.quality.SwapAudioFits(ctx, t.profile, t.origLang, a.AudioLangs, b.AudioLangs); why != "" {
		return nil, fmt.Errorf("%w: %s", ErrEquivWorse, why)
	}
	return c.equivRecordCols(t, u, file, source, newPath, link), nil
}

// equivRecordCols is each row's new record after a swap onto another release: what an
// import of it writes.
func (c *Coordinator) equivRecordCols(t equivTitle, u offloadUnit, file debrid.File, source, newPath, link string) []debrid.RowValues {
	var out []debrid.RowValues
	for _, r := range u.rows {
		cols := map[string]any{
			"source_release": source, "converted_from_release": "", "converted_from_size": int64(0), "upgrade_hold": int64(0),
		}
		switch r.Kind {
		case debrid.RowMovie, debrid.RowVersion:
			media := ""
			if c.movies != nil {
				media, _ = c.movies.MediaJSONFor(link, newPath)
			}
			cols["media_json"] = media
			if r.Kind == debrid.RowMovie {
				cols["file_missing_since"] = nil
			} else {
				cols["size_bytes"] = file.Size
			}
		case debrid.RowEpisode:
			cols["size_bytes"] = file.Size
		}
		out = append(out, debrid.RowValues{Row: r, Cols: cols})
	}
	return out
}

// afterEquivSwap is the bookkeeping of a finished swap, as an import of the release does
// it: the imports row (so the exact check finds the torrent), the history line, and the
// outbox row that tells Plex and Jellyfin (and Subtitles) about the file.
func (c *Coordinator) afterEquivSwap(ctx context.Context, t equivTitle, u offloadUnit, rec debrid.EquivalentRecord, it debrid.Item, f debrid.File, newPath string) {
	c.afterSwapRecord(ctx, t, u, rec, it, f, newPath, fmt.Sprintf("%s, release %s)", strings.TrimSuffix(DeletedLocally, ")"), rec.Title))
}

// afterSwapRecord is afterEquivSwap with its history line.
func (c *Coordinator) afterSwapRecord(ctx context.Context, t equivTitle, u offloadUnit, rec debrid.EquivalentRecord, it debrid.Item, f debrid.File, newPath, line string) {
	tail := ""
	if newPath != u.path && len(library.PairedSidecars(u.path)) > 0 {
		// Subtitles are never moved or deleted here; with the new name they no longer pair.
		// The import's follow-up asks the subtitle providers for the new file (when Subtitles
		// is on).
		tail = " · its subtitles stay under the old name and no longer pair with the new file"
	}
	if t.movie != nil {
		vid := t.version.ID
		if t.version.IsDefault {
			vid = 0
		}
		c.recordDebridImport(ctx, library.ImportRecord{Hash: rec.Hash, TargetPath: newPath, Title: t.movie.Title, Year: t.movie.Year,
			SizeBytes: f.Size, ReleaseName: rec.Title, MovieID: t.movie.ID, VersionID: vid}, it, f)
		c.movies.AddEvent(ctx, t.movie.ID, "deleted_locally", line+": "+filepath.Base(u.path)+tail)
		c.enqueue(ctx, outbox.TopicMovieImported, outbox.MovieImported{MovieID: t.movie.ID, VersionID: vid, Path: newPath, Upgrade: true}, "")
		return
	}
	c.recordDebridImport(ctx, library.ImportRecord{Hash: rec.Hash, TargetPath: newPath, Title: t.show.Title, Year: t.show.Year,
		SizeBytes: f.Size, ReleaseName: rec.Title}, it, f)
	c.series.AddEvent(ctx, t.show.ID, "file.deleted_locally", u.result.Label+" "+lowerFirst(line)+tail)
	c.seriesImported(ctx, t.show.ID, t.refs)
}
