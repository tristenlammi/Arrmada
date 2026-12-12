package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/connstatus"
	"github.com/tristenlammi/arrmada/internal/download"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/netsafe"
)

// indexerView is an indexer as the Indexers page reads it: its settings (secrets are
// never marshalled) and how it has been answering.
type indexerView struct {
	indexer.Indexer
	Status *indexerStatus `json:"status,omitempty"`
	// CapsSummary is what the indexer last said it supports, e.g. "Movies (imdbid,
	// tmdbid) · TV (tvdbid, season, ep) · 23 categories"; absent until read.
	CapsSummary string `json:"caps_summary,omitempty"`
}

// indexerStatus is the row's dot and its one line of detail. State is ok, failing (it
// failed last time; sweeps still ask it), backing_off (sweeps leave it alone until
// backoff_until), disabled, or unknown (not asked since it was added or edited). Times
// are omitted when they never happened. last_error is redacted before it's stored.
type indexerStatus struct {
	State               string     `json:"state"`
	LastOKAt            *time.Time `json:"last_ok_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	LastErrorAt         *time.Time `json:"last_error_at,omitempty"`
	FailingSince        *time.Time `json:"failing_since,omitempty"`
	BackoffUntil        *time.Time `json:"backoff_until,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	Queries24h          int        `json:"queries_24h"`
	Failures24h         int        `json:"failures_24h"`
}

// statusFor builds an indexer's status for the page.
func statusFor(idx indexer.Indexer, st connstatus.State, counts connstatus.Counts, now time.Time) *indexerStatus {
	out := &indexerStatus{
		State:               st.Phase(now),
		LastOKAt:            timePtr(st.LastOKAt),
		LastError:           st.LastError,
		LastErrorAt:         timePtr(st.LastErrorAt),
		FailingSince:        timePtr(st.FailingSince),
		ConsecutiveFailures: st.ConsecutiveFailures,
		Queries24h:          counts.Queries,
		Failures24h:         counts.Failures,
	}
	if now.Before(st.BackoffUntil) {
		out.BackoffUntil = timePtr(st.BackoffUntil)
	}
	if !idx.Enabled {
		// Nothing asks a disabled indexer, so its last state is history, not health.
		out.State = "disabled"
		out.BackoffUntil = nil
	}
	return out
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (a *api) handleListIndexers(w http.ResponseWriter, r *http.Request) {
	list, err := a.deps.Indexers.List(r.Context())
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not list indexers")
		return
	}
	// The route is staff-only already; the status (error text included) is kept to
	// managers here too, so a looser route later can't leak it.
	u, _ := userFrom(r)
	withStatus := u != nil && u.Role.AtLeast(auth.RoleManager)
	now := time.Now()
	out := make([]indexerView, 0, len(list))
	for _, idx := range list {
		v := indexerView{Indexer: idx, CapsSummary: idx.CapsSummary()}
		if withStatus {
			st, counts, _ := a.deps.Indexers.Status(idx.ID)
			v.Status = statusFor(idx, st, counts, now)
		}
		out = append(out, v)
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"indexers": out})
}

