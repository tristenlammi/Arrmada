package automation

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/download"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/series"
)

// TorBox (debrid) for requests, Phase 3 of docs/roadmap/DEBRID.md.
//
// With the switch On (not Paused, not Off), a grab that would hand a release to the
// download client first asks TorBox whether a release the profile allows is cached. A
// cached one is added to the TorBox account, its files linked at their normal library
// paths and recorded by the normal import bookkeeping (the movie service's
// MarkImportedToAllowing, the series service's supersede, the imports and grabs tables,
// the outbox that tells requests, alerts and the media servers), so the title reads as
// imported at once. Anything else — not cached, a TorBox error or timeout, a release
// that isn't season-level for a show, keep_local, the Never policy — is the grab as it
// always was. No path here deletes or replaces a local file:
//   - a film track or episode whose current file is local is never sent to TorBox (an
//     upgrade of a local file downloads locally, as before);
//   - a link is only ever made where nothing is, or over a debrid link (LinkFile refuses
//     anything else).
//
// The grab row a TorBox pick records is closed at once ('seeded': nothing in a download
// client to seed or watch), so the stall check, the reconciler and seed clean-up never
// touch it. Its history line starts "From TorBox".

// FromTorBox starts the history line of a grab TorBox served.
const FromTorBox = "From TorBox"

// Bounds on the work before TorBox is even asked.
const (
	debridCandidates   = 10               // ranked releases offered to TorBox at most
	debridFetches      = 3                // .torrent files fetched to read a hash, per pick
	debridFetchTimeout = 10 * time.Second // each fetch
	maxTorrentFile     = 10 << 20         // a .torrent bigger than this isn't read
	debridTries        = 2                // cached picks tried before downloading as before
)

// SetDebrid wires TorBox into grabbing. nil (and the switch Off or Paused) is grabbing as
// it always was.
func (c *Coordinator) SetDebrid(d *debrid.Service) {
	c.debrid = d
	if d != nil {
		// Turning TorBox off by dropping its files records each one as gone the normal way.
		d.SetDropRecorder(c.debridDropped)
	}
}

// debridRequests reports whether new grabs may go to TorBox now.
func (c *Coordinator) debridRequests(ctx context.Context) bool {
	return c.debrid != nil && c.debrid.RequestsOn(ctx)
}

// debridHash is a release's info hash for TorBox: the magnet's btih, the indexer's own
// infohash field, or the hash of its .torrent, fetched (at most *fetches more times, each
// bounded). "" for a usenet release and one whose hash can't be read.
func (c *Coordinator) debridHash(ctx context.Context, rel indexer.Release, fetches *int) string {
	if rel.Transport == indexer.TransportUsenet || c.indexerTransport(ctx, rel.Indexer) == download.TransportUsenet {
		return ""
	}
	if h, err := download.InfoHashFromMagnet(rel.DownloadURL); err == nil {
		return h
	}
	if h := strings.ToLower(strings.TrimSpace(rel.InfoHash)); len(h) == 40 && download.ValidHash(h) {
		return h
	}
	if *fetches <= 0 || rel.DownloadURL == "" {
		return ""
	}
	fetch := c.fetchRelease
	if fetch == nil {
		if c.indexers == nil {
			return ""
		}
		fetch = c.indexers.Fetch
	}
	*fetches--
	fctx, cancel := context.WithTimeout(ctx, debridFetchTimeout)
	defer cancel()
	res, err := fetch(fctx, rel.Indexer, rel.DownloadURL)
	if err != nil {
		return ""
	}
	switch {
	case len(res.File) > 0 && len(res.File) <= maxTorrentFile:
		if h, err := download.InfoHashFromFile(res.File); err == nil {
			return h
		}
	case res.URL != "":
		if h, err := download.InfoHashFromMagnet(res.URL); err == nil {
			return h
		}
	}
	return ""
}

// debridOffer resolves the releases' hashes, best first, skipping usenet and the
// unreadable, for at most debridCandidates releases.
func (c *Coordinator) debridOffer(ctx context.Context, rels []indexer.Release) ([]debrid.Release, map[string]indexer.Release) {
	byKey := map[string]indexer.Release{}
	var out []debrid.Release
	fetches := debridFetches
	for _, rel := range rels {
		if len(out) >= debridCandidates {
			break
		}
		if _, dup := byKey[rel.Title]; dup {
			continue
		}
		h := c.debridHash(ctx, rel, &fetches)
		if h == "" {
			continue
		}
		byKey[rel.Title] = rel
		out = append(out, debrid.Release{Key: rel.Title, Hash: h, Size: rel.SizeBytes})
	}
	return out, byKey
}

// isLocalFile reports whether path is a file on local disk: something is there and it
// isn't a link into a TorBox mount. A recorded path with nothing at it isn't one.
func isLocalFile(path string) bool {
	if path == "" {
		return false
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return false
	} else if err != nil {
		return true // can't tell: treat it as local, so nothing replaces it
	}
	return !debridpath.IsLink(path)
}

// ---- Films ----

