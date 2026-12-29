package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/download"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/jobs"
	"github.com/tristenlammi/arrmada/internal/libfolders"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/quality"
)

// handleListMovies is the library list: every movie as a slim summary (movies.MovieSummary
// — no cast, overview or file paths) with its live download, joined in one pass.
// ?full=1 answers full Movie rows instead, for a caller that needs them.
func (a *api) handleListMovies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	full := r.URL.Query().Get("full") == "1"
	var (
		summaries []movies.MovieSummary
		list      []movies.Movie
		err       error
	)
	if full {
		list, err = a.deps.Movies.List(ctx)
	} else {
		summaries, err = a.deps.Movies.ListSummaries(ctx)
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not list movies")
		return
	}
	if list == nil {
		list = []movies.Movie{}
	}
	// Attach live download progress so the grid can show an indicator — an upgrade's or an
	// extra version's too. When the client can't be read, the grid says the status is
	// unknown rather than "Wanted".
	snap, queueKnown, _ := a.queueSnapshot(ctx)
	// Joined through the acquisition record by info hash: one query and one pass, and a
	// torrent named nothing like the film still shows on its poster.
	var acqs map[int64][]automation.Acquisition
	if a.deps.Automation != nil && len(snap.Items) > 0 {
		acqs, _ = a.deps.Automation.ActiveByItem(ctx, automation.AttemptMovie)
	}
	qi := newQueueIndex(snap.Items)
	var stale []int64
	for i := range summaries {
		s := &summaries[i]
		if len(acqs[s.ID]) > 0 {
			s.Download = movieDownloadOf(acqs[s.ID], qi, a.versionLabeler(ctx, s.ID))
		}
		if s.MediaStale() {
			stale = append(stale, s.ID)
		}
	}
	for i := range list {
		if len(acqs[list[i].ID]) > 0 {
			list[i].Download = movieDownloadOf(acqs[list[i].ID], qi, a.versionLabeler(ctx, list[i].ID))
		}
		if list[i].MediaStale() {
			stale = append(stale, list[i].ID)
		}
	}
	// Backfill media info cached before it existed or by an older probe: one job for the
	// lot, not a goroutine per movie on every 4-second poll. Single-flight makes repeat
	// polls free while it runs, and a movie it already tried waits an hour before the
	// next attempt (a file ffprobe can't read stays stale).
	if pending := a.deps.Movies.StaleMediaPending(stale); len(pending) > 0 {
		_, _, _ = a.submit(r, jobs.Spec{Kind: "movie.media-backfill", Target: "all", Class: "movie.media-backfill", Timeout: 10 * time.Minute,
			Fn: func(ctx context.Context, p *jobs.Progress) (any, error) {
				n := a.deps.Movies.BackfillStaleMedia(ctx, pending)
				p.SetMessage(fmt.Sprintf("Read media info for %d movies", n))
				return map[string]int{"movies": n}, nil
			}})
	}
	var out any = summaries
	if full {
		out = list
	}
	a.writeJSON(w, http.StatusOK, map[string]any{
		"movies":             out,
		"metadata_available": a.deps.Movies.MetadataAvailable(),
		"client_health":      queueHealth{OK: queueKnown},
	})
}

