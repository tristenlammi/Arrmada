package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/jobs"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/requests"
	"github.com/tristenlammi/arrmada/internal/series"
)

// Debrid (TorBox), docs/roadmap/DEBRID.md. Off by default: while it's Off the settings
// routes answer (the card is where it gets turned on) and every other route is a 404,
// so nothing reads the debrid columns or calls TorBox. The key is write-only: no route
// returns it, and errors from TorBox come back already redacted (internal/debrid/torbox).

const debridOffMessage = "TorBox is switched off"

// debridTimeout bounds a request that waits on TorBox (a connection check, one title's
// cache check).
const debridTimeout = 60 * time.Second

func (a *api) registerDebridRoutes(mux *router) {
	// The Settings card: admin only, like every provider credential.
	mux.HandleFunc("GET /api/v1/debrid", a.requireRole(auth.RoleAdmin, a.handleDebridStatus))
	mux.HandleFunc("PUT /api/v1/debrid", a.requireRole(auth.RoleAdmin, a.handleDebridSetState))
	mux.HandleFunc("PUT /api/v1/debrid/key", a.requireRole(auth.RoleAdmin, a.handleDebridSetKey))
	mux.HandleFunc("DELETE /api/v1/debrid/key", a.requireRole(auth.RoleAdmin, a.handleDebridClearKey))
	mux.HandleFunc("POST /api/v1/debrid/test", a.requireRole(auth.RoleAdmin, a.handleDebridTest))
	mux.HandleFunc("POST /api/v1/debrid/sweep", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridSweep)))
	// The paced search for other cached releases: how many searches an hour (admin).
	mux.HandleFunc("PUT /api/v1/debrid/equivalents", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridSetEquivRate)))
	// What that search did, does next and found, for the card (admin, read only; no
	// indexer or TorBox call).
	mux.HandleFunc("GET /api/v1/debrid/equivalents/activity", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridEquivActivity)))
	// The cache indicator on the library pages (read only, staff like the lists).
	mux.HandleFunc("GET /api/v1/debrid/movies", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridMovies)))
	mux.HandleFunc("GET /api/v1/debrid/series", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridSeries)))
	mux.HandleFunc("GET /api/v1/debrid/movies/{id}", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridMovie)))
	mux.HandleFunc("GET /api/v1/debrid/series/{id}", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridSeriesOne)))
	mux.HandleFunc("POST /api/v1/debrid/movies/{id}/check", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridCheckMovie)))
	mux.HandleFunc("POST /api/v1/debrid/series/{id}/check", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridCheckSeries)))
	// Serving (Phase 2): the mounts and the WebDAV login for rclone, admin only.
	mux.HandleFunc("GET /api/v1/debrid/mount", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridMount)))
	mux.HandleFunc("PUT /api/v1/debrid/mount", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridSetMount)))
	// Requests (Phase 3): each quality profile's policy (admin, like the profiles), and
	// keeping a title local (staff, from its page).
	mux.HandleFunc("GET /api/v1/debrid/policies", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridPolicies)))
	mux.HandleFunc("PUT /api/v1/debrid/policies", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridSetPolicy)))
	mux.HandleFunc("PUT /api/v1/debrid/movies/{id}/keep-local", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridKeepLocalMovie)))
	mux.HandleFunc("PUT /api/v1/debrid/series/{id}/keep-local", a.requireRole(auth.RoleManager, a.debridRoute(a.handleDebridKeepLocalSeries)))
	// Delete (Locally) and Bring back locally (Phase 4): admin only, title by title.
	mux.HandleFunc("POST /api/v1/debrid/movies/{id}/delete-local", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridDeleteLocalMovie)))
	mux.HandleFunc("POST /api/v1/debrid/series/{id}/delete-local", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridDeleteLocalSeries)))
	// The same, for a selection on the Movies or TV list, title by title as one job.
	mux.HandleFunc("POST /api/v1/debrid/delete-local", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridDeleteLocalBulk)))
	mux.HandleFunc("POST /api/v1/debrid/movies/{id}/bring-back", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridBringBackMovie)))
	mux.HandleFunc("POST /api/v1/debrid/series/{id}/bring-back", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridBringBackSeries)))
	// The TorBox section of Choose release: a manual pick of a cached release (admin).
	a.registerDebridPickerRoutes(mux)
	// Dismiss a TorBox removal that failed, from the card (admin).
	mux.HandleFunc("DELETE /api/v1/debrid/cleanup/{torrent}", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridDismissCleanup)))
	// Turning off with films or episodes served from TorBox (Phase 5): bring them back
	// locally, or drop them (admin, from the card).
	mux.HandleFunc("POST /api/v1/debrid/turn-off", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridTurnOff)))
	// Forget a Delete (Locally) that can't settle by itself (its original can't be found):
	// only the record goes, never a file (admin, from the card).
	mux.HandleFunc("POST /api/v1/debrid/unfinished-deletes/forget", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridForgetUnfinished)))
	// Arrmada's WebDAV of linked TorBox files, for rclone. Public to the router because it
	// signs rclone in itself (HTTP Basic, the mount login above), and LAN only (not ext):
	// rclone runs beside Arrmada. 404 while debrid is Off.
	for _, m := range []string{"PROPFIND", "GET", "OPTIONS"} {
		mux.HandleFunc(m+" "+debrid.DAVPath, a.public(a.handleDebridDAV).dav())
	}
}