// debridMovie tries TorBox for film track v before decision's winner goes to the download
// client. It reports the release it took from TorBox, or ok false to grab as always.
// grabbed is the releases this pass took already (by download URL), for the film's other
// tracks: none of them is offered again.
func (c *Coordinator) debridMovie(ctx context.Context, m movies.Movie, v movies.Version, profile string, decision quality.Decision, byName map[string]indexer.Release, grabbed map[string]bool) (indexer.Release, bool) {
	if !c.debridRequests(ctx) || c.movies == nil || decision.Winner == nil {
		return indexer.Release{}, false
	}
	if c.debrid.KeepLocal(ctx, debrid.MediaMovie, m.ID) || c.bringBackMarkedVersion(ctx, m.ID, v) {
		return indexer.Release{}, false // kept local, or being brought back locally
	}
	policy := c.debrid.Policy(ctx, profile)
	if policy == debrid.PolicyNever {
		return indexer.Release{}, false
	}
	// The release Arrmada would pick first, then (Prefer cached) the rest that meet the
	// profile, best first.
	ranked := []indexer.Release{byName[decision.Winner.Candidate.Name]}
	if policy == debrid.PolicyPrefer {
		for _, ev := range decision.Eligible {
			if rel := byName[ev.Candidate.Name]; ev.Candidate.Name != decision.Winner.Candidate.Name && !grabbed[rel.DownloadURL] {
				ranked = append(ranked, rel)
			}
		}
	}
	return c.debridMovieFrom(ctx, m, v, profile, policy, ranked, grabbed)
}

// debridMovieUpgrade is debridMovie for an upgrade: only a track whose current file is
// served from TorBox may take its upgrade from TorBox (a link swap). A local file's
// upgrade downloads locally, as always.
func (c *Coordinator) debridMovieUpgrade(ctx context.Context, m movies.Movie, v movies.Version, profile string, winner indexer.Release) bool {
	if !c.debridRequests(ctx) || c.movies == nil || !v.HasFile {
		return false
	}
	kind, id := movieRow(m, v)
	if !c.debrid.RowServed(ctx, kind, id, v.FilePath) {
		return false
	}
	if c.debrid.KeepLocal(ctx, debrid.MediaMovie, m.ID) || c.bringBackMarkedVersion(ctx, m.ID, v) {
		return false
	}
	policy := c.debrid.Policy(ctx, profile)
	if policy == debrid.PolicyNever {
		return false
	}
	_, ok := c.debridMovieFrom(ctx, m, v, profile, debrid.PolicyBest, []indexer.Release{winner}, nil)
	return ok
}

// debridStepHook, when set (tests only), is called at each step of a film's pick, so a
// test can make one fail part way.
var debridStepHook func(step string)

func debridStep(step string) {
	if debridStepHook != nil {
		debridStepHook(step)
	}
}

// pickState is how far one TorBox pick got, so a panic part way can be undone: what was
// added, which links were made but not yet recorded, and whether a record already landed.
type pickState struct {
	acq      *debrid.Acquired
	pending  []debrid.UnlinkRequest // film: a link made, its record not written yet
	season   *seasonStep            // show: the file being linked
	recorded bool                   // a film's record, or at least one episode's, landed
	took     indexer.Release
}

// seasonStep is one season file's links in progress.
type seasonStep struct {
	target string
	done   []linkedEpisode
	placed map[int64]bool
}

type linkedEpisode struct {
	ref  series.EpisodeRef
	id   int64
	link debrid.LinkResult
}

func (st *pickState) setAcq(a debrid.Acquired) { st.acq = &a }

// debridRecover turns a panic on the TorBox path into the grab going on the usual way,
// with the coordinator still running. What the pick had done is undone on a best-effort
// basis: links made but not recorded are taken back, and an item it added is removed.
// When a record had already landed the title is served from TorBox: ok is true, so it
// isn't grabbed a second time.
func (c *Coordinator) debridRecover(ctx context.Context, what string, st *pickState, took *indexer.Release, ok *bool) {
	r := recover()
	if r == nil {
		return
	}
	c.log.Error("debrid: the TorBox path failed; tidying up", "title", what, "panic", fmt.Sprint(r))
	func() {
		defer func() {
			if r2 := recover(); r2 != nil {
				c.log.Error("debrid: tidying up after a failed TorBox pick failed too", "title", what, "panic", fmt.Sprint(r2))
			}
		}()
		for _, u := range st.pending {
			c.debrid.Unlink(ctx, u)
		}
		if sp := st.season; sp != nil {
			var left []linkedEpisode
			for _, d := range sp.done {
				if !sp.placed[d.id] {
					left = append(left, d)
				}
			}
			c.undoSeasonRows(ctx, sp.target, left, sp.done, len(sp.placed) > 0)
		}
		if !st.recorded && st.acq != nil {
			c.debrid.Discard(*st.acq)
		}
	}()
	*ok = st.recorded
	if st.recorded {
		*took = st.took
	}
}

func movieRow(m movies.Movie, v movies.Version) (debrid.RowKind, int64) {
	if v.IsDefault || v.ID == 0 {
		return debrid.RowMovie, m.ID
	}
	return debrid.RowVersion, v.ID
}