func (a *api) handleLookupMovies(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		a.writeError(w, http.StatusBadRequest, "missing ?q= query")
		return
	}
	if !a.deps.Movies.MetadataAvailable() {
		a.writeError(w, http.StatusBadRequest, "movie metadata isn't configured — add a TMDB key in Settings → Connections (free from themoviedb.org)")
		return
	}
	// Each hit says whether the film is already in the library (and its id), so the Add
	// dialog links to it instead of offering an add that can only answer 409.
	results, err := a.deps.Movies.LookupInLibrary(r.Context(), q)
	if err != nil {
		a.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

type addMovieRequest struct {
	TMDBID         int    `json:"tmdb_id"`
	QualityProfile string `json:"quality_profile"`
	Monitored      *bool  `json:"monitored"`
	SearchOnAdd    *bool  `json:"search_on_add"`
	// MinAvailability: announced | inCinemas | released ("" = released).
	MinAvailability string `json:"min_availability"`
	// FolderID is the Movies folder chosen in the add dialog (0 = the default); absent
	// lets the folder rules pick.
	FolderID *int64 `json:"folder_id"`
}

func (a *api) handleAddMovie(w http.ResponseWriter, r *http.Request) {
	var req addMovieRequest
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if req.TMDBID == 0 {
		a.writeError(w, http.StatusBadRequest, "tmdb_id is required")
		return
	}
	if req.MinAvailability != "" && !movies.ValidAvailability(req.MinAvailability) {
		a.writeError(w, http.StatusBadRequest, "min_availability must be announced, inCinemas or released")
		return
	}
	monitored := true
	if req.Monitored != nil {
		monitored = *req.Monitored
	}
	// "Search on add" — default from the persisted preference, overridable per-add.
	searchOnAdd := a.deps.Settings.GetBool(r.Context(), keySearchOnAdd, true)
	if req.SearchOnAdd != nil {
		searchOnAdd = *req.SearchOnAdd
	}
	// Off means "just add it, don't go get it." A monitored-and-missing movie
	// would be grabbed by the periodic search/RSS sweeps regardless of the
	// immediate search below — so honor the intent by adding it UNMONITORED. The
	// user can monitor it later to start searching.
	if !searchOnAdd {
		monitored = false
	}
	// Fall back to the user's chosen default profile for this media type.
	if req.QualityProfile == "" {
		req.QualityProfile = a.deps.Quality.DefaultProfile(r.Context(), "movie")
	}

	m, err := a.deps.Movies.AddWith(r.Context(), req.TMDBID, movies.AddOptions{
		QualityProfile: req.QualityProfile, Monitored: monitored, MinAvailability: req.MinAvailability,
		FolderID: req.FolderID,
	})
	if errors.Is(err, movies.ErrExists) {
		a.writeError(w, http.StatusConflict, "that movie is already in your library")
		return
	}
	if errors.Is(err, movies.ErrUnknownFolder) {
		a.writeError(w, http.StatusBadRequest, "that Movies folder doesn't exist — reload and pick again")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	// Search on add is an automatic search, so it waits for the film's minimum availability
	// as the scheduled one does (a film only in cinemas has little but cams); the sweep
	// searches it from that day. A person's own Search doesn't wait.
	if m.Monitored && searchOnAdd && a.deps.Movies.IsAvailable(m) {
		_, _ = a.enqueueMovie(r, m.ID, triggered(automation.TriggerAdd, a.movieSearchJob(m.ID)))
	}

	a.writeJSON(w, http.StatusCreated, m)
}

// handleSearchMovie triggers a search+grab for one movie (manual "search now").
func (a *api) handleSearchMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	// Queued in the background; searching indexers (via FlareSolverr) is slow. A second
	// click while it waits or runs gets the same job back. The button's search leaves a
	// movie that is already downloading alone (SearchMovieManual).
	started := time.Now().UnixMilli()
	q, err := a.enqueueMovie(r, id, a.movieManualSearchJob(id))
	if err != nil {
		a.writeError(w, http.StatusServiceUnavailable, "couldn't start that just now — try again in a moment")
		return
	}
	// started_at_ms lets a page without the job (or the socket) find this search's
	// stored attempt: GET /api/v1/searches?since=.
	a.acceptedQueued(w, q, map[string]any{"status": "searching", "started_at_ms": started})
}

// handleMovieSearchQueue is the movie search queue right now: what is running and what
// is waiting, by title, oldest first. Seeds the Movies header's "Searching 2 · 40 queued";
// the movie.search.* events keep it live.
func (a *api) handleMovieSearchQueue(w http.ResponseWriter, r *http.Request) {
	a.writeJSON(w, http.StatusOK, a.deps.Automation.MovieSearchQueue())
}

// handleListBlocklist returns a movie's blocklisted releases.
func (a *api) handleListBlocklist(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	entries, err := a.deps.Automation.Blocklisted(r.Context(), id)
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not load blocklist")
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"blocklist": entries})
}

// blocklistRequest names the release to block by its token from this movie's
// interactive search, or by title (and optionally indexer) alone: blocklist entries are
// keyed by title, so a title-only block needs nothing from the indexer.
type blocklistRequest struct {
	Token       string `json:"token"`
	Title       string `json:"title"`
	Indexer     string `json:"indexer"`
	SearchAgain bool   `json:"search_again"`
}

// handleBlocklist adds a release to a movie's blocklist, optionally re-searching.
func (a *api) handleBlocklist(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req blocklistRequest
	if !a.decodeJSON(w, r, &req) {
		return
	}
	// The release link is kept on the block row (it's what the release was), but only
	// ever one this server handed out under a token — never one the browser supplies.
	downloadURL := ""
	if req.Token != "" {
		ref, ok := a.resolveRelease(w, r, req.Token, automation.ReleaseKindMovie, id)
		if !ok {
			return
		}
		req.Title, req.Indexer, downloadURL = ref.Title, ref.Indexer, ref.DownloadURL
	}
	if req.Title == "" {
		a.writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	if req.SearchAgain {
		// The block takes effect now; the search for an alternate waits its turn in the
		// movie search queue, as a plain search (a search of this movie already queued or
		// running is joined — it reads the blocklist when it ranks).
		if err := a.deps.Automation.Blocklist(r.Context(), id, req.Title, req.Indexer, downloadURL, "manually blocklisted"); err != nil {
			a.writeError(w, http.StatusInternalServerError, "could not blocklist")
			return
		}
		a.deps.Movies.AddEvent(r.Context(), id, "blocklisted", req.Title)
		q, err := a.enqueueMovie(r, id, a.movieSearchJob(id))
		if err != nil {
			a.writeJSON(w, http.StatusOK, map[string]any{"status": "blocklisted", "search_error": "couldn't start the search just now — search again by hand"})
			return
		}
		a.acceptedQueued(w, q, map[string]any{"status": "blocklisted, searching"})
		return
	}
	if err := a.deps.Automation.Blocklist(r.Context(), id, req.Title, req.Indexer, downloadURL, "manually blocklisted"); err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not blocklist")
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"status": "blocklisted"})
}

