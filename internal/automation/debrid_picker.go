package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/download"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/langs"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/safego"
	"github.com/tristenlammi/arrmada/internal/series"
)

// TorBox's manual picker, docs/roadmap/DEBRID.md "As built (manual picker)": the TorBox
// section of Choose release, for an admin, while TorBox is On (Paused: read only).
//
// Listing (PickerList): the releases of the very search the admin is looking at (by their
// tokens) that TorBox has cached right now, with one batched cache check. Hashes are read
// as a grab reads them (the magnet, the indexer's infohash, else the .torrent within the
// usual fetch budget); a release whose hash wasn't read can be checked on its own (one
// fetch). Each cached release is described by its plan (PickPlanFor): what it fills, what
// it replaces and what stays, mapped by SxxEyy (packEpisodes, strictly) from TorBox's file
// list, and compared with the local files under the profile.
//
// Picking (PickFromTorBox), one job per title:
//   - a film track or episode with no file is linked from TorBox the way a TorBox-first
//     grab links it (importDebridMovie, importDebridSeason), marked From TorBox;
//   - one already served from another TorBox release is switched to this one the way a
//     TorBox-first upgrade replaces a link, without the profile's say (the admin chose);
//     no local file is involved, and if it can't be linked it stays on the copy it had;
//   - one with a local file goes through Delete (Locally) onto that release: the
//     equivalent swap (debrid.Offload with a Manual EquivalentSwap: the locks, the journal
//     and its recovery, the local file to the recycle bin last), with the picker's gates:
//     the strict SxxEyy mapping, TorBox's copy readable through the mount and by ffprobe,
//     its running time within debrid.ManualRuntimeTolerance of the local file's, the
//     recycle bin on, and for anime an unambiguous pack. The profile's "not worse" rule
//     isn't one (the admin chose); a different cut or audio languages lost are warnings.
//
// Only the rows the admin confirmed are touched. Nothing here runs on its own, and the
// automatic paths (the library search, TorBox-first grabs, Delete (Locally)) are unchanged.

// Errors the picker answers with.
var (
	ErrPickerScope    = errors.New("the TorBox section is for a film, a season or a whole show")
	ErrPickerNoHash   = errors.New("the release's info hash can't be read (no magnet, and its .torrent couldn't be fetched)")
	ErrPickerGone     = errors.New("TorBox doesn't have this release cached any more")
	ErrPickerOver     = errors.New("the release is bigger than your TorBox plan takes in one download")
	ErrPickerAccount  = errors.New("TorBox can't take new downloads right now (the account isn't paid, or it's cooling down)")
	ErrPickerNothing  = errors.New("nothing to do with this release: it holds no film or episode here that it could fill or replace")
	ErrPickerManyRefs = errors.New("too many releases to check at once")
)

// pickBinOffReason is why no local file is replaced while the recycle bin is off.
const pickBinOffReason = "the recycle bin is off: a local file is only replaced by a TorBox release while the bin can give it back (turn it on in Settings → Media management)"

// pickerMaxReleases bounds the releases one listing asks TorBox about.
const pickerMaxReleases = 100

// PickerFetches is the .torrent fetches one listing may make to read hashes: the same
// budget a grab's pick has.
const PickerFetches = debridFetches

// PickerScope is the Choose release the TorBox section belongs to: a film's track, a show's
// season, or a whole show.
type PickerScope struct {
	Media     string `json:"media"`
	ID        int64  `json:"id"`
	VersionID int64  `json:"version_id,omitempty"` // a film's track; 0 the main file
	Season    int    `json:"season"`               // a show's season; -1 the whole show
}

// PickerScopeOf is the scope a search result's token was issued for. A single episode's
// search has none (the TorBox section is for seasons and whole shows), nor does Specials.
func PickerScopeOf(ref ReleaseRef) (PickerScope, error) {
	switch ref.MediaKind {
	case ReleaseKindMovie:
		return PickerScope{Media: debrid.MediaMovie, ID: ref.MediaID, VersionID: ref.VersionID}, nil
	case ReleaseKindSeries:
		if ref.Episode > 0 || ref.Season == 0 {
			return PickerScope{}, ErrPickerScope
		}
		season := ref.Season
		if season < 0 {
			season = -1
		}
		return PickerScope{Media: debrid.MediaSeries, ID: ref.MediaID, Season: season}, nil
	}
	return PickerScope{}, ErrPickerScope
}

// pickScopeOf is the scope one release is picked in: its search's scope, except that a
// single-season pack found by a whole-show search is picked as that season.
func pickScopeOf(ref ReleaseRef) (PickerScope, error) {
	sc, err := PickerScopeOf(ref)
	if err != nil || sc.Media != debrid.MediaSeries || sc.Season > 0 {
		return sc, err
	}
	if pr := parser.Parse(ref.Title); seasonLevel(pr) && !pr.Complete && len(pr.Seasons) == 1 && pr.Seasons[0] > 0 {
		sc.Season = pr.Seasons[0]
	}
	return sc, nil
}

// PickerRelease is one release of the search, as its token stands for it.
type PickerRelease struct {
	Token string
	Ref   ReleaseRef
}

// PickerList is the TorBox section.
type PickerList struct {
	Rows []PickerRow `json:"rows"`
	// Unchecked are torrent releases whose hash wasn't read within the fetch budget: each
	// can be checked on its own.
	Unchecked []PickerUnchecked `json:"unchecked,omitempty"`
	Checked   int               `json:"checked"` // releases TorBox was asked about
	ReadOnly  bool              `json:"read_only,omitempty"`
	KeepLocal bool              `json:"keep_local,omitempty"`
	BinOff    bool              `json:"bin_off,omitempty"`
	Anime     bool              `json:"anime,omitempty"`
}

// MarshalJSON sends the lists as [] rather than null: a listing with nothing cached has
// no rows, and the picker counts them.
func (l PickerList) MarshalJSON() ([]byte, error) {
	type plain PickerList
	if l.Rows == nil {
		l.Rows = []PickerRow{}
	}
	if l.Unchecked == nil {
		l.Unchecked = []PickerUnchecked{}
	}
	return json.Marshal(plain(l))
}

// MarshalJSON sends the plan's lists as [] rather than null (a plan that fills nothing,
// swaps nothing or leaves nothing alone).
func (p PickPlan) MarshalJSON() ([]byte, error) {
	type plain PickPlan
	if p.Fill == nil {
		p.Fill = []PickFill{}
	}
	if p.Swap == nil {
		p.Swap = []PickSwap{}
	}
	if p.Switch == nil {
		p.Switch = []PickSwitch{}
	}
	if p.Stay == nil {
		p.Stay = []PickStay{}
	}
	return json.Marshal(plain(p))
}