// debridMovieFrom offers ranked to TorBox for film track v. skip holds the info hashes
// ("btih:<hash>") this pass already took for the film's other tracks; none is offered.
// The release it took comes back with its InfoHash set.
func (c *Coordinator) debridMovieFrom(ctx context.Context, m movies.Movie, v movies.Version, profile string, policy debrid.Policy, ranked []indexer.Release, skip map[string]bool) (took indexer.Release, ok bool) {
	st := &pickState{}
	defer c.debridRecover(ctx, m.Title, st, &took, &ok)
	// The current file must not be local: an upgrade of a local file never goes to TorBox.
	if v.HasFile && isLocalFile(v.FilePath) {
		return took, false
	}
	all, byKey := c.debridOffer(ctx, ranked)
	var offer []debrid.Release
	for _, o := range all {
		if !skip[hashKey(o.Hash)] {
			offer = append(offer, o)
		}
	}
	if len(offer) == 0 {
		return took, false
	}
	picks, err := c.debrid.PickCached(ctx, policy, offer)
	if err != nil {
		c.log.Info("debrid: not using TorBox for this grab", "movie", m.Title, "err", err)
		return took, false
	}
	for i, p := range picks {
		if i >= debridTries {
			break
		}
		rel := byKey[p.Key]
		rel.InfoHash = p.Hash
		*st = pickState{}
		if err := c.importDebridMovie(ctx, st, m, v, profile, rel, p); err != nil {
			c.log.Info("debrid: TorBox pick not used; downloading as usual", "movie", m.Title, "release", rel.Title, "err", err)
			continue
		}
		return rel, true
	}
	return took, false
}

// hashKey is the key a grab pass marks a taken info hash under, beside download URLs.
func hashKey(h string) string { return "btih:" + strings.ToLower(h) }

// errNotForTorBox is a pick that can't be used, found before anything was added.
var errNotForTorBox = errors.New("not for TorBox")

// movieVideo is the film's file in a torrent: its largest video that isn't a sample.
func movieVideo(files []debrid.File) (debrid.File, bool) {
	var best debrid.File
	found := false
	for _, f := range files {
		if library.ListedEpisodeVideo(f.Name, f.Size) && (!found || f.Size > best.Size) {
			best, found = f, true
		}
	}
	return best, found
}

// importDebridMovie adds a cached release to the account, links its video at the track's
// library path and records it as the track's import. Any failure undoes what it did and
// returns an error (the caller grabs as always).
func (c *Coordinator) importDebridMovie(ctx context.Context, st *pickState, m movies.Movie, v movies.Version, profile string, rel indexer.Release, p debrid.Pick) error {
	kind, rowID := movieRow(m, v)
	// Name it before adding anything, from the cached torrent's own file list when TorBox
	// gave one, so a target with something local at it is found before the account is.
	if f, ok := movieVideo(cachedFiles(p.Cached)); ok {
		if _, target, err := c.movies.ImportTarget(ctx, m.ID, v.ID, f.Name); err != nil {
			return err
		} else if isLocalFile(target) {
			return fmt.Errorf("%w: a local file is at %s", errNotForTorBox, target)
		}
	}
	acq, err := c.debrid.Acquire(ctx, p.Hash)
	if err != nil {
		return err
	}
	st.setAcq(acq)
	debridStep("acquired")
	file, ok := movieVideo(acq.Item.Files)
	if !ok {
		c.debrid.Discard(acq)
		return fmt.Errorf("%w: no video in the torrent", errNotForTorBox)
	}
	_, target, err := c.movies.ImportTarget(ctx, m.ID, v.ID, file.Name)
	if err != nil {
		c.debrid.Discard(acq)
		return err
	}
	link, acq, err := c.linkDebrid(ctx, st, debrid.LinkRequest{Kind: kind, ID: rowID, LibraryPath: target, File: file}, acq)
	st.setAcq(acq)
	if err != nil {
		c.debrid.Discard(acq)
		return err
	}
	// A failed record puts everything back: the link (removed, or pointed back where it
	// was), the row's record, and the item, removed from the account only if Arrmada added
	// it.
	back := debrid.UnlinkRequest{Kind: kind, ID: rowID, LibraryPath: target, Target: link.Target,
		FileID: link.FileID, Previous: link.Previous, PrevFileID: link.PrevFileID}
	st.pending = []debrid.UnlinkRequest{back}
	debridStep("film-linked")
	undo := func() {
		st.pending = nil
		c.debrid.Unlink(ctx, back)
		c.debrid.Discard(acq)
	}
	// Again, right before the record: the track must still be there (a track removed
	// meanwhile would have MarkImported route the file to another one by resolution, whose
	// file this never looked at), and its file must still not be local (an import could
	// have landed). MarkImported recycles a replaced file; only a TorBox link may be
	// replaced here.
	versions, verr := c.movies.VersionRows(ctx, m.ID)
	if verr != nil {
		undo()
		return verr
	}
	found := false
	for _, o := range versions {
		if o.ID != v.ID {
			continue
		}
		found = true
		if o.HasFile && o.FilePath != target && isLocalFile(o.FilePath) {
			undo()
			return fmt.Errorf("%w: the track has a local file now", errNotForTorBox)
		}
	}
	if !found {
		undo()
		return fmt.Errorf("%w: the film's track %d is gone", errNotForTorBox, v.ID)
	}
	rec := library.ImportRecord{Hash: p.Hash, TargetPath: target, Title: m.Title, Year: m.Year, SizeBytes: file.Size,
		ReleaseName: rel.Title, MovieID: m.ID, VersionID: v.ID}
	if err := c.movies.MarkImportedToAllowing(ctx, m.ID, v.ID, target, rel.Title, false, c.movieReplaceJudge(ctx, m, rec)); err != nil {
		undo()
		return err
	}
	st.pending, st.recorded, st.took = nil, true, rel
	debridStep("film-recorded")
	// An upgrade that renamed: the old link was removed by MarkImported; make sure the
	// track is still recorded as served by the new file.
	c.ensureDebridRecord(ctx, debrid.LinkRequest{Kind: kind, ID: rowID, LibraryPath: target, Item: acq.Item, File: file, Reused: !acq.Added}, link.FileID)

	c.clearRemovedImport(ctx, p.Hash)
	replaces := ""
	if v.HasFile {
		replaces = v.FilePath
	}
	c.recordGrabReplacing(ctx, m.ID, v.ID, rel.Title, rel.Indexer, profile, c.quality.StallMinutes(ctx, profile), p.Hash, replaces)
	c.closeDebridGrab(ctx, p.Hash)
	c.recordDebridImport(ctx, rec, acq.Item, file)
	detail := FromTorBox + ": " + rel.Title + " · " + rel.Indexer
	if !v.IsDefault {
		detail += " → " + v.Label
	}
	c.movies.AddEvent(ctx, m.ID, "grabbed", detail)
	c.bus.Publish("release.grabbed", map[string]any{"title": rel.Title, "indexer": rel.Indexer, "network": string(download.TransportTorrent), "media_type": "movie", "source": "torbox"})
	c.bus.Publish("download.imported", map[string]any{"title": m.Title, "year": m.Year, "target": target, "name": rel.Title,
		"hash": p.Hash, "movie_id": m.ID, "version_id": v.ID, "source": "torbox"})
	c.log.Info("debrid: served from TorBox", "movie", m.Title, "release", rel.Title, "path", target, "torrent_id", acq.Item.ID)
	return nil
}