type createIndexerRequest struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	URL        string `json:"url"`
	APIKey     string `json:"api_key"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	Categories []int  `json:"categories"`
	// SearchCategories is a Torznab/Newznab indexer's choice per kind of search (see
	// indexer.Indexer.SearchCategories). Left out (or null) on update: unchanged.
	SearchCategories map[string][]int `json:"search_categories"`
	MediaTypes       []string         `json:"media_types"`
	Priority         int              `json:"priority"`
	MinSeeders       int              `json:"min_seeders"`
	SeedEnabled      *bool            `json:"seed_enabled"`
	SeedRatio        float64          `json:"seed_ratio"`
	SeedHours        int              `json:"seed_hours"`
	// SeedUseGlobal seeds to the global seed goal instead of SeedRatio/SeedHours. nil on
	// create: on it while a global goal is set; nil on update: unchanged.
	SeedUseGlobal *bool `json:"seed_use_global"`
	Enabled       *bool `json:"enabled"`
}

func (a *api) handleCreateIndexer(w http.ResponseWriter, r *http.Request) {
	var req createIndexerRequest
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if req.Name == "" {
		a.writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if msg := seedGoalProblem(&req.SeedRatio, &req.SeedHours); msg != "" {
		a.writeError(w, http.StatusBadRequest, msg)
		return
	}
	kind := indexer.Kind(req.Kind)
	switch kind {
	case indexer.KindNewznab:
		// Without a usenet client nothing could download what it finds. Existing Newznab
		// rows can still be edited or deleted; they just aren't searched until one is added.
		if !a.usenetClient(r.Context()) {
			a.writeError(w, http.StatusBadRequest, errNeedsUsenetClient)
			return
		}
		if req.URL == "" {
			a.writeError(w, http.StatusBadRequest, "url is required for newznab indexers")
			return
		}
	case indexer.KindTorznab:
		if req.URL == "" {
			a.writeError(w, http.StatusBadRequest, "url is required for torznab indexers")
			return
		}
	case indexer.KindTorrentLeech:
		if req.Username == "" || req.Password == "" {
			a.writeError(w, http.StatusBadRequest, "username and password are required for torrentleech")
			return
		}
	case indexer.KindX1337:
		// Public — no credentials; URL optional (mirror).
	default:
		a.writeError(w, http.StatusBadRequest, unknownKindMessage(kind, "unknown indexer kind"))
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	seedEnabled := true
	if req.SeedEnabled != nil {
		seedEnabled = *req.SeedEnabled
	}
	// Seeding with no ratio AND no time goal means "seed forever" — the torrent is never
	// removed and its data occupies the downloads dir permanently, the single biggest way
	// to fill a cache drive. Default a NEW indexer to a time-only goal; time-only (rather
	// than a ratio) can never remove a torrent early and breach a private tracker's
	// minimum-seed-time rule. Editing an indexer respects whatever is sent, so 0/0 stays
	// deliberately selectable.
	//
	// "Use the global default" is its own choice (seed_use_global), always honoured when
	// sent. A new indexer that doesn't say and sends no goal of its own starts on it only
	// while the global goal has a time (SafeForNew); otherwise it gets the time-only
	// default as before.
	seedRatio, seedHours := req.SeedRatio, req.SeedHours
	useGlobal := req.SeedUseGlobal != nil && *req.SeedUseGlobal
	if req.SeedUseGlobal == nil && seedRatio == 0 && seedHours == 0 && a.seedDefault(r.Context()).SafeForNew() {
		useGlobal = true
	}
	if kind == indexer.KindNewznab {
		// Usenet never seeds; a seed goal on a usenet indexer would only mislead.
		seedEnabled, seedRatio, seedHours, useGlobal = false, 0, 0, false
	}
	if useGlobal {
		seedRatio, seedHours = 0, 0
	}
	if seedEnabled && !useGlobal && seedRatio == 0 && seedHours == 0 {
		seedHours = indexer.DefaultSeedHours
	}

	if fixedSite(kind) {
		req.URL = "" // never used, so never kept (see savedSecretMoves)
	}
	searchCats := indexer.NormalizeSearchCategories(req.SearchCategories)
	created, err := a.deps.Indexers.Create(r.Context(), indexer.Indexer{
		Name:             req.Name,
		Kind:             kind,
		URL:              req.URL,
		APIKey:           req.APIKey,
		Username:         req.Username,
		Password:         req.Password,
		Categories:       req.Categories,
		SearchCategories: searchCats,
		MediaTypes:       req.MediaTypes,
		Priority:         req.Priority,
		MinSeeders:       req.MinSeeders,
		SeedEnabled:      seedEnabled,
		SeedRatio:        seedRatio,
		SeedHours:        seedHours,
		SeedUseGlobal:    useGlobal,
		Enabled:          enabled,
	})
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not create indexer")
		return
	}
	a.writeJSON(w, http.StatusCreated, created)
}

// errNeedsUsenetClient is why a usenet (Newznab) indexer can't be added yet.
const errNeedsUsenetClient = "Add SABnzbd in Settings → Connections first: without a usenet download client, nothing a usenet indexer finds can be downloaded"

// usenetClient reports whether a usenet download client is set up, so usenet releases can
// be downloaded.
func (a *api) usenetClient(ctx context.Context) bool {
	return a.deps.Downloads.HasTransport(ctx, download.TransportUsenet)
}

func (a *api) handleUpdateIndexer(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req createIndexerRequest
	if !a.decodeJSON(w, r, &req) {
		return
	}
	old, err := a.deps.Indexers.Get(r.Context(), id)
	if errors.Is(err, indexer.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "indexer not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not update indexer")
		return
	}
	// A row synced from Prowlarr takes its name, address and key from Prowlarr: an edit
	// here would only be undone by the next sync, and its address is how the sync finds it.
	// Everything else on it is the owner's to change.
	if old.ProwlarrID > 0 {
		req.Name, req.Kind, req.URL, req.APIKey = old.Name, string(old.Kind), old.URL, ""
	}
	if req.Name == "" {
		a.writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	// Only a changed value is checked: a goal saved before the bounds existed mustn't stop
	// every other edit to the row.
	var ratioSent *float64
	var hoursSent *int
	if req.SeedRatio != old.SeedRatio {
		ratioSent = &req.SeedRatio
	}
	if req.SeedHours != old.SeedHours {
		hoursSent = &req.SeedHours
	}
	if msg := seedGoalProblem(ratioSent, hoursSent); msg != "" {
		a.writeError(w, http.StatusBadRequest, msg)
		return
	}
	kind := indexer.Kind(req.Kind)
	switch kind {
	case indexer.KindTorznab, indexer.KindNewznab, indexer.KindTorrentLeech, indexer.KindX1337:
	default:
		a.writeError(w, http.StatusBadRequest, unknownKindMessage(kind, "invalid kind"))
		return
	}
	// A blank key or password keeps the saved one, which only ever goes to the address it
	// was saved for.
	if msg := savedSecretMoves(kind, req.URL, req.APIKey, req.Password, old); msg != "" {
		a.writeError(w, http.StatusBadRequest, msg)
		return
	}
	if fixedSite(kind) {
		req.URL = ""
	}
	// Turning a row into a usenet indexer is adding one, and needs a usenet client the same.
	if kind == indexer.KindNewznab && old.Kind != indexer.KindNewznab && !a.usenetClient(r.Context()) {
		a.writeError(w, http.StatusBadRequest, errNeedsUsenetClient)
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	seedEnabled := true
	if req.SeedEnabled != nil {
		seedEnabled = *req.SeedEnabled
	}
	// Left out, the row keeps its choice: an edit made without it (an older page, a scope
	// pill) mustn't switch an indexer to or from the global goal.
	useGlobal := old.SeedUseGlobal
	if req.SeedUseGlobal != nil {
		useGlobal = *req.SeedUseGlobal
	}
	if kind == indexer.KindNewznab {
		useGlobal = false
	}
	// Left out, the row keeps its category choices the same way: an older page (or a scope
	// pill) saving the rest of the row mustn't put every kind back on Automatic.
	searchCats := old.SearchCategories
	if req.SearchCategories != nil {
		searchCats = indexer.NormalizeSearchCategories(req.SearchCategories)
	}

	err = a.deps.Indexers.Update(r.Context(), indexer.Indexer{
		ID:               id,
		Name:             req.Name,
		Kind:             kind,
		URL:              req.URL,
		APIKey:           req.APIKey, // blank = keep existing
		Username:         req.Username,
		Password:         req.Password, // blank = keep existing
		Categories:       req.Categories,
		SearchCategories: searchCats,
		MediaTypes:       req.MediaTypes,
		Priority:         req.Priority,
		MinSeeders:       req.MinSeeders,
		SeedEnabled:      seedEnabled,
		SeedRatio:        req.SeedRatio,
		SeedHours:        req.SeedHours,
		SeedUseGlobal:    useGlobal,
		Enabled:          enabled,
	})
	if errors.Is(err, indexer.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "indexer not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not update indexer")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) handleDeleteIndexer(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	if err := a.deps.Indexers.Delete(r.Context(), id); err != nil {
		if errors.Is(err, indexer.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "indexer not found")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not delete indexer")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleIndexerCategories is what the editor's category picker shows: every category the
// indexer offers (from its last capabilities answer, with names), what Automatic asks for
// each kind of search, and the global setting that switches Automatic on.
func (a *api) handleIndexerCategories(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	out, err := a.deps.Indexers.CategoryChoices(r.Context(), id)
	if errors.Is(err, indexer.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "indexer not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not read the indexer's categories")
		return
	}
	a.writeJSON(w, http.StatusOK, out)
}

func (a *api) handleTestIndexer(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	err := a.deps.Indexers.Test(r.Context(), id)
	if errors.Is(err, indexer.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "indexer not found")
		return
	}
	if err != nil {
		// A failed connection test is a valid result, not a server error.
		a.writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	out := map[string]any{"ok": true}
	if idx, err := a.deps.Indexers.Get(r.Context(), id); err == nil {
		if s := idx.CapsSummary(); s != "" {
			out["caps_summary"] = s
		}
	}
	a.writeJSON(w, http.StatusOK, out)
}

// testIndexerRequest is a createIndexerRequest plus, optionally, the row being edited:
// a blank key or password then means "the one already saved", as it does on Save.
type testIndexerRequest struct {
	createIndexerRequest
	ID int64 `json:"id"`
}

// handleTestIndexerSettings tests settings that may not be saved yet (the Add form, or
// an edit before Save) without creating or changing a row. A key or password typed for
// the test is used for this one check and never stored or logged.
func (a *api) handleTestIndexerSettings(w http.ResponseWriter, r *http.Request) {
	var req testIndexerRequest
	if !a.decodeJSON(w, r, &req) {
		return
	}
	idx := indexer.Indexer{
		Kind: indexer.Kind(req.Kind), Name: req.Name, URL: req.URL, APIKey: req.APIKey,
		Username: req.Username, Password: req.Password, Categories: req.Categories,
	}
	if req.ID > 0 {
		stored, err := a.deps.Indexers.Get(r.Context(), req.ID)
		if errors.Is(err, indexer.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "indexer not found")
			return
		}
		if err != nil {
			a.writeError(w, http.StatusInternalServerError, "could not read indexer")
			return
		}
		// A secret saved for one kind means nothing to another, so it's only filled in
		// for the same kind, and never sent to an address other than its own.
		if stored.Kind == idx.Kind {
			if msg := savedSecretMoves(idx.Kind, idx.URL, idx.APIKey, idx.Password, stored); msg != "" {
				a.writeError(w, http.StatusBadRequest, msg)
				return
			}
			if idx.APIKey == "" {
				idx.APIKey = stored.APIKey
			}
			if idx.Password == "" {
				idx.Password = stored.Password
			}
		}
		if idx.Name == "" {
			idx.Name = stored.Name
		}
	}
	switch idx.Kind {
	case indexer.KindTorznab, indexer.KindNewznab:
		if idx.URL == "" {
			a.writeError(w, http.StatusBadRequest, "url is required for torznab/newznab indexers")
			return
		}
	case indexer.KindTorrentLeech, indexer.KindX1337:
	default:
		a.writeError(w, http.StatusBadRequest, unknownKindMessage(idx.Kind, "unknown indexer kind"))
		return
	}
	if idx.Name == "" {
		idx.Name = string(idx.Kind)
	}
	summary, err := a.deps.Indexers.TestSettings(r.Context(), idx)
	if err != nil {
		a.writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	out := map[string]any{"ok": true}
	if summary != "" {
		out["caps_summary"] = summary
	}
	a.writeJSON(w, http.StatusOK, out)
}

// savedSecretMoves is the refusal ("" = fine) for an edit or test that would send an
// indexer's saved key or password somewhere it wasn't saved for, with the secret left
// blank:
//   - another kind of indexer: a secret saved for one kind is never carried to another
//     (hopping through a site-bound kind would otherwise let a key move address);
//   - a new address. TorrentLeech always talks to its own site, so for a row that stays
//     one the address sends nothing anywhere (and isn't kept);
//     nor does an empty address.
func savedSecretMoves(kind indexer.Kind, newURL, apiKey, password string, stored indexer.Indexer) string {
	keyKept := apiKey == "" && stored.APIKey != ""
	passwordKept := password == "" && stored.Password != ""
	if !keyKept && !passwordKept {
		return ""
	}
	if kind != stored.Kind {
		if keyKept {
			return errKeyForNewKind
		}
		return errPasswordForNewKind
	}
	if fixedSite(kind) || strings.TrimSpace(newURL) == "" || netsafe.SameEndpoint(newURL, stored.URL) {
		return ""
	}
	if keyKept {
		return errKeyForNewAddress
	}
	return errPasswordForNewAddress
}

// fixedSite: the kinds that always talk to their own site, whatever the address says.
func fixedSite(kind indexer.Kind) bool {
	return kind == indexer.KindTorrentLeech
}

// retiredKinds are indexer kinds Arrmada once had a built-in integration for and no longer
// does; saying so (and where to go instead) beats a bare "unknown kind".
var retiredKinds = map[indexer.Kind]string{
	"myanonamouse": "The built-in MyAnonaMouse integration was removed. Add MyAnonaMouse in Prowlarr and let Prowlarr sync it to Arrmada instead.",
}

// unknownKindMessage is the refusal for a kind Arrmada can't use: the retired-kind
// explanation when there is one, else fallback.
func unknownKindMessage(kind indexer.Kind, fallback string) string {
	if msg, ok := retiredKinds[kind]; ok {
		return msg
	}
	return fallback
}

const (
	// errPasswordForNewAddress is errKeyForNewAddress for a saved password.
	errPasswordForNewAddress = "Enter the password again for the new address — the saved password is only sent to the address it was saved for."
	errKeyForNewKind         = "Enter the API key again — a saved key isn't carried over to another kind of indexer."
	errPasswordForNewKind    = "Enter the password again — a saved password isn't carried over to another kind of indexer."
)

// pathID parses the {id} path segment, writing a 400 on failure.
func (a *api) pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	return a.pathValueID(w, r, "id")
}

// pathValueID parses a named path segment as an int64.
func (a *api) pathValueID(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil {
		a.writeError(w, http.StatusBadRequest, "invalid "+name)
		return 0, false
	}
	return id, true
}