// PickerUnchecked is a release whose hash wasn't read.
type PickerUnchecked struct {
	Token string `json:"token"`
	Title string `json:"title"`
}

// PickerCoverage is how many of the title's episodes a pack's files map to.
type PickerCoverage struct {
	Covered int    `json:"covered"`
	Total   int    `json:"total"`
	Label   string `json:"label"` // "23/23 episodes", "S01–S15: 327/327"
}

// PickerRow is one cached release, summed up from its plan.
type PickerRow struct {
	Token     string `json:"token"`
	Title     string `json:"title"`
	Quality   string `json:"quality"`
	SizeBytes int64  `json:"size_bytes"`
	Pack      string `json:"pack"` // film | season | seasons | complete
	PackLabel string `json:"pack_label"`
	// Coverage is nil when TorBox listed no files (coverage unknown until it's added).
	Coverage *PickerCoverage `json:"coverage,omitempty"`
	Fill     int             `json:"fill"`    // films or episodes with no file it would fill
	Replace  int             `json:"replace"` // local files it would replace
	Switch   int             `json:"switch"`  // files served from another TorBox release it would take over
	Stays    int             `json:"stays"`   // files in scope that stay as they are
	// Compare is how its files compare with the ones they'd replace or take over from: better, same,
	// lower, mixed (some lower), unknown; "" when it replaces nothing.
	Compare  string   `json:"compare,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Amber    bool     `json:"amber,omitempty"` // lower quality, or something lost: allowed, but said
	Usable   bool     `json:"usable"`
	Why      string   `json:"why,omitempty"` // why it can't be used
}

// PickPlan is exactly what picking a release would do, for the confirm dialog.
type PickPlan struct {
	Release   string          `json:"release"`
	Quality   string          `json:"quality"`
	SizeBytes int64           `json:"size_bytes"`
	Pack      string          `json:"pack"`
	PackLabel string          `json:"pack_label"`
	Coverage  *PickerCoverage `json:"coverage,omitempty"`
	Fill      []PickFill      `json:"fill"`
	Swap      []PickSwap      `json:"swap"`
	Switch    []PickSwitch    `json:"switch"`
	Stay      []PickStay      `json:"stay"`
	// FreedBytes is what the swaps free (the local files go to the recycle bin).
	FreedBytes int64    `json:"freed_bytes"`
	KeepLocal  bool     `json:"keep_local,omitempty"`
	BinOff     bool     `json:"bin_off,omitempty"`
	ReadOnly   bool     `json:"read_only,omitempty"`
	Anime      bool     `json:"anime,omitempty"`
	OverLimit  bool     `json:"over_limit,omitempty"`
	Usable     bool     `json:"usable"`
	Why        string   `json:"why,omitempty"`
	Notes      []string `json:"notes,omitempty"`
	// Tolerance is the running-time gate in seconds (debrid.ManualRuntimeTolerance).
	Tolerance int `json:"tolerance_seconds"`
}

// PickFill is a film track or episode with no file that the release fills.
type PickFill struct {
	Label string          `json:"label"`
	Rows  []debrid.RowRef `json:"rows"`
	File  string          `json:"file,omitempty"` // TorBox's file ("" until it's added)
	Size  int64           `json:"size,omitempty"`

	switched bool // already served from TorBox: a PickSwitch being carried out
}

// PickSwitch is a film track or episode file served from another TorBox release, which this
// one takes over.
type PickSwitch struct {
	Label    string          `json:"label"`
	Rows     []debrid.RowRef `json:"rows"`
	From     string          `json:"from"`           // the release (or file name) it plays from now
	File     string          `json:"file,omitempty"` // TorBox's file ("" until it's added)
	FileSize int64           `json:"file_size,omitempty"`
	Compare  string          `json:"compare"`
	Why      string          `json:"why,omitempty"` // why it's lower
	Edition  string          `json:"edition,omitempty"`
}

// PickSwap is a local file the release replaces.
type PickSwap struct {
	Label     string          `json:"label"`
	Rows      []debrid.RowRef `json:"rows"`
	Local     string          `json:"local"` // the local file's name
	LocalSize int64           `json:"local_size"`
	File      string          `json:"file,omitempty"` // TorBox's file ("" until it's added)
	FileSize  int64           `json:"file_size,omitempty"`
	Compare   string          `json:"compare"`
	Why       string          `json:"why,omitempty"` // why it's lower
	LostLangs []string        `json:"lost_langs,omitempty"`
	Edition   string          `json:"edition,omitempty"` // a different cut, in words
}

// PickStay is a file in scope that stays as it is, and why.
type PickStay struct {
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

// pickTitle is the film track or show a picker scope names.
type pickTitle struct {
	scope   PickerScope
	profile string
	movie   *movies.Movie
	version movies.Version
	show    *series.Series
}

func (c *Coordinator) pickTitleOf(ctx context.Context, sc PickerScope) (pickTitle, error) {
	pt := pickTitle{scope: sc}
	switch sc.Media {
	case debrid.MediaMovie:
		if c.movies == nil {
			return pt, ErrPickerScope
		}
		m, err := c.movies.Get(ctx, sc.ID)
		if err != nil {
			return pt, err
		}
		versions, err := c.movies.VersionRows(ctx, m.ID)
		if err != nil {
			return pt, err
		}
		found := false
		for _, v := range versions {
			if (sc.VersionID == 0 && (v.IsDefault || v.ID == 0)) || (sc.VersionID > 0 && v.ID == sc.VersionID && !v.IsDefault) {
				pt.version, found = v, true
				break
			}
		}
		if !found {
			return pt, movies.ErrNotFound
		}
		pt.movie = &m
		pt.profile = c.effectiveProfile(ctx, pt.version.QualityProfile, quality.MediaMovie)
	case debrid.MediaSeries:
		if c.series == nil || sc.Season == 0 {
			return pt, ErrPickerScope
		}
		s, err := c.series.Get(ctx, sc.ID)
		if err != nil {
			return pt, err
		}
		pt.show = &s
		pt.profile = c.effectiveProfile(ctx, s.QualityProfile, quality.MediaSeries)
	default:
		return pt, ErrPickerScope
	}
	return pt, nil
}

// pickerRelease is a release in the scope, its pack shape, and whether it fits the scope.
func (pt pickTitle) fits(title string) bool {
	if pt.movie != nil {
		return true
	}
	pr := parser.Parse(title)
	if !seasonLevel(pr) {
		return false
	}
	if pt.scope.Season > 0 {
		return coversSeason(pr, pt.scope.Season)
	}
	return pr.Complete || len(pr.Seasons) > 1 // the whole show: complete or multi-season packs
}

// packShape is a release's pack type and its words.
func (pt pickTitle) packShape(title string) (pack, label string) {
	if pt.movie != nil {
		return "film", "Film"
	}
	pr := parser.Parse(title)
	seasons := pt.packSeasons(pr)
	switch {
	case pr.Complete && len(seasons) > 0:
		return "complete", fmt.Sprintf("%s complete", seasonSpan(seasons))
	case pr.Complete:
		return "complete", "Complete series"
	case len(pr.Seasons) > 1:
		return "seasons", seasonSpan(pr.Seasons) + " pack"
	}
	return "season", "Season pack"
}

// packSeasons is the show's seasons a season-level release holds (every season for a
// complete-series pack).
func (pt pickTitle) packSeasons(pr parser.Release) []int {
	var out []int
	if pt.show == nil {
		return nil
	}
	for _, sn := range pt.show.Seasons {
		if sn.SeasonNumber > 0 && coversSeason(pr, sn.SeasonNumber) {
			out = append(out, sn.SeasonNumber)
		}
	}
	sort.Ints(out)
	return out
}

// seasonSpan is "S01–S15" (or "S03" for one season).
func seasonSpan(seasons []int) string {
	if len(seasons) == 0 {
		return ""
	}
	s := append([]int(nil), seasons...)
	sort.Ints(s)
	if s[0] == s[len(s)-1] {
		return fmt.Sprintf("S%02d", s[0])
	}
	return fmt.Sprintf("S%02d–S%02d", s[0], s[len(s)-1])
}

// scopeSeasons is the seasons a pick of release pr acts on: the season searched, or the
// seasons the pack holds for the whole show.
func (pt pickTitle) scopeSeasons(pr parser.Release) []int {
	if pt.scope.Season > 0 {
		return []int{pt.scope.Season}
	}
	return pt.packSeasons(pr)
}

// pickHash is a release's info hash, read as a grab reads it, drawing on fetches.
func (c *Coordinator) pickHash(ctx context.Context, ref ReleaseRef, fetches *int) string {
	rel := indexer.Release{Title: ref.Title, Indexer: ref.Indexer, DownloadURL: ref.DownloadURL, InfoHash: ref.InfoHash,
		Transport: indexer.Transport(ref.Transport)}
	return c.debridHash(ctx, rel, fetches)
}

// torrentRef reports whether a search result is a torrent TorBox could take.
func (c *Coordinator) torrentRef(ctx context.Context, ref ReleaseRef) bool {
	return ref.Transport != string(indexer.TransportUsenet) && c.indexerTransport(ctx, ref.Indexer) != download.TransportUsenet && ref.DownloadURL != ""
}

// PickerList is the TorBox section of a Choose release: the releases among rels (that
// search's results, in its order) TorBox has cached now. fetches is how many .torrent
// files it may fetch to read a hash (debridFetches for a listing, 1 for one release's
// check). audio is each local file's audio languages by path (ISO 639-1, from the library
// index), for the "audio lost" warning; nil reads none. Admin only, On or Paused (the
// caller's), read only: nothing is added to TorBox.
func (c *Coordinator) PickerList(ctx context.Context, rels []PickerRelease, fetches int, audio map[string][]string) (PickerList, error) {
	var out PickerList
	if c.debrid == nil || !c.debrid.Active(ctx) {
		return out, debrid.ErrOff
	}
	if len(rels) == 0 {
		return out, nil
	}
	sc, err := PickerScopeOf(rels[0].Ref)
	if err != nil {
		return out, err
	}
	pt, err := c.pickTitleOf(ctx, sc)
	if err != nil {
		return out, err
	}
	out.ReadOnly = !c.debrid.OffloadOn(ctx)
	out.KeepLocal = c.debrid.KeepLocal(ctx, sc.Media, sc.ID)
	out.BinOff = c.pickBinOff(pt)
	out.Anime = pt.show != nil && pt.show.IsAnime()
	type cand struct {
		rel  PickerRelease
		pt   pickTitle
		hash string
	}
	var cands []cand
	var hashes []string
	seen := map[string]bool{}
	budget := fetches
	titles := map[PickerScope]pickTitle{sc: pt}
	for _, r := range rels {
		base, err := PickerScopeOf(r.Ref)
		if err != nil || base != sc || !c.torrentRef(ctx, r.Ref) || seen[r.Ref.Title] {
			continue
		}
		own, err := pickScopeOf(r.Ref)
		if err != nil {
			continue
		}
		rpt, ok := titles[own]
		if !ok {
			// A season pack in a whole-show search: the same show, scoped to its season.
			rpt = pt
			rpt.scope = own
			titles[own] = rpt
		}
		if !rpt.fits(r.Ref.Title) {
			continue
		}
		seen[r.Ref.Title] = true
		if len(cands)+len(out.Unchecked) >= pickerMaxReleases {
			break
		}
		h := c.pickHash(ctx, r.Ref, &budget)
		if h == "" {
			out.Unchecked = append(out.Unchecked, PickerUnchecked{Token: r.Token, Title: r.Ref.Title})
			continue
		}
		cands = append(cands, cand{r, rpt, h})
		hashes = append(hashes, h)
	}
	out.Checked = len(cands)
	if len(hashes) == 0 {
		return out, nil
	}
	cached, err := c.debrid.CachedAmong(ctx, hashes)
	if err != nil {
		return out, fmt.Errorf("TorBox cache check: %w", err)
	}
	var limit int64
	if acct, err := c.debrid.AccountNow(ctx); err == nil {
		limit = acct.MaxDownloadBytes
	}
	shown := map[string]bool{}
	for _, cd := range cands {
		got, ok := cached[cd.hash]
		if !ok || shown[cd.hash] {
			continue
		}
		shown[cd.hash] = true
		size := max(int64(cd.rel.Ref.SizeGB*(1<<30)), got.Size)
		plan := c.pickPlanFor(ctx, cd.pt, cd.rel.Ref.Title, cd.hash, size, filesOrNil(got), audio, limit)
		plan.ReadOnly = out.ReadOnly
		out.Rows = append(out.Rows, plan.row(cd.rel.Token))
	}
	return out, nil
}

// filesOrNil is a cached torrent's files, nil when TorBox listed none.
func filesOrNil(cd debrid.Cached) []debrid.File {
	if len(cd.Files) == 0 {
		return nil
	}
	return cachedFiles(cd)
}

// pickBinOff reports whether the recycle bin is off for the title's files.
func (c *Coordinator) pickBinOff(pt pickTitle) bool {
	probe := ""
	switch {
	case pt.movie != nil:
		probe = pt.version.FilePath
		if probe == "" {
			probe = filepath.Join(c.movies.RootFor(*pt.movie), "x")
		}
	case pt.show != nil:
		for _, sn := range pt.show.Seasons {
			for _, e := range sn.Episodes {
				if e.FilePath != "" && probe == "" {
					probe = e.FilePath
				}
			}
		}
	}
	if probe == "" {
		return false
	}
	return c.binOff(probe)
}

// row sums a plan up for the listing.
func (p PickPlan) row(token string) PickerRow {
	r := PickerRow{Token: token, Title: p.Release, Quality: p.Quality, SizeBytes: p.SizeBytes, Pack: p.Pack, PackLabel: p.PackLabel,
		Coverage: p.Coverage, Fill: len(p.Fill), Replace: len(p.Swap), Switch: len(p.Switch), Stays: len(p.Stay), Usable: p.Usable, Why: p.Why}
	counts := map[string]int{}
	warn := map[string]bool{}
	add := func(w string) {
		if w != "" && !warn[w] {
			warn[w] = true
			r.Warnings = append(r.Warnings, w)
		}
	}
	for _, s := range p.Swap {
		counts[s.Compare]++
		if s.Edition != "" {
			add("A different cut: " + s.Edition)
		}
		if len(s.LostLangs) > 0 {
			add("May lose " + langList(s.LostLangs) + " audio (going by the release name)")
		}
	}
	for _, s := range p.Switch {
		counts[s.Compare]++
		if s.Edition != "" {
			add("A different cut: " + s.Edition)
		}
	}
	switch n := len(p.Swap) + len(p.Switch); {
	case n == 0:
	case counts[quality.SwapLower] == n:
		r.Compare = quality.SwapLower
	case counts[quality.SwapLower] > 0:
		r.Compare = "mixed"
	case counts[quality.SwapBetter] > 0:
		r.Compare = quality.SwapBetter
	case counts[quality.SwapSame] > 0:
		r.Compare = quality.SwapSame
	default:
		r.Compare = quality.SwapUnknown
	}
	if n := counts[quality.SwapLower]; n > 0 {
		add(fmt.Sprintf("Lower quality than %d of your file%s under the profile", n, plural(n)))
	}
	r.Amber = counts[quality.SwapLower] > 0 || len(r.Warnings) > 0
	return r
}

// langList is "English and French".
func langList(codes []string) string {
	names := make([]string, 0, len(codes))
	for _, c := range codes {
		if n := langs.Name(c); n != "" {
			names = append(names, n)
		} else {
			names = append(names, strings.ToUpper(c))
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// lostByName is the local file's audio languages a release's name doesn't carry: the ones
// it states, else the title's original language (a name stating none is most often the
// original). A MULTi name can't be read either way: nothing. A warning only.
func lostByName(local []string, releaseName, origLang string) []string {
	if len(local) == 0 {
		return nil
	}
	pr := parser.Parse(releaseName)
	if pr.Multi {
		return nil
	}
	have := map[string]bool{}
	for _, l := range pr.Languages {
		have[langs.Base(l)] = true
	}
	if len(have) == 0 {
		o := langs.Base(origLang)
		if o == "" {
			o = "en"
		}
		have[o] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, l := range local {
		b := langs.Base(l)
		if b == "" || have[b] || seen[b] {
			continue
		}
		seen[b] = true
		out = append(out, b)
	}
	return out
}

// lostByProbe is the local file's audio languages TorBox's copy doesn't have, as ffprobe
// read both (untagged tracks count neither way).
func lostByProbe(local, copy []string) []string {
	have := map[string]bool{}
	for _, l := range copy {
		if b := langs.Base(l); b != "" {
			have[b] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, l := range local {
		b := langs.Base(l)
		if b == "" || have[b] || seen[b] {
			continue
		}
		seen[b] = true
		out = append(out, b)
	}
	return out
}

// regularAt reports a regular file at p, and its size.
func regularAt(p string) (int64, bool) {
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return 0, false
	}
	return fi.Size(), true
}

// pickPlanFor is what picking release title would do for the title: files is TorBox's file
// list (nil: it listed none; the mapping is then made once it's added). limit is the
// plan's per-download limit (0 unknown). hash is the release's: a file already served from
// that very torrent stays.
func (c *Coordinator) pickPlanFor(ctx context.Context, pt pickTitle, title, hash string, size int64, files []debrid.File, audio map[string][]string, limit int64) PickPlan {
	p := PickPlan{Release: title, SizeBytes: size, Fill: []PickFill{}, Swap: []PickSwap{}, Switch: []PickSwitch{}, Stay: []PickStay{},
		Tolerance: int(debrid.ManualRuntimeTolerance.Seconds())}
	p.Quality, _ = releaseQuality(title)
	p.Pack, p.PackLabel = pt.packShape(title)
	p.KeepLocal = c.debrid.KeepLocal(ctx, pt.scope.Media, pt.scope.ID)
	p.BinOff = c.pickBinOff(pt)
	p.OverLimit = limit > 0 && size > limit
	if p.KeepLocal {
		p.Notes = append(p.Notes, "This title is set to Keep local. Picking a TorBox release is your choice, so it still works; Keep local stays set for new downloads.")
	}
	if pt.movie != nil {
		c.pickPlanMovie(ctx, pt, &p, title, hash, files, audio)
	} else {
		c.pickPlanShow(ctx, pt, &p, title, hash, files, audio)
	}
	binRefused := false
	if p.BinOff && len(p.Swap) > 0 {
		for _, s := range p.Swap {
			p.Stay = append(p.Stay, PickStay{Label: s.Label, Reason: pickBinOffReason})
		}
		p.Swap = []PickSwap{}
		binRefused = true
	}
	for _, s := range p.Swap {
		p.FreedBytes += s.LocalSize
	}
	switch {
	case p.Why != "":
	case p.OverLimit:
		p.Why = ErrPickerOver.Error()
	case len(p.Fill)+len(p.Swap)+len(p.Switch) == 0 && binRefused:
		p.Why = pickBinOffReason
	case len(p.Fill)+len(p.Swap)+len(p.Switch) == 0 && allOnThisRelease(p.Stay):
		p.Why = pickSameRelease
	case len(p.Fill)+len(p.Swap)+len(p.Switch) == 0:
		p.Why = ErrPickerNothing.Error()
	}
	p.Usable = p.Why == ""
	if files == nil && p.Usable {
		p.Notes = append(p.Notes, "TorBox didn't list this release's files, so coverage is unknown: each file is matched by its SxxEyy once the release is added, and anything it doesn't hold stays as it is.")
	}
	return p
}

// pickSameRelease is why a file served from the very release picked stays.
const pickSameRelease = "already playing from this release"

func allOnThisRelease(stay []PickStay) bool {
	for _, s := range stay {
		if s.Reason != pickSameRelease {
			return false
		}
	}
	return len(stay) > 0
}

// rowsOnRelease reports whether every row is served from the torrent with that info hash.
func (c *Coordinator) rowsOnRelease(ctx context.Context, rows []debrid.RowRef, hash string) bool {
	for _, r := range rows {
		table := map[debrid.RowKind]string{debrid.RowMovie: "movies", debrid.RowVersion: "movie_versions", debrid.RowEpisode: "episodes"}[r.Kind]
		if table == "" {
			return false
		}
		var got string
		if err := c.db.QueryRowContext(ctx, `SELECT i.info_hash FROM `+table+` t JOIN debrid_files f ON f.id = t.debrid_file_id
			JOIN debrid_items i ON i.id = f.item_id WHERE t.id = ? AND t.source = 'debrid'`, r.ID).Scan(&got); err != nil || !strings.EqualFold(got, hash) {
			return false
		}
	}
	return len(rows) > 0 && hash != ""
}

func (c *Coordinator) pickPlanMovie(ctx context.Context, pt pickTitle, p *PickPlan, title, hash string, files []debrid.File, audio map[string][]string) {
	m, v := *pt.movie, pt.version
	kind, rid := movieRow(m, v)
	label := v.Label
	if v.IsDefault || label == "" {
		label = "Main file"
	}
	var f debrid.File
	known := false
	if files != nil {
		var ok bool
		if f, ok = movieVideo(files); !ok {
			p.Why = "TorBox lists no video in this release"
			return
		}
		known = true
		p.Coverage = &PickerCoverage{Covered: 1, Total: 1, Label: "Film"}
	}
	rows := []debrid.RowRef{{Kind: kind, ID: rid}}
	switch {
	case !v.HasFile || v.FilePath == "":
		p.Fill = append(p.Fill, PickFill{Label: label, Rows: rows, File: f.Name, Size: f.Size})
	case debridpath.IsLink(v.FilePath):
		if c.rowsOnRelease(ctx, rows, hash) {
			p.Stay = append(p.Stay, PickStay{Label: label, Reason: pickSameRelease})
			return
		}
		cur := c.currentMovieFile(ctx, m, v)
		sw := PickSwitch{Label: label, Rows: rows, From: servedFrom(cur.Release, v.FilePath), File: f.Name, FileSize: f.Size}
		sw.Compare, sw.Why = c.quality.SwapCompare(ctx, pt.profile, title, gbOf(f.Size), m.Runtime, cur)
		if le, re := localEdition(cur.Release, v.FilePath), releaseEdition(title, f.Name); le != re {
			sw.Edition = editionWords(le, re)
		}
		p.Switch = append(p.Switch, sw)
	default:
		size, ok := regularAt(v.FilePath)
		if !ok {
			p.Stay = append(p.Stay, PickStay{Label: label, Reason: "the local file isn't at its recorded path"})
			return
		}
		cur := c.currentMovieFile(ctx, m, v)
		gate := title
		sw := PickSwap{Label: label, Rows: rows, Local: filepath.Base(v.FilePath), LocalSize: size}
		if known {
			sw.File, sw.FileSize = f.Name, f.Size
		}
		sw.Compare, sw.Why = c.quality.SwapCompare(ctx, pt.profile, gate, gbOf(max(sw.FileSize, 0)), m.Runtime, cur)
		if le, re := localEdition(cur.Release, v.FilePath), releaseEdition(title, f.Name); le != re {
			sw.Edition = editionWords(le, re)
		}
		sw.LostLangs = lostByName(audio[v.FilePath], title, movieOrigLanguage(m))
		p.Swap = append(p.Swap, sw)
	}
}

// servedFrom names what a file served from TorBox plays from now: its release, else its name.
func servedFrom(release, path string) string {
	if r := strings.TrimSpace(release); r != "" {
		return r
	}
	return filepath.Base(path)
}

func epLabel(refs []series.EpisodeRef) string {
	if len(refs) == 0 {
		return ""
	}
	l := fmt.Sprintf("S%02dE%02d", refs[0].Season, refs[0].Episode)
	for _, r := range refs[1:] {
		l += fmt.Sprintf("-E%02d", r.Episode)
	}
	return l
}

func (c *Coordinator) pickPlanShow(ctx context.Context, pt pickTitle, p *PickPlan, title, hash string, files []debrid.File, audio map[string][]string) {
	s := *pt.show
	pr := parser.Parse(title)
	seasons := pt.scopeSeasons(pr)
	inScope := map[int]bool{}
	for _, n := range seasons {
		inScope[n] = true
	}
	if len(seasons) == 0 {
		p.Why = "the release holds none of this show's seasons"
		return
	}
	var mapped map[[2]int]debrid.File
	if files != nil {
		var err error
		if mapped, err = c.mapPackEpisodes(ctx, s, files, true); err != nil {
			p.Why = "its files can't be matched to your episodes by SxxEyy: " + err.Error()
			if errors.Is(err, errAnimeAmbiguous) {
				p.Anime = true
			}
			return
		}
		covered, total := 0, 0
		for _, sn := range s.Seasons {
			if !inScope[sn.SeasonNumber] {
				continue
			}
			for _, e := range sn.Episodes {
				if !episodeCounted(e) {
					continue
				}
				total++
				if _, ok := mapped[[2]int{e.SeasonNumber, e.EpisodeNumber}]; ok {
					covered++
				}
			}
		}
		label := fmt.Sprintf("%d/%d episodes", covered, total)
		if len(seasons) > 1 {
			label = fmt.Sprintf("%s: %d/%d", seasonSpan(seasons), covered, total)
		}
		p.Coverage = &PickerCoverage{Covered: covered, Total: total, Label: label}
	}
	p.Anime = s.IsAnime()
	// Every file, local or served, with every episode recorded at it, show-wide (a double
	// episode goes whole or not at all).
	type unit struct {
		path string
		refs []series.EpisodeRef
		rows []debrid.RowRef
		eps  []series.Episode
		in   bool
	}
	units := map[string]*unit{}
	var order []string
	for _, sn := range s.Seasons {
		for _, e := range sn.Episodes {
			k := [2]int{e.SeasonNumber, e.EpisodeNumber}
			_, isMapped := mapped[k]
			label := fmt.Sprintf("S%02dE%02d", e.SeasonNumber, e.EpisodeNumber)
			switch {
			case !e.HasFile || e.FilePath == "":
				if !inScope[e.SeasonNumber] {
					continue
				}
				if files != nil && !isMapped {
					continue // not in the pack
				}
				if files == nil && !episodeCounted(e) {
					continue
				}
				f := mapped[k]
				p.Fill = append(p.Fill, PickFill{Label: label, Rows: []debrid.RowRef{{Kind: debrid.RowEpisode, ID: e.ID}}, File: f.Name, Size: f.Size})
			default:
				u := units[e.FilePath]
				if u == nil {
					u = &unit{path: e.FilePath}
					units[e.FilePath] = u
					order = append(order, e.FilePath)
				}
				u.refs = append(u.refs, series.EpisodeRef{Season: e.SeasonNumber, Episode: e.EpisodeNumber})
				u.rows = append(u.rows, debrid.RowRef{Kind: debrid.RowEpisode, ID: e.ID})
				u.eps = append(u.eps, e)
				u.in = u.in || inScope[e.SeasonNumber]
			}
		}
	}
	for _, path := range order {
		u := units[path]
		if !u.in {
			continue
		}
		label := epLabel(u.refs)
		served := debridpath.IsLink(path)
		if served && c.rowsOnRelease(ctx, u.rows, hash) {
			p.Stay = append(p.Stay, PickStay{Label: label, Reason: pickSameRelease})
			continue
		}
		size, ok := regularAt(path)
		if !ok && !served {
			if files == nil || anyMapped(mapped, u.refs) {
				p.Stay = append(p.Stay, PickStay{Label: label, Reason: "the local file isn't at its recorded path"})
			}
			continue
		}
		var f debrid.File
		if files != nil {
			var why string
			f, why = unitFile(mapped, u.refs)
			if why != "" {
				if anyMapped(mapped, u.refs) {
					p.Stay = append(p.Stay, PickStay{Label: label, Reason: why})
				}
				continue
			}
		}
		cur := c.currentEpisodeFileOrName(ctx, s, u.eps[0])
		src := title
		if f.Name != "" {
			src = episodeSource(f.Name, title)
		}
		if served {
			sw := PickSwitch{Label: label, Rows: u.rows, From: servedFrom(cur.Release, path), File: f.Name, FileSize: f.Size}
			sw.Compare, sw.Why = c.quality.SwapCompare(ctx, pt.profile, src, gbOf(f.Size), u.eps[0].Runtime, cur)
			if le, re := localEdition(cur.Release, path), releaseEdition(title, f.Name); le != re {
				sw.Edition = editionWords(le, re)
			}
			p.Switch = append(p.Switch, sw)
			continue
		}
		sw := PickSwap{Label: label, Rows: u.rows, Local: filepath.Base(path), LocalSize: size, File: f.Name, FileSize: f.Size}
		sw.Compare, sw.Why = c.quality.SwapCompare(ctx, pt.profile, src, gbOf(f.Size), u.eps[0].Runtime, cur)
		if le, re := localEdition(cur.Release, path), releaseEdition(title, f.Name); le != re {
			sw.Edition = editionWords(le, re)
		}
		sw.LostLangs = lostByName(audio[path], src, seriesOrigLanguage(s))
		p.Swap = append(p.Swap, sw)
	}
}

func anyMapped(mapped map[[2]int]debrid.File, refs []series.EpisodeRef) bool {
	for _, r := range refs {
		if _, ok := mapped[[2]int{r.Season, r.Episode}]; ok {
			return true
		}
	}
	return false
}

// unitFile is the one pack file every episode at a local file maps to, and holding no
// other episode; else why not.
func unitFile(mapped map[[2]int]debrid.File, refs []series.EpisodeRef) (debrid.File, string) {
	var f debrid.File
	for i, r := range refs {
		got, ok := mapped[[2]int{r.Season, r.Episode}]
		if !ok {
			return f, fmt.Sprintf("the pack has no file for S%02dE%02d", r.Season, r.Episode)
		}
		if i > 0 && got.Name != f.Name {
			return f, fmt.Sprintf("the pack splits S%02dE%02d's file", r.Season, r.Episode)
		}
		f = got
	}
	for k, g := range mapped {
		if g.Name != f.Name {
			continue
		}
		in := false
		for _, r := range refs {
			in = in || (r.Season == k[0] && r.Episode == k[1])
		}
		if !in {
			return f, fmt.Sprintf("the pack's file also holds S%02dE%02d, which has its own file here", k[0], k[1])
		}
	}
	return f, ""
}

// PickPlanFor is the confirm dialog's plan for one release (its token's), from TorBox's
// cached file list as it is now. On or Paused (read only while Paused).
func (c *Coordinator) PickPlanFor(ctx context.Context, rel PickerRelease, audio map[string][]string) (PickPlan, error) {
	if c.debrid == nil || !c.debrid.Active(ctx) {
		return PickPlan{}, debrid.ErrOff
	}
	sc, err := pickScopeOf(rel.Ref)
	if err != nil {
		return PickPlan{}, err
	}
	pt, err := c.pickTitleOf(ctx, sc)
	if err != nil {
		return PickPlan{}, err
	}
	if !pt.fits(rel.Ref.Title) || !c.torrentRef(ctx, rel.Ref) {
		return PickPlan{}, ErrPickerScope
	}
	fetches := 1
	hash := c.pickHash(ctx, rel.Ref, &fetches)
	if hash == "" {
		return PickPlan{}, ErrPickerNoHash
	}
	cached, err := c.debrid.CachedAmong(ctx, []string{hash})
	if err != nil {
		return PickPlan{}, fmt.Errorf("TorBox cache check: %w", err)
	}
	cd, ok := cached[hash]
	if !ok {
		return PickPlan{}, ErrPickerGone
	}
	var limit int64
	if acct, err := c.debrid.AccountNow(ctx); err == nil {
		limit = acct.MaxDownloadBytes
	}
	plan := c.pickPlanFor(ctx, pt, rel.Ref.Title, hash, max(int64(rel.Ref.SizeGB*(1<<30)), cd.Size), filesOrNil(cd), audio, limit)
	plan.ReadOnly = !c.debrid.OffloadOn(ctx)
	return plan, nil
}

// ---- Picking ----

// PickResult is one file's outcome.
type PickResult struct {
	Label    string   `json:"label"`
	Action   string   `json:"action"` // linked (it had no file) | switched (from another TorBox release) | replaced (a local file)
	Done     bool     `json:"done"`
	Reason   string   `json:"reason,omitempty"` // why it stayed as it was
	Bytes    int64    `json:"bytes,omitempty"`  // freed
	Note     string   `json:"note,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// PickSummary is a pick's outcome, file by file.
type PickSummary struct {
	Release    string       `json:"release"`
	Results    []PickResult `json:"results"`
	Linked     int          `json:"linked"`
	Replaced   int          `json:"replaced"`
	Switched   int          `json:"switched"`
	Stayed     int          `json:"stayed"`
	FreedBytes int64        `json:"freed_bytes"`
}

func (s *PickSummary) add(r PickResult) {
	s.Results = append(s.Results, r)
	switch {
	case !r.Done:
		s.Stayed++
	case r.Action == "linked":
		s.Linked++
	case r.Action == "switched":
		s.Switched++
	default:
		s.Replaced++
		if r.Note == "" {
			s.FreedBytes += r.Bytes
		}
	}
}

// PickedLine is how the history names a local file replaced by a manual pick.
const PickedLine = "Deleted locally (now from TorBox, release %s, picked in Choose release)"

// PickFromTorBox takes release rel from TorBox for the rows the admin confirmed in the
// dialog (rows: the plan's fill, switch and swap rows; anything else is left alone). Films and
// episodes with no file are linked as a TorBox-first grab links them; local files go
// through Delete (Locally) onto the release, file by file, each with the picker's gates
// (see the top of this file). Admin only, only while On. One per title at a time (and
// never beside a Delete (Locally) of the same title).
func (c *Coordinator) PickFromTorBox(ctx context.Context, rel PickerRelease, rows []debrid.RowRef) (PickSummary, error) {
	sum := PickSummary{Release: rel.Ref.Title}
	if c.debrid == nil || !c.debrid.OffloadOn(ctx) {
		return sum, debrid.ErrNotOn
	}
	sc, err := pickScopeOf(rel.Ref)
	if err != nil {
		return sum, err
	}
	release, ok := claimOffload(fmt.Sprint(sc.Media, ":", sc.ID))
	if !ok {
		return sum, ErrLocalDeleteBusy
	}
	defer release()
	pt, err := c.pickTitleOf(ctx, sc)
	if err != nil {
		return sum, err
	}
	if !pt.fits(rel.Ref.Title) || !c.torrentRef(ctx, rel.Ref) {
		return sum, ErrPickerScope
	}
	fetches := 1
	hash := c.pickHash(ctx, rel.Ref, &fetches)
	if hash == "" {
		return sum, ErrPickerNoHash
	}
	acct, err := c.debrid.AccountNow(ctx)
	if err != nil {
		return sum, fmt.Errorf("TorBox account check: %w", err)
	}
	if !acct.Paid || c.debrid.CoolingDown(acct) {
		return sum, ErrPickerAccount
	}
	cached, err := c.debrid.CachedAmong(ctx, []string{hash})
	if err != nil {
		return sum, fmt.Errorf("TorBox cache check: %w", err)
	}
	cd, ok := cached[hash]
	if !ok {
		return sum, ErrPickerGone
	}
	size := max(int64(rel.Ref.SizeGB*(1<<30)), cd.Size)
	plan := c.pickPlanFor(ctx, pt, rel.Ref.Title, hash, size, filesOrNil(cd), nil, acct.MaxDownloadBytes)
	if !plan.Usable {
		return sum, errors.New(plan.Why)
	}
	want := map[debrid.RowRef]bool{}
	for _, r := range rows {
		want[r] = true
	}
	all := func(rs []debrid.RowRef) bool {
		for _, r := range rs {
			if !want[r] {
				return false
			}
		}
		return len(rs) > 0
	}
	irel := indexer.Release{Title: rel.Ref.Title, Indexer: rel.Ref.Indexer, DownloadURL: rel.Ref.DownloadURL, InfoHash: hash, SizeBytes: size,
		Transport: indexer.TransportTorrent}
	pick := debrid.Pick{Release: debrid.Release{Key: rel.Ref.Title, Hash: hash, Size: size}, Cached: cd}

	// 1. Fill: what has no file, linked as a TorBox-first grab links it.
	var fills []PickFill
	for _, f := range plan.Fill {
		if all(f.Rows) {
			fills = append(fills, f)
		}
	}
	// Switch: what plays from another TorBox release, linked the same way over its old link.
	for _, s := range plan.Switch {
		if all(s.Rows) {
			fills = append(fills, PickFill{Label: s.Label, Rows: s.Rows, File: s.File, Size: s.FileSize, switched: true})
		}
	}
	// 2. Swap: local files, each through Delete (Locally) onto the release.
	var swaps []PickSwap
	for _, s := range plan.Swap {
		if all(s.Rows) {
			swaps = append(swaps, s)
		}
	}
	// Progress counts files: the fills (linked together, in one go) and then each swap.
	total := len(fills) + len(swaps)
	reportFiles(ctx, 0, total)
	if len(fills) > 0 {
		c.pickFill(ctx, pt, irel, pick, fills, &sum)
		reportFiles(ctx, len(fills), total)
	}

	if len(swaps) > 0 {
		c.pickSwaps(ctx, pt, rel.Ref.Title, hash, swaps, &sum, func(done int) { reportFiles(ctx, len(fills)+done, total) })
	}
	for _, s := range plan.Stay {
		sum.add(PickResult{Label: s.Label, Action: "replaced", Reason: s.Reason})
	}
	return sum, nil
}

// pickFill links the films and episodes with no file, and those switched from another
// TorBox release, the TorBox-first grab's way, and reports each.
func (c *Coordinator) pickFill(ctx context.Context, pt pickTitle, rel indexer.Release, p debrid.Pick, fills []PickFill, sum *PickSummary) {
	var err error
	if pt.movie != nil {
		err = safego.Call(c.log, "debrid: manual pick (film)", func() error {
			st := &pickState{forceFilm: fills[0].switched}
			var took indexer.Release
			var ok bool
			var ierr error
			func() {
				defer c.debridRecover(ctx, pt.movie.Title, st, &took, &ok)
				ierr = c.importDebridMovie(ctx, st, *pt.movie, pt.version, pt.profile, rel, p)
			}()
			return ierr
		})
	} else {
		only, force := map[[2]int]bool{}, map[[2]int]bool{}
		for _, f := range fills {
			for _, r := range f.Rows {
				if e, ok := c.episodeByID(*pt.show, r.ID); ok {
					k := [2]int{e.SeasonNumber, e.EpisodeNumber}
					only[k] = true
					if f.switched {
						force[k] = true
					}
				}
			}
		}
		err = safego.Call(c.log, "debrid: manual pick (episodes)", func() error {
			st := &pickState{only: only, force: force, took: rel}
			var took indexer.Release
			var ok bool
			var ierr error
			func() {
				defer c.debridRecover(ctx, pt.show.Title, st, &took, &ok)
				_, ierr = c.importDebridSeason(ctx, st, *pt.show, pt.profile, rel, p)
			}()
			return ierr
		})
	}
	for _, f := range fills {
		r := PickResult{Label: f.Label, Action: "linked", Reason: "couldn't be linked from TorBox"}
		if f.switched {
			r.Action, r.Reason = "switched", "couldn't be switched to this release"
			r.Done = c.rowsOnRelease(ctx, f.Rows, p.Hash)
		} else {
			r.Done = c.rowsServed(ctx, f.Rows)
		}
		if r.Done {
			r.Reason = ""
		} else {
			if err != nil {
				r.Reason += ": " + offloadReason(err)
			}
		}
		sum.add(r)
	}
}

// episodeByID is the show's episode with that row id.
func (c *Coordinator) episodeByID(s series.Series, id int64) (series.Episode, bool) {
	for _, sn := range s.Seasons {
		for _, e := range sn.Episodes {
			if e.ID == id {
				return e, true
			}
		}
	}
	return series.Episode{}, false
}

// rowsServed reports whether every row is served from TorBox now.
func (c *Coordinator) rowsServed(ctx context.Context, rows []debrid.RowRef) bool {
	for _, r := range rows {
		table := map[debrid.RowKind]string{debrid.RowMovie: "movies", debrid.RowVersion: "movie_versions", debrid.RowEpisode: "episodes"}[r.Kind]
		if table == "" {
			return false
		}
		var source string
		if err := c.db.QueryRowContext(ctx, `SELECT source FROM `+table+` WHERE id = ?`, r.ID).Scan(&source); err != nil || source != "debrid" {
			return false
		}
	}
	return len(rows) > 0
}

// pickSwaps runs each local file through Delete (Locally) onto the release, file by file,
// each isolated (a failure or a panic stays with that file, which stays local). at hears
// how many of the swaps are finished as each one starts, and once more at the end.
func (c *Coordinator) pickSwaps(ctx context.Context, pt pickTitle, title, hash string, swaps []PickSwap, sum *PickSummary, at func(done int)) {
	acq, err := c.debrid.Acquire(ctx, hash)
	if err != nil {
		for _, s := range swaps {
			sum.add(PickResult{Label: s.Label, Action: "replaced", Reason: "couldn't add it to TorBox: " + offloadReason(err)})
		}
		return
	}
	// The item is held for the whole run: a file that stays local mustn't send it away
	// before the next file is tried. Afterwards it goes the usual way: kept while a file
	// uses it, removed from the account if this run added it and nothing does.
	var holds []func()
	hold := func(a debrid.Acquired) { holds = append(holds, c.debrid.HoldItem(a.Item.ID)) }
	hold(acq)
	defer func() {
		for _, release := range holds {
			release()
		}
		c.debrid.Discard(acq) // a no-op once a file uses it, or when Arrmada didn't add it
	}()
	defer at(len(swaps))
	for i, s := range swaps {
		at(i)
		r := PickResult{Label: s.Label, Action: "replaced"}
		u := offloadUnit{rows: s.Rows, result: LocalDeleteResult{Label: s.Label}}
		if pt.movie != nil {
			u.path, u.movieID = pt.version.FilePath, pt.movie.ID
		} else {
			u.seriesID = pt.show.ID
			if e, ok := c.episodeByID(*pt.show, s.Rows[0].ID); ok {
				u.path = e.FilePath
			}
		}
		var res debrid.OffloadResult
		var warns []string
		err := safego.Call(c.log, "debrid: manual pick (swap)", func() error {
			var err error
			res, warns, err = c.manualSwapFile(ctx, u, title, hash, &acq, hold)
			return err
		})
		if err != nil {
			r.Reason = offloadReason(err)
			c.log.Info("debrid: a manual pick left a file local", "path", u.path, "err", err)
		} else {
			r.Done, r.Bytes, r.Warnings = true, res.Freed, warns
			if res.Shared {
				r.Note = "No space freed yet: another copy (seeding) still uses it."
			}
		}
		sum.add(r)
	}
}

// manualSwapFile is one local file's Delete (Locally) onto the picked release, with the
// picker's gates. Any failure leaves the local file where and as it was. acq is the job's
// TorBox item (replaced when it had to be added again, and the new one held). It answers
// the warnings: a different cut, audio languages TorBox's copy doesn't have.
func (c *Coordinator) manualSwapFile(ctx context.Context, u offloadUnit, title, hash string, acq *debrid.Acquired, hold func(debrid.Acquired)) (debrid.OffloadResult, []string, error) {
	checked, err := os.Lstat(u.path)
	if err != nil || !checked.Mode().IsRegular() {
		return debrid.OffloadResult{}, nil, debrid.ErrNotLocal
	}
	t, err := c.equivTitleOfFor(ctx, u, true)
	if err != nil {
		return debrid.OffloadResult{}, nil, err
	}
	if c.binOff(u.path) {
		return debrid.OffloadResult{}, nil, ErrEquivNoBin
	}
	rec := debrid.EquivalentRecord{EquivalentRelease: debrid.EquivalentRelease{Hash: hash, Title: title}}
	debridStep("pick-checked")
	for try := 0; ; try++ {
		file, newPath, source, err := c.equivTargetFor(ctx, t, rec, acq.Item.Files, true)
		if err != nil {
			return debrid.OffloadResult{}, nil, err
		}
		var warns []string
		if le, re := localEdition(t.current.Release, u.path), releaseEdition(title, file.Name); le != re {
			warns = append(warns, "a different cut: "+editionWords(le, re))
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
			Equivalent: &debrid.EquivalentSwap{NewPath: newPath, Manual: true, Check: func(ctx context.Context, local, link string) ([]debrid.RowValues, error) {
				vals, lost, err := c.manualCheck(ctx, t, u, file, source, newPath, local, link)
				if len(lost) > 0 {
					warns = append(warns, "TorBox's copy has no "+langList(lost)+" audio")
				}
				return vals, err
			}},
		})
		if errors.Is(err, debrid.ErrItemRemoved) && try == 0 {
			again, aerr := c.debrid.Acquire(ctx, hash)
			if aerr != nil {
				return debrid.OffloadResult{}, nil, aerr
			}
			hold(again)
			c.debrid.Discard(*acq)
			*acq = again
			continue
		}
		if err != nil {
			return debrid.OffloadResult{}, nil, err
		}
		c.afterSwapRecord(ctx, t, u, rec, acq.Item, file, newPath, fmt.Sprintf(PickedLine, title))
		return res, warns, nil
	}
}

// manualCheck probes the local file and TorBox's copy (the link, at a temp name) with the
// picker's gates: both read by ffprobe, the local file has a video stream, the copy has one
// and runs within debrid.ManualRuntimeTolerance of the local file. Audio languages the copy
// lacks are answered as a warning, never a refusal.
func (c *Coordinator) manualCheck(ctx context.Context, t equivTitle, u offloadUnit, file debrid.File, source, newPath, local, link string) ([]debrid.RowValues, []string, error) {
	a, err := c.debrid.ProbeLayout(ctx, local)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: the local file can't be read (%v)", debrid.ErrProbe, err)
	}
	b, err := c.debrid.ProbeLayout(ctx, link)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", debrid.ErrProbe, err)
	}
	if !a.HasVideo() {
		return nil, nil, fmt.Errorf("%w: the local file has no video stream", debrid.ErrProbe)
	}
	if err := debrid.SameRuntime(a, b, debrid.ManualRuntimeTolerance); err != nil {
		return nil, nil, err
	}
	return c.equivRecordCols(t, u, file, source, newPath, link), lostByProbe(a.AudioLangs, b.AudioLangs), nil
}