// linkDebrid links one TorBox file, adding the torrent again once when Arrmada is removing
// the item it was in (debrid.ErrItemRemoved). It answers the item linked (the new one
// after a re-add).
//
// st, when given, learns of the re-added item at once, so a panic before this returns still
// discards it (debridRecover).
func (c *Coordinator) linkDebrid(ctx context.Context, st *pickState, req debrid.LinkRequest, acq debrid.Acquired) (debrid.LinkResult, debrid.Acquired, error) {
	req.Item, req.Reused = acq.Item, !acq.Added
	res, err := c.debrid.LinkFile(ctx, req)
	if !errors.Is(err, debrid.ErrItemRemoved) {
		return res, acq, err
	}
	again, aerr := c.debrid.Acquire(ctx, acq.Item.Hash)
	if aerr != nil {
		return res, acq, aerr
	}
	if st != nil {
		st.setAcq(again)
	}
	debridStep("readded")
	f, ok := sameFile(again.Item.Files, req.File)
	if !ok {
		c.debrid.Discard(again)
		return res, acq, fmt.Errorf("%w: the re-added torrent lists other files", errNotForTorBox)
	}
	req.Item, req.File, req.Reused = again.Item, f, !again.Added
	res, err = c.debrid.LinkFile(ctx, req)
	return res, again, err
}

// sameFile is want's twin among files: the same name, else the same base name and size.
func sameFile(files []debrid.File, want debrid.File) (debrid.File, bool) {
	for _, f := range files {
		if f.Name == want.Name {
			return f, true
		}
	}
	for _, f := range files {
		if filepath.Base(f.Name) == filepath.Base(want.Name) && f.Size == want.Size {
			return f, true
		}
	}
	return debrid.File{}, false
}

// ensureDebridRecord links req again when the row's record no longer says it's served by
// fileID (the hook of an old link removed in an upgrade can't always tell its file from
// the new one). The link itself is already in place, so this only records it.
func (c *Coordinator) ensureDebridRecord(ctx context.Context, req debrid.LinkRequest, fileID int64) {
	table := map[debrid.RowKind]string{debrid.RowMovie: "movies", debrid.RowVersion: "movie_versions", debrid.RowEpisode: "episodes"}[req.Kind]
	if table == "" {
		return
	}
	var source string
	var id int64
	if err := c.db.QueryRowContext(ctx, `SELECT source, debrid_file_id FROM `+table+` WHERE id = ?`, req.ID).Scan(&source, &id); err != nil {
		return
	}
	if source == "debrid" && id == fileID {
		return
	}
	if _, err := c.debrid.LinkFile(ctx, req); err != nil {
		c.log.Warn("debrid: couldn't record a TorBox link again", "path", req.LibraryPath, "err", err)
	}
}

// closeDebridGrab closes the grab a TorBox pick recorded: there's nothing in a download
// client to watch, seed or remove.
func (c *Coordinator) closeDebridGrab(ctx context.Context, hash string) {
	defer c.grabsChanged()
	now := c.clock().UnixMilli()
	if _, err := c.db.ExecContext(ctx, `UPDATE grabs SET status = ?, seed_enabled = 0, phase = ?, progress = 1, completed_at = ?
		WHERE id = (SELECT id FROM grabs WHERE lower(info_hash) = lower(?) ORDER BY id DESC LIMIT 1)`,
		grabStatusSeeded, phaseComplete, now, hash); err != nil {
		c.log.Warn("debrid: couldn't close the TorBox grab", "err", err)
	}
}

