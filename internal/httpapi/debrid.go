package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/jobs"
	"github.com/tristenlammi/arrmada/internal/requests"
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
	// Dismiss a TorBox removal that failed, from the card (admin).
	mux.HandleFunc("DELETE /api/v1/debrid/cleanup/{torrent}", a.requireRole(auth.RoleAdmin, a.debridRoute(a.handleDebridDismissCleanup)))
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
		a.writeError(w, http.StatusBadRequest, err.Error())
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

// handleDebridSweep checks the whole library now, as a job.
func (a *api) handleDebridSweep(w http.ResponseWriter, r *http.Request) {
	s := a.deps.Debrid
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