func (a *api) handleDebridDAV(w http.ResponseWriter, r *http.Request) {
	if a.deps.DebridDAV == nil || !a.debridState(r.Context()).Active() {
		http.NotFound(w, r)
		return
	}
	a.deps.DebridDAV.ServeHTTP(w, r)
}

func (a *api) handleDebridMount(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	m, err := s.MountInfo(r.Context())
	a.debridAnswer(w, m, err)
}

func (a *api) handleDebridSetMount(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	var req struct {
		ArrmadaRoot string `json:"arrmada_root"`
		TorBoxRoot  string `json:"torbox_root"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if err := s.SetRoots(r.Context(), req.ArrmadaRoot, req.TorBoxRoot); err != nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	m, err := s.MountInfo(r.Context())
	a.debridAnswer(w, m, err)
}

// debridState is the switch, Off when the service isn't wired.
func (a *api) debridState(ctx context.Context) debrid.State {
	if a.deps.Debrid == nil {
		return debrid.StateOff
	}
	return a.deps.Debrid.State(ctx)
}

// debridRoute answers 404 while the switch is Off (checked per request).
func (a *api) debridRoute(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.debridState(r.Context()).Active() {
			a.writeError(w, http.StatusNotFound, debridOffMessage)
			return
		}
		h(w, r)
	}
}

func (a *api) debridService(w http.ResponseWriter) (*debrid.Service, bool) {
	if a.deps.Debrid == nil {
		a.writeError(w, http.StatusServiceUnavailable, "debrid isn't available in this build")
		return nil, false
	}
	return a.deps.Debrid, true
}

func (a *api) handleDebridStatus(w http.ResponseWriter, r *http.Request) {
	if a.deps.Debrid == nil {
		a.writeJSON(w, http.StatusOK, debrid.Status{State: debrid.StateOff})
		return
	}
	a.writeJSON(w, http.StatusOK, a.deps.Debrid.Status(r.Context()))
}

func (a *api) handleDebridSetState(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	var body struct {
		State string `json:"state"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	to := debrid.State(body.State)
	if to != debrid.StateOff && to != debrid.StateOn && to != debrid.StatePaused {
		a.writeError(w, http.StatusBadRequest, debrid.ErrBadState.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), debridTimeout)
	defer cancel()
	if _, err := s.SetState(ctx, to); err != nil {
		switch {
		case errors.Is(err, debrid.ErrHasServing):
			// The card asks how to turn off (bring them back, or drop them).
			a.writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "message": err.Error(), "turn_off_choice": true})
		case errors.Is(err, debrid.ErrOffloadPending) || errors.Is(err, debrid.ErrTurningOff):
			a.writeError(w, http.StatusConflict, err.Error())
		default:
			a.writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	a.writeJSON(w, http.StatusOK, s.Status(r.Context()))
}

// handleDebridForgetUnfinished forgets an unfinished Delete (Locally) that can't settle:
// {"path": "<library path>"}. Only the record goes; no file is touched.
func (a *api) handleDebridForgetUnfinished(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	if err := s.ForgetUnfinishedDelete(r.Context(), body.Path); err != nil {
		switch {
		case errors.Is(err, debrid.ErrNotFound):
			a.writeError(w, http.StatusNotFound, "no unfinished delete is recorded at that path")
		case errors.Is(err, debrid.ErrNotForgettable):
			a.writeError(w, http.StatusConflict, err.Error())
		default:
			a.writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	a.writeJSON(w, http.StatusOK, s.Status(r.Context()))
}

// handleDebridTurnOff starts turning TorBox off the way the admin chose: {"mode":
// "bring_back"} or {"mode": "drop"}. It answers the card's status (Off at once when
// nothing is served from TorBox).
func (a *api) handleDebridTurnOff(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	var body struct {
		Mode string `json:"mode"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	if err := s.BeginTurnOff(r.Context(), body.Mode); err != nil {
		code := http.StatusInternalServerError // the database, a setting that wouldn't save
		switch {
		case errors.Is(err, debrid.ErrBadTurnOff):
			code = http.StatusBadRequest
		case errors.Is(err, debrid.ErrDropping), errors.Is(err, debrid.ErrNoRecorder), errors.Is(err, debrid.ErrOff),
			errors.Is(err, debrid.ErrOffloadPending), errors.Is(err, debrid.ErrHasServing), errors.Is(err, debrid.ErrTurningOff):
			code = http.StatusConflict
		}
		a.writeError(w, code, err.Error())
		return
	}
	a.writeJSON(w, http.StatusOK, s.Status(r.Context()))
}

func (a *api) handleDebridSetKey(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), debridTimeout)
	defer cancel()
	res, err := s.SetKey(ctx, body.Value)
	if err != nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !res.OK {
		// The key wasn't saved; say why (TorBox's own words, already redacted).
		a.writeJSON(w, http.StatusOK, map[string]any{"saved": false, "check": res, "status": s.Status(r.Context())})
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"saved": true, "check": res, "status": s.Status(r.Context())})
}

func (a *api) handleDebridClearKey(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	if err := s.ClearKey(r.Context()); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, debrid.ErrKeyInUse) {
			code = http.StatusConflict
		}
		a.writeError(w, code, err.Error())
		return
	}
	a.writeJSON(w, http.StatusOK, s.Status(r.Context()))
}

// handleDebridTest is the connection check: the saved key, or {"value": "..."} typed and
// not saved (sent to TorBox once, never stored or logged).
func (a *api) handleDebridTest(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if !a.decodeOptionalJSON(w, r, &body) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), debridTimeout)
	defer cancel()
	res, err := s.Check(ctx, body.Value)
	if err != nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.writeJSON(w, http.StatusOK, res)
}

// handleDebridSetEquivRate sets how many indexer searches an hour the search for other
// cached releases may make: {"per_hour": 30}.
func (a *api) handleDebridSetEquivRate(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	var body struct {
		PerHour int `json:"per_hour"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	if err := s.SetEquivRate(r.Context(), body.PerHour); err != nil {
		if errors.Is(err, debrid.ErrBadRate) {
			a.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.debridAnswer(w, nil, err)
		return
	}
	a.writeJSON(w, http.StatusOK, s.Status(r.Context()))
}

// handleDebridEquivActivity is the Debrid card's view of the search for other releases:
// the overview, the recent searches, the next ones and what was found (?found_limit=N caps
// the found list, at most debrid.EquivFoundMaxLimit).
func (a *api) handleDebridEquivActivity(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	limit := 0
	if v := r.URL.Query().Get("found_limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			a.writeError(w, http.StatusBadRequest, "found_limit must be a positive number")
			return
		}
		limit = n
	}
	out, err := s.EquivActivity(r.Context(), limit)
	a.debridAnswer(w, out, err)
}

// handleDebridSweep checks the whole library now, as a job, and lets the paced search for
// other cached releases carry on at once (one search; the rest at its pace).
func (a *api) handleDebridSweep(w http.ResponseWriter, r *http.Request) {
	s := a.deps.Debrid
	s.ContinueEquivalents(r.Context())
	id, existing, ok := a.submitOr503(w, r, jobs.Spec{
		Kind: "debrid.sweep", Target: "all", Timeout: 2 * time.Hour,
		Fn: func(ctx context.Context, _ *jobs.Progress) (any, error) {
			return s.Sweep(ctx, debrid.Scope{})
		},
	})
	if ok {
		a.accepted(w, id, existing, nil)
	}
}

func (a *api) handleDebridMovies(w http.ResponseWriter, r *http.Request) {
	out, err := a.deps.Debrid.MovieLibrary(r.Context())
	a.debridAnswer(w, out, err)
}

func (a *api) handleDebridSeries(w http.ResponseWriter, r *http.Request) {
	out, err := a.deps.Debrid.SeriesLibrary(r.Context())
	a.debridAnswer(w, out, err)
}

func (a *api) handleDebridMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	out, err := a.deps.Debrid.MovieFiles(r.Context(), id)
	a.debridAnswer(w, out, err)
}

func (a *api) handleDebridSeriesOne(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	out, err := a.deps.Debrid.SeriesFiles(r.Context(), id)
	a.debridAnswer(w, out, err)
}

func (a *api) handleDebridCheckMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), debridTimeout)
	defer cancel()
	out, err := a.deps.Debrid.CheckMovie(ctx, id)
	a.debridAnswer(w, out, err)
}