// handleUnblock removes a blocklist entry.
func (a *api) handleUnblock(w http.ResponseWriter, r *http.Request) {
	bid, ok := a.pathValueID(w, r, "bid")
	if !ok {
		return
	}
	if err := a.deps.Automation.Unblock(r.Context(), bid); err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not remove blocklist entry")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// movieScanSummary is a movie scan's job result: the shared counts plus the files it
// attached to films already in the library and the folders it left alone as duplicates.
type movieScanSummary struct {
	scanSummary
	Attached   int `json:"attached"`
	Duplicates int `json:"duplicates"`
}

// movieScanMessage words a finished movie scan for the toast.
func movieScanMessage(res movies.ScanResult) string {
	msg := scanMessage("movie", res.Imported, len(res.Unmatched))
	if res.Attached > 0 {
		if res.Imported == 0 && len(res.Unmatched) == 0 {
			msg = "Attached " + countOf(res.Attached, "file") + " to movies already in the library"
		} else {
			msg += "; attached " + countOf(res.Attached, "file") + " to movies already in the library"
		}
	}
	if n := len(res.Duplicates); n > 0 {
		msg += "; " + countOf(n, "folder") + " left alone (the movie already has a different file)"
	}
	return msg + unreadFolders(len(res.FailedFolders), func(i int) string { return res.FailedFolders[i].Root })
}

// unreadFolders is the end of a scan message naming library folders it couldn't read.
func unreadFolders(n int, root func(int) string) string {
	if n == 0 {
		return ""
	}
	names := make([]string, n)
	for i := range names {
		names[i] = root(i)
	}
	return "; couldn't read " + strings.Join(names, ", ") + " (is it mounted?), so it wasn't scanned"
}

// handleScanLibrary scans the library folder for existing movie files and catalogs them
// — unmonitored on profile n/a, unless the body asks to monitor them on a profile — and
// attaches files to films already in the library without one. Runs in the background
// because TMDB lookups over a large library take a while. The body's root scans just that
// Movies folder (a folder just added in Settings → Library); it must be one of them.
func (a *api) handleScanLibrary(w http.ResponseWriter, r *http.Request) {
	var in struct {
		movies.ScanOptions
		Root string `json:"root"`
	}
	if r.ContentLength > 0 && !a.decodeJSON(w, r, &in) {
		return
	}
	opts := in.ScanOptions
	scope, ok := a.scanScope(w, r, libfolders.MediaMovie, in.Root)
	if !ok {
		return
	}
	opts.QualityProfile = strings.TrimSpace(opts.QualityProfile)
	if opts.Monitor && opts.QualityProfile == "" && a.deps.Quality != nil {
		opts.QualityProfile = a.deps.Quality.DefaultProfile(r.Context(), "movie")
	}
	// The same check as Automation.KnownProfile, which is the quality service's.
	if opts.QualityProfile != "" && (a.deps.Quality == nil || !a.deps.Quality.Known(r.Context(), opts.QualityProfile)) {
		a.writeError(w, http.StatusBadRequest, "unknown quality profile")
		return
	}
	// The scan walks every Movies folder (there's usually one). The time budget is the
	// library scans' half-day, longer still for a library so big that two seconds a
	// folder outgrows it (one listing of each folder, which the scan reads first anyway);
	// an unreadable folder gets the minimum and fails in the scan.
	n := 0
	for _, root := range scope.folders(a.roots().MovieFolders(r.Context())) {
		folders, _ := movies.ScanFolders(root)
		n += len(folders)
	}
	jobID, existing, ok := a.submitOr503(w, r, jobs.Spec{Kind: "movie.scan", Target: scope.target(), Class: jobs.ClassLibraryScan, Timeout: max(libraryScanTimeout, movies.ScanBudget(n)),
		Fn: func(ctx context.Context, p *jobs.Progress) (any, error) {
			if err := scope.recheck(libfolders.MediaMovie); err != nil {
				return nil, err
			}
			// Progress rides the job: the runner records it and announces it as job.updated
			// (at most once a second) on the one live socket the page already has.
			opts.Progress = func(done, total int) {
				if total > 0 {
					p.Set(float64(done)/float64(total), fmt.Sprintf("Scanning %s / %s folders", thousands(done), thousands(total)))
				}
			}
			res, err := a.deps.Movies.ScanLibrary(ctx, scope.Root, opts)
			if err != nil {
				return nil, err
			}
			a.deps.Log.Info("library scan complete", "imported", res.Imported, "attached", res.Attached, "duplicates", len(res.Duplicates),
				"skipped", res.Skipped, "unmatched", len(res.Unmatched))
			// The scan just read the whole library, so the disks are awake: notice files that
			// vanished now rather than at tomorrow's check (it marks nothing if the folder
			// looks unmounted). Not after a scan of one folder: the check covers every folder,
			// and the others' disks weren't asked whether they're there.
			if scope.Root == "" {
				if _, err := a.deps.Movies.CheckMissingFiles(ctx); err != nil {
					a.deps.Log.Warn("missing-file check after the library scan failed", "err", err)
				}
			}
			a.deps.Bus.Publish("library.scanned", map[string]any{"media": "movie", "imported": res.Imported, "unmatched": len(res.Unmatched),
				"attached": res.Attached, "duplicates": len(res.Duplicates)})
			p.SetMessage(movieScanMessage(res))
			return movieScanSummary{
				scanSummary: scanSummary{Imported: res.Imported, Skipped: res.Skipped, Unmatched: len(res.Unmatched)},
				Attached:    res.Attached, Duplicates: len(res.Duplicates),
			}, nil
		}})
	if !ok {
		return
	}
	if existing {
		// One scan at a time; the page follows the one that's running (job_id).
		a.alreadyRunning(w, jobID, scope.running("a library scan is already running"))
		return
	}
	a.accepted(w, jobID, false, map[string]any{"status": "scanning"})
}

// thousands writes n with thousands separators ("1,204"), for progress messages.
func thousands(n int) string {
	if n < 0 {
		return "-" + thousands(-n)
	}
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// handleMovieUnmatched returns the folders scans couldn't identify, each with candidate
// matches to choose from. The list is kept in the database, so it survives a restart.
func (a *api) handleMovieUnmatched(w http.ResponseWriter, r *http.Request) {
	list, err := a.deps.Movies.LastUnmatched(r.Context())
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not read the folders that need review")
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"unmatched": list})
}