// recordDebridImport is the imports row a download's import writes, for a TorBox file: the
// exact-cache check and Files imported read it.
func (c *Coordinator) recordDebridImport(ctx context.Context, rec library.ImportRecord, it debrid.Item, f debrid.File) {
	src := "TorBox: " + it.ID + "/" + f.Name
	if _, err := c.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO imports (download_hash, source_path, target_path, title, size_bytes, release_name, year, attach_state, movie_id, version_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Hash, src, rec.TargetPath, rec.Title, rec.SizeBytes, rec.ReleaseName, rec.Year, library.AttachStateAttached, rec.MovieID, rec.VersionID); err != nil {
		c.log.Warn("debrid: couldn't record the import", "err", err)
	}
}

// ---- Series ----

// seasonLevel reports whether a release is a whole season or more: the only shape a show
// takes from TorBox.
func seasonLevel(r parser.Release) bool {
	return len(r.Episodes) == 0 && len(r.AbsoluteEpisodes) == 0 && (r.Complete || len(r.Seasons) > 0)
}

// sameSeasons reports whether two season-level releases cover the same seasons.
func sameSeasons(a, b parser.Release) bool {
	if a.Complete || b.Complete {
		return a.Complete == b.Complete
	}
	x, y := append([]int(nil), a.Seasons...), append([]int(nil), b.Seasons...)
	sort.Ints(x)
	sort.Ints(y)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// debridSeason tries TorBox for a season-level release the plan chose for show s (alts:
// the other releases that meet the profile, best first). It reports the release taken.
func (c *Coordinator) debridSeason(ctx context.Context, s series.Series, profile string, rel indexer.Release, alts []indexer.Release, upgrade bool) (took indexer.Release, ok bool) {
	st := &pickState{}
	defer c.debridRecover(ctx, s.Title, st, &took, &ok)
	if !c.debridRequests(ctx) || c.series == nil {
		return indexer.Release{}, false
	}
	pr := parser.Parse(rel.Title)
	if !seasonLevel(pr) || c.debrid.KeepLocal(ctx, debrid.MediaSeries, s.ID) || c.seasonsBringingBack(ctx, s, pr.Complete, pr.Seasons) {
		return indexer.Release{}, false // kept local, or a season with episodes being brought back locally
	}
	policy := c.debrid.Policy(ctx, profile)
	if policy == debrid.PolicyNever {
		return indexer.Release{}, false
	}
	ranked := []indexer.Release{rel}
	if policy == debrid.PolicyPrefer && !upgrade {
		for _, a := range alts {
			if a.Title != rel.Title && seasonLevel(parser.Parse(a.Title)) && sameSeasons(pr, parser.Parse(a.Title)) {
				ranked = append(ranked, a)
			}
		}
	}
	if upgrade {
		policy = debrid.PolicyBest
	}
	offer, byKey := c.debridOffer(ctx, ranked)
	if len(offer) == 0 {
		return indexer.Release{}, false
	}
	picks, err := c.debrid.PickCached(ctx, policy, offer)
	if err != nil {
		c.log.Info("debrid: not using TorBox for this grab", "series", s.Title, "err", err)
		return indexer.Release{}, false
	}
	for i, p := range picks {
		if i >= debridTries {
			break
		}
		got := byKey[p.Key]
		*st = pickState{took: got}
		n, err := c.importDebridSeason(ctx, st, s, profile, got, p)
		if err != nil || n == 0 {
			c.log.Info("debrid: TorBox pick not used; downloading as usual", "series", s.Title, "release", got.Title, "err", err)
			continue
		}
		return got, true
	}
	return indexer.Release{}, false
}

// seasonFile is one video of a cached season and where it goes.
type seasonFile struct {
	name    string
	size    int64
	rel     parser.Release
	source  string // the name carrying the quality tags (the file's, else the release's)
	wanted  []series.EpisodeRef
	escapes []series.EpisodeRef
}

// planSeason maps a cached torrent's files to the show's episodes the way an import does
// (alias numbering, the series resolver, episode titles, the quality gate). It fails with
// errNotForTorBox when TorBox mustn't take it: an episode the gate wants already has a
// local file (that upgrade downloads locally), the files disagree on their episodes, or
// the release split episodes into parts.
func (c *Coordinator) planSeason(ctx context.Context, s series.Series, releaseName string, files []debrid.File) ([]seasonFile, error) {
	release := parser.Parse(releaseName)
	var resolved []resolvedVideo
	var plan []seasonFile
	for _, f := range files {
		if !library.ListedEpisodeVideo(f.Name, f.Size) {
			continue
		}
		base := filepath.Base(filepath.FromSlash(f.Name))
		rel := inheritQuality(parser.Parse(base), release)
		refs, ok := c.series.AliasEpisodes(ctx, s.ID, rel)
		if !ok {
			refs = c.series.ResolveEpisodes(ctx, s.ID, rel)
		}
		if len(refs) == 0 {
			continue
		}
		numbered := refs
		refs = c.correctRefsByTitle(ctx, s, base, refs)
		known := refs[:0:0]
		for _, r := range refs {
			if c.series.EpisodeExists(ctx, s.ID, r.Season, r.Episode) {
				known = append(known, r)
			}
		}
		if len(known) == 0 {
			continue
		}
		resolved = append(resolved, resolvedVideo{v: library.FoundVideo{Path: base, Size: f.Size}, rel: rel, refs: known, numbered: numbered, byTitle: !sameRefs(refs, numbered)})
		sf := seasonFile{name: f.Name, size: f.Size, rel: rel, source: base}
		if parser.Parse(base).StatedResolution() == "" && release.StatedResolution() != "" {
			sf.source = releaseName
		}
		for _, r := range known {
			want, escape := c.episodeGate(ctx, s, r.Season, r.Episode, rel, sf.source, f.Size, len(known))
			if !want {
				continue
			}
			if c.episodeHasLocalFile(ctx, s.ID, r.Season, r.Episode) {
				return nil, fmt.Errorf("%w: S%02dE%02d has a local file (its upgrade downloads locally)", errNotForTorBox, r.Season, r.Episode)
			}
			sf.wanted = append(sf.wanted, r)
			if escape {
				sf.escapes = append(sf.escapes, r)
			}
		}
		if len(sf.wanted) > 0 {
			plan = append(plan, sf)
		}
	}
	if conflict := c.titleConflict(ctx, s, resolved); conflict != "" {
		return nil, fmt.Errorf("%w: %s", errNotForTorBox, conflict)
	}
	if !s.IsAnime() {
		titles := func(season int) map[int]string { return c.series.SeasonEpisodeTitles(ctx, s.ID, season) }
		if groups := findSplitParts(resolved, titles); len(groups) > 0 {
			return nil, fmt.Errorf("%w: the release splits episodes into parts", errNotForTorBox)
		}
	}
	if len(plan) == 0 {
		return nil, fmt.Errorf("%w: no episode wants a file from it", errNotForTorBox)
	}
	return plan, nil
}

// episodeHasLocalFile reports whether an episode's recorded file is a local file.
func (c *Coordinator) episodeHasLocalFile(ctx context.Context, seriesID int64, season, episode int) bool {
	var hasFile int
	var path string
	err := c.db.QueryRowContext(ctx, `SELECT has_file, file_path FROM episodes WHERE series_id = ? AND season_number = ? AND episode_number = ?`,
		seriesID, season, episode).Scan(&hasFile, &path)
	if err != nil {
		return true // unreadable: never replace on a guess
	}
	return hasFile == 1 && isLocalFile(path)
}

func (c *Coordinator) episodeRowID(ctx context.Context, seriesID int64, season, episode int) (int64, error) {
	var id int64
	err := c.db.QueryRowContext(ctx, `SELECT id FROM episodes WHERE series_id = ? AND season_number = ? AND episode_number = ?`,
		seriesID, season, episode).Scan(&id)
	return id, err
}

// cachedFiles is a cached torrent's file list as files (no ids yet).
func cachedFiles(cd debrid.Cached) []debrid.File {
	out := make([]debrid.File, 0, len(cd.Files))
	for _, f := range cd.Files {
		out = append(out, debrid.File{Name: f.Name, Size: f.Size})
	}
	return out
}

// importDebridSeason adds a cached season to the account and links each file the plan
// wants at its library path, recording each episode as an import does. It answers how
// many episodes it placed; 0 with nothing left behind when none could be.
func (c *Coordinator) importDebridSeason(ctx context.Context, st *pickState, s series.Series, profile string, rel indexer.Release, p debrid.Pick) (int, error) {
	// Planned from TorBox's cached file list before anything is added, when it gave one.
	var plan []seasonFile
	if len(p.Cached.Files) > 0 {
		var err error
		if plan, err = c.planSeason(ctx, s, rel.Title, cachedFiles(p.Cached)); err != nil {
			return 0, err
		}
	}
	imp, folder, err := c.seriesImportPlacement(ctx, s)
	if err != nil {
		return 0, err
	}
	acq, err := c.debrid.Acquire(ctx, p.Hash)
	if err != nil {
		return 0, err
	}
	st.setAcq(acq)
	if plan == nil {
		if plan, err = c.planSeason(ctx, s, rel.Title, acq.Item.Files); err != nil {
			c.debrid.Discard(acq)
			return 0, err
		}
	}
	var placed []series.EpisodeRef
	var placedBytes int64
	for _, sf := range plan {
		file, ok := sameFile(acq.Item.Files, debrid.File{Name: sf.name, Size: sf.size})
		if !ok {
			continue
		}
		got, nacq := c.linkSeasonFile(ctx, st, s, imp, folder, sf, file, acq)
		acq = nacq
		st.setAcq(acq)
		if len(got) > 0 {
			placed = append(placed, got...)
			placedBytes += file.Size
		}
	}
	if len(placed) == 0 {
		c.debrid.Discard(acq)
		return 0, fmt.Errorf("%w: no file could be linked", errNotForTorBox)
	}
	c.clearRemovedImport(ctx, p.Hash)
	c.recordSeriesGrab(withReleasePublished(ctx, rel.PublishedAt), s.ID, rel.Title, rel.Indexer, profile, p.Hash)
	c.closeDebridGrab(ctx, p.Hash)
	c.recordImportedHash(ctx, p.Hash, rel.Title, placedBytes)
	c.series.AddEvent(ctx, s.ID, "grabbed", FromTorBox+": "+rel.Title+" · "+rel.Indexer)
	c.series.AddEvent(ctx, s.ID, "imported", fmt.Sprintf("Imported %d episode%s from TorBox: %s", len(placed), plural(len(placed)), rel.Title))
	c.seriesImported(ctx, s.ID, placed)
	c.bus.Publish("release.grabbed", map[string]any{"title": rel.Title, "indexer": rel.Indexer, "network": string(download.TransportTorrent), "media_type": "series", "source": "torbox"})
	c.bus.Publish("series.imported", map[string]any{
		"title": s.Shown(), "id": s.ID, "count": len(placed), "year": s.Year, "tmdb_id": s.TMDBID,
		"episodes": episodeLabels(placed), "release": rel.Title, "size_bytes": placedBytes, "source": "torbox",
	})
	c.log.Info("debrid: served from TorBox", "series", s.Title, "release", rel.Title, "episodes", len(placed), "torrent_id", acq.Item.ID)
	return len(placed), nil
}

// linkSeasonFile links one file at its first wanted episode's library path and records
// every episode it's wanted for. A link whose record fails is taken back.
func (c *Coordinator) linkSeasonFile(ctx context.Context, st *pickState, s series.Series, imp *library.Importer, folder string, sf seasonFile, file debrid.File, acq debrid.Acquired) ([]series.EpisodeRef, debrid.Acquired) {
	first := sf.wanted[0]
	target, err := imp.EpisodeImportTarget(folder, s.Title, s.Year, first.Season, first.Episode, sf.rel, filepath.Ext(file.Name))
	if err != nil {
		c.log.Warn("debrid: no library path for a TorBox file", "series", s.Title, "file", file.Name, "err", err)
		return nil, acq
	}
	step := &seasonStep{target: target, placed: map[int64]bool{}}
	st.season = step
	// Cleared on the normal return only: a deferred clear would run while a panic unwinds,
	// before debridRecover reads it, and the links made would be left behind.
	for _, w := range sf.wanted {
		if c.episodeHasLocalFile(ctx, s.ID, w.Season, w.Episode) {
			continue // a local file landed meanwhile: it stays
		}
		id, err := c.episodeRowID(ctx, s.ID, w.Season, w.Episode)
		if err != nil {
			continue
		}
		var res debrid.LinkResult
		res, acq, err = c.linkDebrid(ctx, st, debrid.LinkRequest{Kind: debrid.RowEpisode, ID: id, LibraryPath: target, File: file}, acq)
		st.setAcq(acq)
		if err != nil {
			c.log.Info("debrid: couldn't link a TorBox file", "series", s.Title, "path", target, "err", err)
			continue
		}
		step.done = append(step.done, linkedEpisode{ref: w, id: id, link: res})
		debridStep("season-linked")
	}
	var placed []series.EpisodeRef
	var failed []linkedEpisode
	for _, d := range step.done {
		escape := false
		for _, e := range sf.escapes {
			if e == d.ref {
				escape = true
			}
		}
		if err := c.series.SupersedeEpisodeFileEscaping(ctx, s.ID, d.ref.Season, d.ref.Episode, target, file.Size, sf.source, escape); err != nil {
			c.log.Warn("debrid: couldn't record a TorBox episode", "series", s.Title, "episode", fmt.Sprintf("S%02dE%02d", d.ref.Season, d.ref.Episode), "err", err)
			failed = append(failed, d)
			continue
		}
		step.placed[d.id] = true
		st.recorded = true
		c.ensureDebridRecord(ctx, debrid.LinkRequest{Kind: debrid.RowEpisode, ID: d.id, LibraryPath: target, Item: acq.Item, File: file, Reused: !acq.Added}, d.link.FileID)
		placed = append(placed, d.ref)
	}
	c.undoSeasonRows(ctx, target, failed, step.done, len(placed) > 0)
	st.season = nil
	return placed, acq
}

// undoSeasonRows puts back the episodes linked at target whose record failed, so each
// row's record matches what's at its path:
//   - another episode was placed with the link (it stays on the new file): a row whose
//     recorded file is at target keeps the new record, since the link there serves the
//     new file; any other row gets its old record back (its own path wasn't touched);
//   - none was: the link is put back (removed when it was new, pointed back when it
//     replaced an earlier TorBox link at that path) along with the first row's record,
//     and every other row gets its old record back.
func (c *Coordinator) undoSeasonRows(ctx context.Context, target string, failed, done []linkedEpisode, linkStays bool) {
	for _, d := range failed {
		u := debrid.UnlinkRequest{Kind: debrid.RowEpisode, ID: d.id, LibraryPath: target, FileID: d.link.FileID, PrevFileID: d.link.PrevFileID}
		if linkStays {
			var path string
			if err := c.db.QueryRowContext(ctx, `SELECT file_path FROM episodes WHERE id = ?`, d.id).Scan(&path); err != nil || path == target {
				continue
			}
		} else if len(done) > 0 && d.id == done[0].id {
			u.Target, u.Previous = d.link.Target, d.link.Previous
		}
		c.debrid.Unlink(ctx, u)
	}
}

// ---- Equivalents (the indicator's 🟡) ----

// DebridEquivalents finds, for one film or show, the film tracks or episodes with a file
// that a cached release meeting the profile would serve (debrid.EquivalentFinder). It
// searches the indexers once, so it runs only when someone checks a title.
func (c *Coordinator) DebridEquivalents(ctx context.Context, media string, id int64) ([]debrid.EquivalentRow, error) {
	if c.debrid == nil {
		return nil, nil
	}
	switch media {
	case debrid.MediaMovie:
		return c.movieEquivalents(ctx, id)
	case debrid.MediaSeries:
		return c.seriesEquivalents(ctx, id)
	}
	return nil, nil
}

func (c *Coordinator) movieEquivalents(ctx context.Context, id int64) ([]debrid.EquivalentRow, error) {
	if c.movies == nil {
		return nil, nil
	}
	m, err := c.movies.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	versions, err := c.movies.VersionRows(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	var have []movies.Version
	for _, v := range versions {
		if v.HasFile && v.FilePath != "" {
			have = append(have, v)
		}
	}
	if len(have) == 0 {
		return nil, nil
	}
	keys := c.movieKeys(ctx, m)
	result, err := c.searchMovie(ctx, m, keys)
	if err != nil {
		return nil, err
	}
	byName, cands, err := c.candidatesFrom(ctx, m.ID, matchingMovieReleases(m, keys, result.Releases))
	if err != nil {
		return nil, err
	}
	type track struct {
		row    debrid.EquivalentRow
		hashes []string
	}
	var tracks []track
	var all []string
	for _, v := range have {
		profile := c.effectiveProfile(ctx, v.QualityProfile, quality.MediaMovie)
		decision := c.quality.Decide(ctx, profile, tagMovie(editionFilter(nil, cands, v, versions), m))
		var rels []indexer.Release
		for _, ev := range decision.Eligible {
			rels = append(rels, byName[ev.Candidate.Name])
		}
		offer, _ := c.debridOffer(ctx, rels)
		kind, rid := movieRow(m, v)
		t := track{row: debrid.EquivalentRow{Kind: kind, ID: rid}}
		for _, o := range offer {
			t.hashes = append(t.hashes, o.Hash)
		}
		all = append(all, t.hashes...)
		tracks = append(tracks, t)
	}
	if len(all) == 0 {
		return nil, nil
	}
	cached, err := c.debrid.CachedAmong(ctx, all)
	if err != nil {
		return nil, err
	}
	var out []debrid.EquivalentRow
	for _, t := range tracks {
		for _, h := range t.hashes {
			if _, ok := cached[h]; ok {
				out = append(out, t.row)
				break
			}
		}
	}
	return out, nil
}

func (c *Coordinator) seriesEquivalents(ctx context.Context, id int64) ([]debrid.EquivalentRow, error) {
	if c.series == nil {
		return nil, nil
	}
	s, err := c.series.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	seasons := map[int]bool{}
	for _, sn := range s.Seasons {
		for _, e := range sn.Episodes {
			if e.HasFile && e.FilePath != "" && sn.SeasonNumber > 0 {
				seasons[sn.SeasonNumber] = true
			}
		}
	}
	if len(seasons) == 0 {
		return nil, nil
	}
	title := indexerQuery(s.Title)
	res, err := c.search(ctx, seriesQuery(s, title, 100))
	if err != nil {
		return nil, err
	}
	releases := c.searchSeasons(ctx, s, title, sortedSeasons(seasons), res.Releases)
	blocked, err := c.blockedSetSeries(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	fit := c.seriesFit(ctx)
	rts := newRuntimeIndex(s)
	byName := map[string]indexer.Release{}
	var cands []quality.Candidate
	for _, rel := range c.networks(ctx).usable(ctx, releases) {
		if blocked[normTitle(rel.Title)] || !searchTitleMatches(fit, rel.Title, s) || !seasonLevel(parser.Parse(rel.Title)) {
			continue
		}
		byName[rel.Title] = rel
		cands = append(cands, c.newSeriesCandidate(ctx, s, rts, rel))
	}
	profile := c.effectiveProfile(ctx, s.QualityProfile, quality.MediaSeries)
	decision := c.quality.Decide(ctx, profile, cands)
	var rels []indexer.Release
	for _, ev := range decision.Eligible {
		rels = append(rels, byName[ev.Candidate.Name])
	}
	offer, byKey := c.debridOffer(ctx, rels)
	if len(offer) == 0 {
		return nil, nil
	}
	hashes := make([]string, 0, len(offer))
	for _, o := range offer {
		hashes = append(hashes, o.Hash)
	}
	cached, err := c.debrid.CachedAmong(ctx, hashes)
	if err != nil {
		return nil, err
	}
	covered := map[int]bool{}
	for _, o := range offer {
		if _, ok := cached[o.Hash]; !ok {
			continue
		}
		pr := parser.Parse(byKey[o.Key].Title)
		if pr.Complete {
			for sn := range seasons {
				covered[sn] = true
			}
		}
		for _, sn := range pr.Seasons {
			covered[sn] = true
		}
	}
	var out []debrid.EquivalentRow
	for _, sn := range s.Seasons {
		if !covered[sn.SeasonNumber] {
			continue
		}
		for _, e := range sn.Episodes {
			if e.HasFile && e.FilePath != "" {
				out = append(out, debrid.EquivalentRow{Kind: debrid.RowEpisode, ID: e.ID})
			}
		}
	}
	return out, nil
}