func (a *api) handleDebridCheckSeries(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), debridTimeout)
	defer cancel()
	out, err := a.deps.Debrid.CheckSeries(ctx, id)
	a.debridAnswer(w, out, err)
}

func (a *api) debridAnswer(w http.ResponseWriter, out any, err error) {
	switch {
	case err == nil:
		a.writeJSON(w, http.StatusOK, out)
	case errors.Is(err, debrid.ErrOff):
		a.writeError(w, http.StatusNotFound, debridOffMessage)
	case errors.Is(err, debrid.ErrNotFound):
		a.writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, debrid.ErrBusy):
		a.writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, debrid.ErrNoKey):
		a.writeError(w, http.StatusBadRequest, err.Error())
	default:
		a.deps.Log.Warn("debrid: request failed", "err", err)
		a.writeError(w, http.StatusBadGateway, err.Error())
	}
}

// recheckDebridRoots checks the TorBox mount folders against the library folders after
// they changed: an overlap is logged and shown on the Debrid card (never acted on). Off,
// nothing is read.
func (a *api) recheckDebridRoots(r *http.Request) {
	if !a.debridState(r.Context()).Active() {
		return
	}
	if err := a.deps.Debrid.CheckRoots(r.Context()); err != nil {
		a.deps.Log.Error("debrid: "+err.Error(), "fix", "Settings → Connections → Debrid (TorBox)")
	}
}