// handleMovieImportFolder catalogs one library folder as an explicitly chosen
// TMDB movie — the manual pick for a folder the scan couldn't identify.
func (a *api) handleMovieImportFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder string `json:"folder"`
		TMDBID int    `json:"tmdb_id"`
		// Root is the Movies folder the scan found it in ("" = the default). The service
		// accepts only one of the library's folders.
		Root string `json:"root"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if !safeFolder(req.Folder) || req.TMDBID == 0 {
		a.writeError(w, http.StatusBadRequest, "folder and tmdb_id are required")
		return
	}
	root := strings.TrimSpace(req.Root)
	if root == "" {
		root = a.libMovies(r)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := a.deps.Movies.ImportFolderAs(ctx, root, req.Folder, req.TMDBID); err != nil {
		if errors.Is(err, movies.ErrExists) {
			a.writeError(w, http.StatusConflict, err.Error())
			return
		}
		a.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"status": "imported"})
}

// safeFolder rejects a folder name that could escape the library root.
func safeFolder(f string) bool {
	return f != "" && f != "." && !strings.ContainsAny(f, `/\`) && !strings.Contains(f, "..")
}

// handleGetMovie returns a single movie for the detail page.
func (a *api) handleGetMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	m, err := a.deps.Movies.Get(r.Context(), id)
	if errors.Is(err, movies.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "movie not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not load movie")
		return
	}
	// One live read of the tracks: the default track's File is the movie's file. Asking
	// for the file and the versions separately probed the default file twice per load.
	if versions, verr := a.deps.Movies.VersionsLive(r.Context(), id); verr == nil {
		m.Versions = versions
		m.File = versions[0].File
		// What the page just saw beats the stored flag, which that read brought up to date.
		m.FileMissing = m.HasFile && m.File != nil && m.File.Missing
		// Each track's audio languages, from the library index (never probed here).
		a.attachMovieAudio(r.Context(), &m)
	}
	// What's in flight for it, by the acquisition record (ACQ-25), joined to the queue by
	// info hash: the progress bar and the Acquisition card read the same grabs, whatever
	// the torrent is called.
	var acqs []automation.Acquisition
	var queue []download.Item
	if a.deps.Automation != nil {
		acqs, _ = a.deps.Automation.Active(r.Context(), "movie", m.ID)
	}
	if a.deps.Downloads != nil && len(acqs) > 0 {
		queue, _ = a.deps.Downloads.Queue(r.Context())
	}
	byHash := queueByHash(queue)
	// Upgrades and extra versions show their progress too, labelled by what they're for.
	labels := map[int64]string{}
	for _, v := range m.Versions {
		labels[v.ID] = v.Label
	}
	m.Download = movieDownloadOf(acqs, newQueueIndex(queue), func(vid int64) string { return labels[vid] })
	m.UpgradesAllowed = upgradeWatched(m.Monitored, m.HasFile, a.anyVersionUpgrades(r.Context(), &m))
	// What searching has come to: the last search's result, the sweep's backoff and when
	// it will next look (search_attempts), beside the movie's own fields.
	var search automation.SearchState
	if a.deps.Automation != nil {
		search = a.deps.Automation.MovieSearchState(r.Context(), m)
	}
	m.Acquisition = a.movieAcquisition(r.Context(), &m, acqs, byHash, queue)
	// The videos in its folder Arrmada doesn't use, as last found: the page's chip, read
	// without touching the disk (the chip's list looks again).
	m.OtherFiles = a.deps.Movies.StoredOtherFiles(r.Context(), m)
	m.Extra = apiMovieExtra(m.Extra) // display_title and display_overview carry what pages need
	a.writeJSON(w, http.StatusOK, struct {
		movies.Movie
		automation.SearchState
	}{m, search})
}

// movieAcquisition gathers what the Acquisition card states, from the facts the sweeps
// act on: monitoring, the profile and whether it upgrades, availability, an in-flight
// grab, and a recorded file that's gone. m carries its live tracks and UpgradesAllowed.
func (a *api) movieAcquisition(ctx context.Context, m *movies.Movie, acqs []automation.Acquisition, byHash map[string]download.Item, queue []download.Item) *movies.Acquisition {
	acq := &movies.Acquisition{
		Monitored:       m.Monitored,
		UpgradesAllowed: m.UpgradesAllowed,
		ScannedIn:       m.QualityProfile == "n/a",
		FileMissing:     m.HasFile && m.File != nil && m.File.Missing,
	}
	av := a.deps.Movies.Availability(*m)
	acq.Available, acq.AvailableFrom, acq.AvailableBy = av.Available, av.From, av.By
	acq.ProfileKnown = !acq.ScannedIn && m.QualityProfile != "" && a.deps.Quality != nil && a.deps.Quality.Known(ctx, m.QualityProfile)
	// In flight by the acquisition record — an upgrade for a film that has its file
	// included — with the live progress when its torrent is in the queue.
	if len(acqs) > 0 {
		acq.Downloading = true
		acq.DownloadTitle, acq.DownloadProgress = acqs[0].Title, acqs[0].Progress
		if it, ok := automation.QueueItemFor(acqs[0], byHash, queue); ok {
			acq.DownloadProgress = it.Progress
		}
	}
	return acq
}

// upgradeWatched mirrors the upgrade sweep's own filter (UpgradeMovies skips a movie that
// isn't monitored or has no file; upgradeMovie then needs a version whose profile has
// upgrades on), so the detail page only promises upgrade watching when the sweep will look.
func upgradeWatched(monitored, hasFile, profileAllows bool) bool {
	return monitored && hasFile && profileAllows
}

// anyVersionUpgrades reports whether at least one of the movie's monitored versions with a
// file sits on a profile that upgrades, resolved the way the sweep resolves it (a dangling
// or "n/a" profile falls back to the default).
func (a *api) anyVersionUpgrades(ctx context.Context, m *movies.Movie) bool {
	if a.deps.Quality == nil {
		return false
	}
	allows := func(profile string) bool {
		return a.deps.Quality.AllowsUpgrades(ctx, a.deps.Quality.Effective(ctx, profile, quality.MediaMovie))
	}
	if len(m.Versions) == 0 {
		return allows(m.QualityProfile)
	}
	for _, v := range m.Versions {
		if v.Monitored && v.HasFile && allows(v.QualityProfile) {
			return true
		}
	}
	return false
}

// handleMovieCollection returns the movie's TMDB collection members, each
// flagged with whether it's already in the library — powers "add whole collection".
func (a *api) handleMovieCollection(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	m, err := a.deps.Movies.Get(r.Context(), id)
	if errors.Is(err, movies.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "movie not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not load movie")
		return
	}
	if m.Extra == nil || m.Extra.CollectionID == 0 {
		a.writeJSON(w, http.StatusOK, map[string]any{"name": "", "members": []movies.CollectionMember{}})
		return
	}
	name, members, err := a.deps.Movies.Collection(r.Context(), m.Extra.CollectionID)
	if err != nil {
		a.writeError(w, http.StatusBadGateway, "could not load collection")
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"name": name, "members": members})
}

// handleListVersions returns a movie's version tracks.
func (a *api) handleListVersions(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	versions, err := a.deps.Movies.VersionsLive(r.Context(), id)
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not load versions")
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"versions": versions})
}

type versionRequest struct {
	Label          string `json:"label"`
	QualityProfile string `json:"quality_profile"`
	Edition        string `json:"edition"`
	Monitored      *bool  `json:"monitored"`
}

// handleAddVersion adds an opt-in extra version track to a movie.
func (a *api) handleAddVersion(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req versionRequest
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if req.QualityProfile == "" {
		req.QualityProfile = a.deps.Quality.DefaultProfile(r.Context(), "movie")
	}
	if req.QualityProfile != "" && !a.deps.Automation.KnownProfile(r.Context(), req.QualityProfile) {
		a.writeError(w, http.StatusBadRequest, "unknown quality profile")
		return
	}
	monitored := true
	if req.Monitored != nil {
		monitored = *req.Monitored
	}
	v, err := a.deps.Movies.AddVersion(r.Context(), id, req.Label, req.QualityProfile, req.Edition, monitored)
	if errors.Is(err, movies.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "movie not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not add version")
		return
	}
	if monitored {
		_, _ = a.enqueueMovie(r, id, triggered(automation.TriggerAdd, a.movieSearchJob(id)))
	}
	a.writeJSON(w, http.StatusCreated, v)
}

// extraVersion reads the movie id and extra track vid from the path and loads that track,
// answering 404 when vid isn't one of the movie's extra tracks — a track id from another
// movie must not be edited or deleted through this one.
func (a *api) extraVersion(w http.ResponseWriter, r *http.Request) (int64, movies.Version, bool) {
	id, ok := a.pathID(w, r)
	if !ok {
		return 0, movies.Version{}, false
	}
	vid, ok := a.pathValueID(w, r, "vid")
	if !ok {
		return 0, movies.Version{}, false
	}
	versions, err := a.deps.Movies.VersionRows(r.Context(), id)
	if err != nil {
		a.writeError(w, http.StatusNotFound, "movie not found")
		return 0, movies.Version{}, false
	}
	for _, v := range versions {
		if v.ID == vid && !v.IsDefault {
			return id, v, true
		}
	}
	a.writeError(w, http.StatusNotFound, "that version isn't one of this movie's")
	return 0, movies.Version{}, false
}

// handleUpdateVersion edits an extra version's label, profile, edition and monitoring.
// An unknown profile is refused; a new profile or edition queues a search under it.
func (a *api) handleUpdateVersion(w http.ResponseWriter, r *http.Request) {
	id, cur, ok := a.extraVersion(w, r)
	if !ok {
		return
	}
	var req versionRequest
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if req.QualityProfile == "" {
		req.QualityProfile = cur.QualityProfile // not sent: keep the track's profile
	} else if req.QualityProfile != cur.QualityProfile && !a.deps.Automation.KnownProfile(r.Context(), req.QualityProfile) {
		// Only a new profile is checked: a track whose profile was deleted since can still
		// be renamed or (un)monitored, and runs under the default until it's changed.
		a.writeError(w, http.StatusBadRequest, "unknown quality profile")
		return
	}
	if strings.TrimSpace(req.Label) == "" {
		req.Label = cur.Label
	}
	monitored := true
	if req.Monitored != nil {
		monitored = *req.Monitored
	}
	if err := a.deps.Movies.UpdateVersion(r.Context(), cur.ID, req.Label, req.QualityProfile, req.Edition, monitored); err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not update version")
		return
	}
	resp := map[string]any{"status": "updated"}
	// What the track looks for changed: look again now, through the movie search queue, so
	// a missing track finds its new edition (an upgrade sweep re-judges a file it has).
	changed := req.QualityProfile != cur.QualityProfile || parser.NormalizeEdition(req.Edition) != parser.NormalizeEdition(cur.Edition)
	if monitored && (changed || (!cur.Monitored && !cur.HasFile)) {
		if q, err := a.enqueueMovie(r, id, a.movieSearchJob(id)); err == nil {
			resp["queued"], resp["position"] = true, q.Position
		}
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// handleDeleteVersion removes an extra version track (and its file).
func (a *api) handleDeleteVersion(w http.ResponseWriter, r *http.Request) {
	_, v, ok := a.extraVersion(w, r)
	if !ok {
		return
	}
	vid := v.ID
	if err := a.deps.Movies.DeleteVersion(r.Context(), vid); err != nil {
		if a.writeBinRefusal(w, err) {
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not delete version")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteVersionFile deletes a version's file (vid 0 = the default track).
func (a *api) handleDeleteVersionFile(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	vid, ok := a.pathValueID(w, r, "vid")
	if !ok {
		return
	}
	if err := a.deps.Movies.DeleteVersionFile(r.Context(), id, vid); err != nil {
		if a.writeBinRefusal(w, err) {
			return
		}
		if errors.Is(err, movies.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "that version isn't one of this movie's")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not delete file")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSetProfile changes a movie's quality profile. If the movie is monitored
// and still missing, it re-searches under the new criteria in the background.
func (a *api) handleSetProfile(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		QualityProfile string `json:"quality_profile"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if !a.deps.Automation.KnownProfile(r.Context(), req.QualityProfile) {
		a.writeError(w, http.StatusBadRequest, "unknown quality profile")
		return
	}
	if err := a.deps.Movies.SetQualityProfile(r.Context(), id, req.QualityProfile); err != nil {
		if errors.Is(err, movies.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "movie not found")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not update quality profile")
		return
	}

	// React to the profile change based on the movie's current state. A search it starts
	// joins the movie search queue, so a bulk change over hundreds of films runs them at
	// the throttled rate instead of all at once.
	resp := map[string]any{"quality_profile": req.QualityProfile, "downgrade": false}
	queue := func(spec jobs.Spec) {
		if q, err := a.enqueueMovie(r, id, spec); err == nil {
			resp["queued"], resp["position"] = true, q.Position
		}
	}
	if m, err := a.deps.Movies.Get(r.Context(), id); err == nil && m.Monitored {
		rej, rejected := quality.Rejection{}, false
		if m.HasFile {
			rej, rejected = a.deps.Quality.WouldRejectReason(r.Context(), req.QualityProfile, a.deps.Automation.CurrentMovieFile(r.Context(), m))
		}
		switch {
		case !m.HasFile:
			// Missing → search under the new criteria.
			queue(a.movieSearchJob(id))
		case rejected:
			// The existing file no longer fits the new profile. Don't act automatically;
			// let the UI ask, and say whether a smaller release fixes it (the file is above
			// a ceiling) or it needs a different kind of release altogether.
			kind := "different"
			if rej.Ceiling != "" {
				kind = "smaller"
			}
			resp["downgrade"] = true
			resp["downgrade_reason"] = rej.Reason
			resp["downgrade_kind"] = kind
			resp["downgrade_ceiling"] = rej.Ceiling
		default:
			// The file still fits → look for a better release under the new profile.
			queue(a.movieUpgradeJob(id))
		}
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// handleRegrab deliberately re-grabs a movie under its current profile even
// though it has a file — the "download smaller version" action behind a
// downgrade prompt. Replaces the file on import.
func (a *api) handleRegrab(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	q, err := a.enqueueMovie(r, id, a.movieRegrabJob(id))
	if err != nil {
		a.writeError(w, http.StatusServiceUnavailable, "couldn't start that just now — try again in a moment")
		return
	}
	a.acceptedQueued(w, q, map[string]any{"status": "searching"})
}

// handleDeleteMovieFile deletes a movie's file from disk (flipping it back to
// Wanted) without removing the movie from the library.
func (a *api) handleDeleteMovieFile(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	if err := a.deps.Movies.DeleteFile(r.Context(), id); err != nil {
		if errors.Is(err, movies.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "movie not found")
			return
		}
		if a.writeBinRefusal(w, err) {
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not delete file")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleForgetMissingFile clears the record of a track whose file is gone from disk. It
// never deletes anything: a file that's back on disk answers 409 and stays recorded.
func (a *api) handleForgetMissingFile(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		VersionID int64 `json:"version_id"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if err := a.deps.Movies.ForgetMissingFile(r.Context(), id, req.VersionID); err != nil {
		switch {
		case errors.Is(err, movies.ErrNotFound):
			a.writeError(w, http.StatusNotFound, "movie not found")
		case errors.Is(err, movies.ErrFileExists):
			a.writeError(w, http.StatusConflict, "the file is back on disk — refresh instead")
		default:
			a.writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"status": "cleared"})
}

// handleMovieReleases runs an interactive search and returns ranked releases
// (best first) without grabbing — the user picks one to grab via /grab.
func (a *api) handleMovieReleases(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	// ?version=VID ranks for that track (0 = the default track): its profile, its edition.
	// Without it the movie is ranked as a whole, as it always was.
	versionID := int64(-1)
	if v := r.URL.Query().Get("version"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			a.writeError(w, http.StatusBadRequest, "version must be a version id")
			return
		}
		versionID = n
	}
	q, ok := a.typedSearch(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(indexer.WithInteractive(r.Context()), 90*time.Second)
	defer cancel()
	ctx = automation.WithReleaseQuery(ctx, q)
	var list automation.ReleaseList
	var err error
	if versionID >= 0 {
		list, err = a.deps.Automation.RankReleasesFor(ctx, id, versionID, nil)
	} else {
		list, err = a.deps.Automation.RankReleases(ctx, id)
	}
	if errors.Is(err, movies.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "movie not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	// The token carries the track, so the grab files the download under it.
	scope := automation.ReleaseRef{MediaKind: automation.ReleaseKindMovie, MediaID: id}
	if versionID > 0 {
		scope.VersionID = versionID
	}
	a.tokenize(r, &list, scope)
	a.writeJSON(w, http.StatusOK, list)
}

// handleMovieEditions lists the editions release names are recognised by, for the version
// form's edition picker.
func (a *api) handleMovieEditions(w http.ResponseWriter, r *http.Request) {
	a.writeJSON(w, http.StatusOK, map[string]any{"editions": parser.Editions()})
}

// handleSetMonitored toggles a movie's monitoring from the detail page.
func (a *api) handleSetMonitored(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Monitored bool `json:"monitored"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if err := a.deps.Movies.SetMonitored(r.Context(), id, req.Monitored); err != nil {
		if errors.Is(err, movies.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "movie not found")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not update monitoring")
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"monitored": req.Monitored})
}

// handleRefreshMovie re-pulls metadata and rescans the disk for a movie.
func (a *api) handleRefreshMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	m, err := a.deps.Movies.Refresh(ctx, id)
	if errors.Is(err, movies.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "movie not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not refresh movie")
		return
	}
	if versions, verr := a.deps.Movies.VersionsLive(ctx, id); verr == nil {
		m.Versions = versions
		m.File = versions[0].File
	}
	a.deps.Bus.Publish("movie.refreshed", map[string]any{"id": id})
	a.writeJSON(w, http.StatusOK, m)
}