func (a *api) handleDebridDismissCleanup(w http.ResponseWriter, r *http.Request) {
	s, ok := a.debridService(w)
	if !ok {
		return
	}
	if err := s.DismissCleanupFailure(r.Context(), r.PathValue("torrent")); err != nil {
		a.debridAnswer(w, nil, err)
		return
	}
	a.writeJSON(w, http.StatusOK, s.Status(r.Context()))
}

// handleDebridPolicies is every quality profile's saved TorBox policy; a profile not
// listed is "prefer" (the default).
func (a *api) handleDebridPolicies(w http.ResponseWriter, r *http.Request) {
	p, err := a.deps.Debrid.Policies(r.Context())
	a.debridAnswer(w, map[string]any{"policies": p, "default": debrid.PolicyPrefer}, err)
}

// handleDebridSetPolicy saves one profile's policy: {"profile": "<ref>", "policy":
// "prefer" | "best" | "never"}.
func (a *api) handleDebridSetPolicy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Profile string `json:"profile"`
		Policy  string `json:"policy"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	if a.deps.Quality != nil && !a.deps.Quality.Known(r.Context(), body.Profile) {
		a.writeError(w, http.StatusBadRequest, "unknown quality profile")
		return
	}
	if err := a.deps.Debrid.SetPolicy(r.Context(), body.Profile, body.Policy); err != nil {
		if errors.Is(err, debrid.ErrBadPolicy) {
			a.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.debridAnswer(w, nil, err)
		return
	}
	a.handleDebridPolicies(w, r)
}

func (a *api) handleDebridKeepLocalMovie(w http.ResponseWriter, r *http.Request) {
	a.debridKeepLocal(w, r, debrid.MediaMovie)
}

func (a *api) handleDebridKeepLocalSeries(w http.ResponseWriter, r *http.Request) {
	a.debridKeepLocal(w, r, debrid.MediaSeries)
}

// debridKeepLocal keeps a title local ({"keep_local": true}: never TorBox) or lets it use
// TorBox again, and answers the title's TorBox panel.
func (a *api) debridKeepLocal(w http.ResponseWriter, r *http.Request, media string) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		KeepLocal bool `json:"keep_local"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	s := a.deps.Debrid
	if err := s.SetKeepLocal(r.Context(), media, id, body.KeepLocal); err != nil {
		a.debridAnswer(w, nil, err)
		return
	}
	var out debrid.TitleFiles
	var err error
	if media == debrid.MediaMovie {
		out, err = s.MovieFiles(r.Context(), id)
	} else {
		out, err = s.SeriesFiles(r.Context(), id)
	}
	a.debridAnswer(w, out, err)
}