// handleMovieHistory returns a movie's activity timeline.
func (a *api) handleMovieHistory(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	events, err := a.deps.Movies.Events(r.Context(), id, 100)
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not read history")
		return
	}
	if events == nil {
		events = []movies.Event{}
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

// handleSetAvailability changes a movie's minimum-availability threshold.
func (a *api) handleSetAvailability(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		MinAvailability string `json:"min_availability"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if err := a.deps.Movies.SetMinAvailability(r.Context(), id, req.MinAvailability); err != nil {
		if errors.Is(err, movies.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "movie not found")
			return
		}
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"min_availability": req.MinAvailability})
}

// handleManualImportList lists importable video files under the downloads dir
// (or ?path=). handleManualImport imports a chosen one.
func (a *api) handleManualImportList(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.pathID(w, r); !ok {
		return
	}
	dir, err := a.checkImportPath(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := importListContext(r)
	defer cancel()
	cands, truncated, err := a.deps.Movies.ManualImportCandidates(ctx, dir, library.ListMaxResults)
	if err != nil && ctx.Err() == nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if cands == nil {
		cands = []movies.ImportCandidate{}
	}
	a.writeImportList(w, r, ctx, "movies", dir, cands, truncated, "")
}

func (a *api) handleManualImport(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
		// VersionID is the track to import into (0 = the default track). Absent, the file
		// goes to whichever track its name's resolution and edition route it to.
		VersionID *int64 `json:"version_id"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if req.Path == "" {
		a.writeError(w, http.StatusBadRequest, "path is required")
		return
	}
	src, err := a.checkImportPath(r.Context(), req.Path)
	if err != nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	version := int64(-1)
	if req.VersionID != nil {
		if *req.VersionID < 0 {
			a.writeError(w, http.StatusBadRequest, "version_id must be a version id")
			return
		}
		version = *req.VersionID
	}
	if err := a.deps.Movies.ManualImportTo(r.Context(), id, version, src); err != nil {
		code, msg := manualImportError(err)
		a.writeError(w, code, msg)
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"status": "imported"})
}