// markTorBoxRequests marks, for staff, the requests whose title has a file served from
// TorBox. Off (or for a requester) nothing is read and nothing changes.
func (a *api) markTorBoxRequests(ctx context.Context, list []requests.Request, staff bool) {
	if !staff || a.deps.Debrid == nil || !a.debridState(ctx).Active() {
		return
	}
	for i := range list {
		id := list[i].InLibrary()
		switch list[i].MediaType {
		case "movie":
			list[i].FromTorBox = a.deps.Debrid.TitleServed(ctx, debrid.MediaMovie, id)
		case "series":
			list[i].FromTorBox = a.deps.Debrid.TitleServed(ctx, debrid.MediaSeries, id)
		}
	}
}

// Delete (Locally) and a TorBox pick run file by file, and each file waits on TorBox and
// the mount for a few minutes at most, so their job's time limit grows with the work:
// at least debridDeleteLocalTimeout (a film, a season), else debridPerFileAllowance per
// file (a complete series of 327 episodes: 327 × 3 min ≈ 16 h), at most
// debridFileRunMaxTimeout, which keeps a stuck run from holding the title for days.
//
// A run that reaches its limit stops the safe way, as a cancel does: the files it finished
// stay served from TorBox; the file in flight either stops before its swap (and stays
// local, untouched) or, once swapped, finishes on its own (debrid.Offload ignores the
// cancel from the swap on, and its journal puts the local file back if the app dies
// meanwhile); every file not reached stays local (TestDeleteLocallyStopsSafelyAtItsLimit).
const (
	debridDeleteLocalTimeout = 4 * time.Hour
	debridPerFileAllowance   = 3 * time.Minute
	debridFileRunMaxTimeout  = 48 * time.Hour
)

// debridFileRunTimeout is the time limit for a file-by-file run over files files.
func debridFileRunTimeout(files int) time.Duration {
	return min(max(debridDeleteLocalTimeout, time.Duration(max(files, 0))*debridPerFileAllowance), debridFileRunMaxTimeout)
}

// debridSeriesFiles counts the episode files a show's Delete (Locally) would go through:
// one episode (season and episode), a season (episode 0) or every season (season -1). A
// double episode is one file. 0 when the show can't be read (the floor applies).
func (a *api) debridSeriesFiles(ctx context.Context, id int64, season, episode int) int {
	if a.deps.Series == nil {
		return 0
	}
	s, err := a.deps.Series.Get(ctx, id)
	if err != nil {
		return 0
	}
	paths := map[string]bool{}
	for _, sn := range s.Seasons {
		if season >= 0 && sn.SeasonNumber != season {
			continue
		}
		for _, e := range sn.Episodes {
			if e.HasFile && e.FilePath != "" && (episode == 0 || e.EpisodeNumber == episode) {
				paths[e.FilePath] = true
			}
		}
	}
	return len(paths)
}

// fileProgress shows a file-by-file run on its job: the bar, and "File 41 of 327".
func fileProgress(p *jobs.Progress) automation.FileProgress {
	return func(done, total int) {
		if done >= total {
			p.Set(1, "Finishing up")
			return
		}
		p.Set(float64(done)/float64(total), fmt.Sprintf("File %d of %d", done+1, total))
	}
}