// manualImportError is the status and message for a manual movie import that failed.
func manualImportError(err error) (int, string) {
	switch {
	case errors.Is(err, movies.ErrNotFound):
		return http.StatusNotFound, "movie not found"
	case errors.Is(err, movies.ErrVersionNotFound):
		return http.StatusNotFound, "that version isn't one of this movie's"
	case errors.Is(err, movies.ErrPathOwnedByOtherTrack) || errors.Is(err, library.ErrProtectedTarget):
		return http.StatusConflict, err.Error()
	case errors.Is(err, library.ErrUntrackedTarget):
		return http.StatusConflict, "files Arrmada doesn't track already have every name this file could take in the movie's folder — rename or move some of them, then import again"
	}
	return http.StatusBadGateway, err.Error()
}

// handleMovieDeletePreview says what deleting a movie with its files would move and where
// it would go, so the dialog can state it before anything happens.
func (a *api) handleMovieDeletePreview(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	plan, err := a.deps.Movies.DeletePlan(r.Context(), id)
	if err != nil {
		if errors.Is(err, movies.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "movie not found")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not list the movie's files")
		return
	}
	pending := []automation.PendingMovieDownload{}
	if a.deps.Automation != nil {
		if p, err := a.deps.Automation.PendingMovieDownloads(r.Context(), id); err == nil {
			pending = p
		}
	}
	a.writeJSON(w, http.StatusOK, map[string]any{
		"versions": plan.Versions, "sidecars": plan.Sidecars, "bytes": plan.Bytes,
		"extras": plan.Extras, "folders": plan.Folders,
		"recycle":           a.recycleMode(r.Context()),
		"pending_downloads": pending,
	})
}

func (a *api) handleDeleteMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	// The body, when there is one, sends back the leftovers the delete preview listed:
	// only those artwork and metadata files can go with the movie's files.
	var body struct {
		Leftovers []string `json:"leftovers"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		a.writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			a.writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	opts := automation.DeleteMovieOpts{
		DeleteFiles:     r.URL.Query().Get("delete_files") == "true",
		CancelDownloads: r.URL.Query().Get("cancel_downloads") == "true",
		Leftovers:       body.Leftovers,
	}
	// Detached from the request: moving files to a bin on another disk is a copy, and a
	// browser giving up part-way must not leave the files binned while the movie stays.
	ctx := context.WithoutCancel(r.Context())
	if a.deps.Automation != nil {
		// Settles the movie's downloads too, so a finished one can't re-import it.
		err = a.deps.Automation.DeleteMovie(ctx, id, opts)
	} else {
		err = a.deps.Movies.DeleteWith(ctx, id, movies.DeleteOptions{Files: opts.DeleteFiles, Leftovers: opts.Leftovers})
	}
	if err != nil {
		if errors.Is(err, movies.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "movie not found")
			return
		}
		if a.writeBinRefusal(w, err) {
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not delete movie")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