// debridOffloadOK answers 409 unless Delete (Locally) may run now (the switch On, not
// Paused), and reports whether it may.
func (a *api) debridOffloadOK(w http.ResponseWriter, r *http.Request) bool {
	if a.deps.Automation == nil || !a.deps.Debrid.OffloadOn(r.Context()) {
		a.writeError(w, http.StatusConflict, debrid.ErrNotOn.Error())
		return false
	}
	return true
}

// handleDebridDeleteLocalMovie runs Delete (Locally) on a film as a job: {"version_ids":
// [0, 12]} (0 = the main file), or none for every track TorBox has cached exactly. The
// job's result is the per-file summary.
func (a *api) handleDebridDeleteLocalMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		VersionIDs []int64 `json:"version_ids"`
	}
	if !a.decodeOptionalJSON(w, r, &body) || !a.debridOffloadOK(w, r) {
		return
	}
	jid, existing, ok := a.submitOr503(w, r, jobs.Spec{
		Kind: "debrid.delete_local", Target: jobTarget("movie", id), Trigger: triggerFor(r), Timeout: debridFileRunTimeout(len(body.VersionIDs)),
		Fn: func(ctx context.Context, p *jobs.Progress) (any, error) {
			return a.deps.Automation.DeleteMovieLocally(automation.WithFileProgress(ctx, fileProgress(p)), id, body.VersionIDs)
		},
	})
	if ok {
		a.accepted(w, jid, existing, nil)
	}
}

// handleDebridDeleteLocalSeries runs Delete (Locally) on a show as a job: {"season": 1,
// "episode": 2} for one episode, {"season": 1} for a season, {} for every season.
func (a *api) handleDebridDeleteLocalSeries(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		Season  *int `json:"season"`
		Episode int  `json:"episode"`
	}
	if !a.decodeOptionalJSON(w, r, &body) || !a.debridOffloadOK(w, r) {
		return
	}
	season := -1
	if body.Season != nil {
		season = *body.Season
	}
	if season < 0 && body.Episode > 0 {
		a.writeError(w, http.StatusBadRequest, "an episode needs its season")
		return
	}
	jid, existing, ok := a.submitOr503(w, r, jobs.Spec{
		Kind: "debrid.delete_local", Target: jobTarget("series", id), Trigger: triggerFor(r),
		Timeout: debridFileRunTimeout(a.debridSeriesFiles(r.Context(), id, season, body.Episode)),
		Fn: func(ctx context.Context, p *jobs.Progress) (any, error) {
			return a.deps.Automation.DeleteSeriesLocally(automation.WithFileProgress(ctx, fileProgress(p)), id, season, body.Episode)
		},
	})
	if ok {
		a.accepted(w, jid, existing, nil)
	}
}

// debridBulkDeleteTimeout bounds a bulk Delete (Locally): each title runs as its own would.
const debridBulkDeleteTimeout = 24 * time.Hour

// handleDebridDeleteLocalBulk runs Delete (Locally) on a selection of films or shows as one
// job, title by title through the single-title runs: {"media": "movie" | "series", "ids":
// [1, 2]}. Only files TorBox has cached exactly or has another release recorded for go;
// the rest of each title stays on disk. The job's result is the per-title summary.
func (a *api) handleDebridDeleteLocalBulk(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Media string  `json:"media"`
		IDs   []int64 `json:"ids"`
	}
	if !a.decodeJSON(w, r, &body) {
		return
	}
	if body.Media != debrid.MediaMovie && body.Media != debrid.MediaSeries {
		a.writeError(w, http.StatusBadRequest, `media must be "movie" or "series"`)
		return
	}
	if len(body.IDs) == 0 || len(body.IDs) > automation.MaxBulkLocalDelete {
		a.writeError(w, http.StatusBadRequest, "choose between 1 and 2000 titles")
		return
	}
	if !a.debridOffloadOK(w, r) {
		return
	}
	jid, existing, ok := a.submitOr503(w, r, jobs.Spec{
		Kind: "debrid.delete_local_bulk", Target: body.Media + ":selection", Trigger: triggerFor(r), Timeout: debridBulkDeleteTimeout,
		Fn: func(ctx context.Context, p *jobs.Progress) (any, error) {
			bp := &bulkProgress{p: p}
			return a.deps.Automation.DeleteLocallyBulk(automation.WithFileProgress(ctx, bp.file), body.Media, body.IDs, bp.title)
		},
	})
	if ok {
		a.accepted(w, jid, existing, nil)
	}
}

// bulkProgress shows a bulk Delete (Locally) on its job, title by title and, within a
// title, file by file: "Lights · title 3 of 10 · file 41 of 327". Both callbacks come
// from the job's own goroutine, one at a time.
type bulkProgress struct {
	p                *jobs.Progress
	done, total      int
	name             string
	fileDone, fileOf int
}

func (b *bulkProgress) title(done, total int, name string) {
	b.done, b.total, b.name, b.fileDone, b.fileOf = done, max(total, 1), name, 0, 0
	b.show()
}

func (b *bulkProgress) file(done, total int) {
	b.fileDone, b.fileOf = done, total
	b.show()
}

func (b *bulkProgress) show() {
	if b.done >= b.total || b.name == "" {
		b.p.Set(float64(b.done)/float64(b.total), "Finishing up")
		return
	}
	pct := float64(b.done) / float64(b.total)
	msg := fmt.Sprintf("%s · title %d of %d", b.name, b.done+1, b.total)
	if b.fileOf > 0 {
		pct += float64(b.fileDone) / float64(b.fileOf) / float64(b.total)
		if b.fileDone < b.fileOf {
			msg += fmt.Sprintf(" · file %d of %d", b.fileDone+1, b.fileOf)
		}
	}
	b.p.Set(pct, msg)
}

// handleDebridBringBackMovie marks a film's tracks served from TorBox to come back to
// local disk ({"version_ids": [...]}, none = all) and starts the film's search. It
// answers how many were marked, the search's job, and the title's TorBox panel.
func (a *api) handleDebridBringBackMovie(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok || a.deps.Automation == nil {
		if ok {
			a.writeError(w, http.StatusServiceUnavailable, "automation isn't available")
		}
		return
	}
	var body struct {
		VersionIDs []int64 `json:"version_ids"`
	}
	if !a.decodeOptionalJSON(w, r, &body) {
		return
	}
	n, err := a.deps.Automation.BringBackMovie(r.Context(), id, body.VersionIDs)
	if err != nil {
		a.debridBringBackErr(w, err)
		return
	}
	out := map[string]any{"marked": n}
	if n > 0 {
		if q, err := a.enqueueMovie(r, id, a.movieSearchJob(id)); err == nil && q.JobID > 0 {
			out["job_id"] = q.JobID
		}
	}
	files, err := a.deps.Debrid.MovieFiles(r.Context(), id)
	if err != nil {
		a.debridAnswer(w, nil, err)
		return
	}
	out["files"] = files
	a.writeJSON(w, http.StatusOK, out)
}

// handleDebridBringBackSeries marks a show's episodes served from TorBox to come back to
// local disk ({"season": 1, "episode": 2} / {"season": 1} / {}) and starts the show's
// search.
func (a *api) handleDebridBringBackSeries(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok || a.deps.Automation == nil {
		if ok {
			a.writeError(w, http.StatusServiceUnavailable, "automation isn't available")
		}
		return
	}
	var body struct {
		Season  *int `json:"season"`
		Episode int  `json:"episode"`
	}
	if !a.decodeOptionalJSON(w, r, &body) {
		return
	}
	season := -1
	if body.Season != nil {
		season = *body.Season
	}
	n, err := a.deps.Automation.BringBackSeries(r.Context(), id, season, body.Episode)
	if err != nil {
		a.debridBringBackErr(w, err)
		return
	}
	out := map[string]any{"marked": n}
	if n > 0 {
		if jid, _, err := a.submit(r, a.seriesSearchJob(id)); err == nil && jid > 0 {
			out["job_id"] = jid
		}
	}
	files, err := a.deps.Debrid.SeriesFiles(r.Context(), id)
	if err != nil {
		a.debridAnswer(w, nil, err)
		return
	}
	out["files"] = files
	a.writeJSON(w, http.StatusOK, out)
}

func (a *api) debridBringBackErr(w http.ResponseWriter, err error) {
	if errors.Is(err, movies.ErrNotFound) || errors.Is(err, series.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "not found")
		return
	}
	if errors.Is(err, automation.ErrNotMonitored) {
		a.writeError(w, http.StatusConflict, err.Error())
		return
	}
	a.debridAnswer(w, nil, err)
}
