package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tristenlammi/arrmada/internal/adultfilter"
	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/download"
	"github.com/tristenlammi/arrmada/internal/jobs"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/requests"
	"github.com/tristenlammi/arrmada/internal/series"
)

// Paging for GET /api/v1/requests: a page of 50 unless asked, never more than 200.
const (
	requestsPageDefault = 50
	requestsPageMax     = 200
	// requestNoteMax is the longest note a requester can attach, in characters.
	requestNoteMax = 500
)

// handleListRequests lists requests. Staff see everyone's; anyone else sees their own and
// the ones they follow, whatever the query asks — the scope is forced here.
//
//	GET /api/v1/requests?section=needs_approval|in_progress|ready|declined|all|strip
//	                    &limit=&offset=&media_type=movie|series|book&q=&status=
//	                    &ready_within_days=&mine=1
//
// It answers {requests, counts, total, auto_approve, client_health}. With no section and
// no limit it is the old list: everything, newest first, unpaged. section=strip is the
// Discover strip (requests.Service.Strip).
func (a *api) handleListRequests(w http.ResponseWriter, r *http.Request) {
	u, ok := userFrom(r)
	if !ok || u == nil {
		a.writeError(w, http.StatusUnauthorized, "sign in first")
		return
	}
	staff := u.Role.AtLeast(auth.RoleManager)
	q := r.URL.Query()
	section := q.Get("section")
	f := requests.ListFilter{Status: q.Get("status"), MediaType: q.Get("media_type"), Query: q.Get("q")}
	// mine=1 narrows staff to their own and followed requests too (Discover's "Ready for
	// you"); everyone else is always narrowed.
	if !staff || q.Get("mine") == "1" {
		f.UserID, f.IncludeJoined = u.ID, true
	}
	// ready_within_days keeps only ready requests stamped in the last N days.
	if n, perr := strconv.Atoi(q.Get("ready_within_days")); perr == nil && n > 0 {
		f.ReadyWithinDays = min(n, 365)
	}
	switch f.MediaType {
	case "", "movie", "series", "book":
	default:
		a.writeError(w, http.StatusBadRequest, "media_type must be movie, series or book")
		return
	}
	var (
		list  []requests.Request
		total int
		err   error
	)
	if section == "strip" {
		list, err = a.deps.Requests.Strip(r.Context(), u.ID, staff)
		total = len(list)
	} else {
		if !requests.ValidSection(section) {
			a.writeError(w, http.StatusBadRequest, "unknown section")
			return
		}
		f.Section = section
		if (section != "" && section != requests.SectionAll) || q.Has("limit") {
			f.Limit = requestsPageDefault
			if n, perr := strconv.Atoi(q.Get("limit")); perr == nil && n > 0 {
				f.Limit = min(n, requestsPageMax)
			}
			if n, perr := strconv.Atoi(q.Get("offset")); perr == nil && n > 0 {
				f.Offset = n
			}
		}
		list, total, err = a.deps.Requests.List(r.Context(), f)
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not list requests")
		return
	}
	// The counts ignore the section: every tab shows its own number.
	counts, err := a.deps.Requests.Counts(r.Context(), f)
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not count requests")
		return
	}
	queueKnown := a.trackRequests(r, list)
	if staff {
		// What approving each waiting one would grab — never for anyone else.
		a.deps.Requests.AttachPreviews(r.Context(), list)
	}
	shapeRequests(list, staff)
	a.markTorBoxRequests(r.Context(), list, staff)
	a.writeJSON(w, http.StatusOK, map[string]any{
		"requests":     list,
		"counts":       counts,
		"total":        total,
		"auto_approve": u.AutoApprove, // this viewer's own auto-approve, every type
		// and per type ("movie,series"), which is what their next request follows
		"auto_approve_types": u.AutoApproval().String(),
		"client_health":      queueHealth{OK: queueKnown},
	})
}

// handleGetRequest is one request with its tracking. Staff can open any, and see who
// follows it; anyone else only one they made or follow (404 otherwise, the same answer
// as for a request that doesn't exist).
//
//	GET /api/v1/requests/{id}
func (a *api) handleGetRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	u, ok := userFrom(r)
	if !ok || u == nil {
		a.writeError(w, http.StatusUnauthorized, "sign in first")
		return
	}
	staff := u.Role.AtLeast(auth.RoleManager)
	req, err := a.deps.Requests.Detail(r.Context(), id, u.ID, staff)
	if errors.Is(err, requests.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "request not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not load request")
		return
	}
	list := []requests.Request{req}
	queueKnown := a.trackRequests(r, list)
	if staff {
		a.deps.Requests.AttachPreviews(r.Context(), list)
	}
	shapeRequests(list, staff)
	a.markTorBoxRequests(r.Context(), list, staff)
	a.writeJSON(w, http.StatusOK, map[string]any{"request": list[0], "client_health": queueHealth{OK: queueKnown}})
}

// handleUnsubscribeRequest stops the caller following someone else's request: they hear
// nothing more about it and it leaves their list. 404 when they don't follow it.
//
//	DELETE /api/v1/requests/{id}/subscription
func (a *api) handleUnsubscribeRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	u, ok := userFrom(r)
	if !ok || u == nil {
		a.writeError(w, http.StatusUnauthorized, "sign in first")
		return
	}
	if err := a.deps.Requests.Unsubscribe(r.Context(), id, u.ID); err != nil {
		if errors.Is(err, requests.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "you don't follow that request")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not stop following the request")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleBulkRequests approves or declines up to 100 pending requests at once, or deletes up
// to 100 requests of any status (staff only, as the route is: the same as deleting one as
// staff, so the library is left alone). Each is handled on its own, so the answer says how
// each one went: {results: [{id, ok, error}]}. A delete with stop_looking also stops
// looking for the titles the requests were for, where nothing else still asks for them
// (requests.DeleteAndStopLooking), and says what it did to each: {titles: [...]}.
//
//	POST /api/v1/requests/bulk {action: approve|decline|delete, ids, quality_profile?, reason?, stop_looking?}
func (a *api) handleBulkRequests(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action         string  `json:"action"`
		IDs            []int64 `json:"ids"`
		QualityProfile string  `json:"quality_profile"`
		Reason         string  `json:"reason"`       // declines: what each requester is told
		StopLooking    bool    `json:"stop_looking"` // deletes: also unmonitor / turn searching off
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	reason, ok := declineReason(w, a, req.Reason)
	if !ok {
		return
	}
	if req.Action != requests.BulkApprove && req.Action != requests.BulkDecline && req.Action != requests.BulkDelete {
		a.writeError(w, http.StatusBadRequest, "action must be approve, decline or delete")
		return
	}
	// Each id once, in the order given.
	seen := map[int64]bool{}
	var ids []int64
	for _, id := range req.IDs {
		if id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		a.writeError(w, http.StatusBadRequest, "ids is required")
		return
	}
	if len(ids) > requests.BulkMax {
		a.writeError(w, http.StatusBadRequest, "at most 100 requests at once")
		return
	}
	u, _ := userFrom(r)
	var by int64
	var byName string
	if u != nil {
		by, byName = u.ID, u.Username
	}
	if req.Action == requests.BulkDelete && req.StopLooking {
		results, titles := a.deps.Requests.DeleteAndStopLooking(r.Context(), ids)
		a.writeJSON(w, http.StatusOK, map[string]any{"results": results, "titles": titles})
		return
	}
	results := a.deps.Requests.Bulk(r.Context(), req.Action, ids, req.QualityProfile, reason, by, byName)
	a.writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// trackRequests works out where each request has got to — searching, downloading (with
// progress), importing, ready — from the acquisition record, reading the download queue
// only when something on the page could be in flight. It reports whether the queue was
// known: when the client can't be read the cards say the status is unknown rather than
// "Searching", and a requester is told only that, never which client or why. A queue
// that can't be read never fails the page.
func (a *api) trackRequests(r *http.Request, list []requests.Request) bool {
	var queue []download.Item
	known := true
	if requests.NeedsQueue(list) {
		snap, ok, _ := a.queueSnapshot(r.Context())
		queue, known = snap.Items, ok
	}
	a.deps.Requests.Track(r.Context(), list, queue, known)
	viewer, _ := userFrom(r)
	a.setRequestWatchLinks(r.Context(), list, viewer) // Watch buttons on delivered ones
	return known
}

// shapeRequests readies requests for the viewer. Staff get the library item each became
// (for "Open in library"). A requester never sees another person: on a request they only
// follow, the owner's id, name and note are cleared. Nor do they see what Arrmada would
// grab for it: the release preview is staff's alone.
func shapeRequests(list []requests.Request, staff bool) {
	for i := range list {
		if staff {
			list[i].LibraryID = list[i].InLibrary()
			continue
		}
		list[i].Preview, list[i].Grab = nil, nil
		list[i].LibraryID = 0
		// Who decided is for staff; the requester reads the decision and its reason.
		list[i].DecidedBy, list[i].DecidedByName = 0, ""
		if list[i].Relation != requests.RelationOwner {
			list[i].RequestedBy, list[i].RequestedByName, list[i].Note = 0, "", ""
		}
	}
}

func (a *api) handleCreateRequest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MediaType      string `json:"media_type"`
		TMDBID         int    `json:"tmdb_id"`
		OLKey          string `json:"ol_key"`
		Title          string `json:"title"`
		Author         string `json:"author"`
		Year           int    `json:"year"`
		PosterURL      string `json:"poster_url"`
		Overview       string `json:"overview"`
		Note           string `json:"note"`
		QualityProfile string `json:"quality_profile"`
		Formats        string `json:"formats"` // books: ebook | audiobook | both; absent = the default profile's editions
		// Seasons a series request asks for; empty or absent is the whole show. Ignored
		// for movies and books.
		Seasons []int `json:"seasons"`
	}
	if !a.decodeJSON(w, r, &req) {
		return
	}
	// The note is the requester's word to whoever decides; keep it to a short message.
	req.Note = strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(req.Note) > requestNoteMax {
		a.writeError(w, http.StatusBadRequest, "the note can be at most 500 characters")
		return
	}
	u, _ := userFrom(r)
	staff := u.Role.AtLeast(auth.RoleManager)
	// The quality profile is staff's choice (the Discover picker, or the approve sheet).
	// A requester's is dropped rather than refused: staff pick one when they approve, and
	// their auto-approve must not let them choose what Arrmada grabs. A book's Read/Listen
	// choice is its formats, which set its profile on their own.
	if !staff {
		req.QualityProfile = ""
	}
	in := requests.Request{
		MediaType: req.MediaType, TMDBID: req.TMDBID, OLKey: req.OLKey, Title: req.Title, Author: req.Author, Year: req.Year,
		PosterURL: req.PosterURL, Overview: req.Overview, Note: req.Note, QualityProfile: req.QualityProfile, Formats: req.Formats,
		RequestedBy: u.ID, RequestedByName: u.Username,
	}
	if in.MediaType == "series" {
		in.Seasons = req.Seasons
	}
	// Canonicalize display metadata from the TMDB id. Title/poster/overview came
	// straight from the client, so a requester could submit movie X's id dressed in
	// harmless movie Y's title and poster — and the manager would approve what the
	// spoofed card showed. Best-effort: if the lookup fails, the client values stand
	// (the approval flow re-fetches by id anyway, so the LIBRARY was never spoofable).
	if (in.MediaType == "movie" || in.MediaType == "series") && in.TMDBID > 0 && a.deps.Discovery != nil {
		if d, derr := a.deps.Discovery.MediaDetails(r.Context(), in.MediaType, in.TMDBID); derr == nil && d != nil {
			// The adult filter is always on: a title TMDB flags adult can't be asked for,
			// even by calling the API directly with its id.
			if d.Adult {
				a.writeError(w, http.StatusNotFound, "That title isn't available.")
				return
			}
			if d.Title != "" {
				in.Title = d.Title
			}
			if d.Year > 0 {
				in.Year = d.Year
			}
			if d.PosterURL != "" {
				in.PosterURL = d.PosterURL
			}
			if d.Overview != "" {
				in.Overview = d.Overview
			}
			// The show's season list, so the request can be split against what's already
			// covered. Without it (TMDB unreachable) a whole-show ask stays whole.
			if in.MediaType == "series" && len(d.Seasons) > 0 {
				in.KnownSeasons = make([]int, 0, len(d.Seasons))
				for _, sn := range d.Seasons {
					in.KnownSeasons = append(in.KnownSeasons, sn.Number)
				}
			}
		}
	}
	// A book's cover is fetched and shown to staff and listening apps later, so a
	// requester's own URL would be a way to make Arrmada fetch whatever they like. Only a
	// cover on a catalogue's own image host is kept (what Books Discover showed them).
	if in.MediaType == "book" && !catalogueCoverURL(in.PosterURL) {
		in.PosterURL = ""
	}
	// The same filter Discover applies, on whatever title the request ended up with (the
	// client's own, if the lookup above failed).
	if adultfilter.Matches(in.Title) {
		a.writeError(w, http.StatusNotFound, "That title isn't available.")
		return
	}
	// Auto-approve is a per-user property: this requester's request skips the queue
	// only if their account is set to auto-approve.
	// Staff are never held to request limits.
	created, subscribed, err := a.deps.Requests.Create(r.Context(), in, requests.CreateOptions{
		AutoApprove: u.AutoApproves(in.MediaType), QuotaExempt: staff,
	})
	var over *requests.ErrQuotaExceeded
	if errors.As(err, &over) {
		a.writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"status": "error", "message": quotaMessage(over), "code": "quota",
			"kind": over.Kind, "limit": over.Limit, "used": over.Used, "resets_at": over.ResetsAt.UTC().Format(time.RFC3339),
		})
		return
	}
	if errors.Is(err, requests.ErrExists) {
		// Only reachable when the duplicate row vanished between detection and
		// re-fetch — vanishingly rare; the normal duplicate path subscribes instead.
		a.writeError(w, http.StatusConflict, "that title has already been requested")
		return
	}
	if errors.Is(err, requests.ErrAlreadyAvailable) {
		a.writeError(w, http.StatusConflict, "those seasons are already in the library")
		return
	}
	// A declined title asked for again needs a note; the answer says why it was declined
	// so the sheet can show it next to the note box.
	var needs *requests.NeedsNoteError
	if errors.As(err, &needs) {
		a.writeJSON(w, http.StatusConflict, map[string]any{
			"status": "error", "message": err.Error(), "code": "needs_note", "decline_reason": needs.DeclineReason,
		})
		return
	}
	if err != nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// subscribed=true means the caller was attached to an existing request rather
	// than creating (or resurrecting) one. Shaped like any list row: a requester who only
	// follows it never sees who asked, their note, or who decided.
	created.Relation = requests.RelationOwner
	if created.RequestedBy != u.ID {
		created.Relation = requests.RelationSubscriber
	}
	list := []requests.Request{created}
	shapeRequests(list, staff)
	a.writeJSON(w, http.StatusOK, map[string]any{"request": list[0], "subscribed": subscribed})
}

func (a *api) handleApproveRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		QualityProfile string `json:"quality_profile"`
		// Seasons trims a series request on approve: only these (a subset of what it
		// asked for) are monitored. Empty or absent approves it as asked.
		Seasons []int `json:"seasons"`
		// FolderID is the library folder chosen for the title (staff only — this route
		// is); absent lets the folder rules pick.
		FolderID *int64 `json:"folder_id"`
		// GrabPreview is "Approve & grab this": grab the release the preview found (see
		// requests.ApproveOptions). PreviewCheckedAt is the preview the approver saw.
		GrabPreview      bool  `json:"grab_preview"`
		PreviewCheckedAt int64 `json:"preview_checked_at"`
	}
	if r.Body != nil {
		// Bound optional JSON bodies so malformed clients cannot consume unbounded memory.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			if _, ok := err.(*http.MaxBytesError); ok {
				a.writeError(w, http.StatusRequestEntityTooLarge, "request body is too large")
			} else {
				a.writeError(w, http.StatusBadRequest, "invalid JSON body")
			}
			return
		}
	}
	if req.GrabPreview && req.PreviewCheckedAt <= 0 {
		// Approve & grab names the preview the approver saw, so a newer one is never
		// grabbed unseen.
		a.writeError(w, http.StatusBadRequest, "preview_checked_at is required with grab_preview")
		return
	}
	o := requests.ApproveOptions{Profile: req.QualityProfile, Seasons: req.Seasons, FolderID: req.FolderID,
		GrabPreview: req.GrabPreview, PreviewAt: req.PreviewCheckedAt}
	if u, ok := userFrom(r); ok {
		o.DecidedBy, o.DecidedByName = u.ID, u.Username
	}
	updated, err := a.deps.Requests.Approve(r.Context(), id, o)
	if errors.Is(err, requests.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "request not found")
		return
	}
	if errors.Is(err, requests.ErrUnknownProfile) {
		a.writeError(w, http.StatusBadRequest, "unknown quality profile")
		return
	}
	if errors.Is(err, requests.ErrProfileMedia) {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, requests.ErrSeasonsNotRequested) {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, requests.ErrPreviewChanged) {
		a.writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, movies.ErrUnknownFolder) || errors.Is(err, series.ErrUnknownFolder) {
		a.writeError(w, http.StatusBadRequest, "that library folder doesn't exist — reload and pick again")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	a.writeJSON(w, http.StatusOK, updated)
}

// handleRequestPreview checks again what approving a pending request would grab, as a job
// the sheet follows ("Checking indexers…"): the preview was missing or old, or staff
// picked another quality profile. Paced with every other preview (requests/preview.go).
//
//	POST /api/v1/requests/{id}/preview {quality_profile?}  → 202 {job_id, existing}
func (a *api) handleRequestPreview(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		QualityProfile string `json:"quality_profile"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			a.writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	req, err := a.deps.Requests.Get(r.Context(), id)
	if errors.Is(err, requests.ErrNotFound) {
		a.writeError(w, http.StatusNotFound, "request not found")
		return
	}
	if err != nil {
		a.writeError(w, http.StatusInternalServerError, "could not load request")
		return
	}
	if req.Status != requests.StatusPending {
		a.writeError(w, http.StatusConflict, "only a request waiting for approval has a release preview")
		return
	}
	profile := body.QualityProfile
	svc := a.deps.Requests
	jobID, existing, ok := a.submitOr503(w, r, jobs.Spec{
		Kind: "request.preview", Target: requests.PreviewJobTarget(id), Class: jobs.ClassRequestPreview, Timeout: requests.PreviewJobTimeout,
		Fn: func(ctx context.Context, p *jobs.Progress) (any, error) {
			pv, err := svc.RefreshPreview(ctx, id, profile, p)
			if err != nil {
				return nil, err
			}
			if pv.Result != nil {
				p.SetMessage(previewMessage(*pv.Result))
			}
			return map[string]any{"state": pv.State, "checked_at": pv.CheckedAt}, nil
		},
	})
	if !ok {
		return
	}
	a.accepted(w, jobID, existing, nil)
}

// previewMessage is a finished preview in one line, for the job's message.
func previewMessage(p automation.Preview) string {
	switch p.Outcome {
	case automation.PreviewFound:
		if len(p.Releases) == 1 {
			return "Would grab " + p.Releases[0].Title
		}
		return fmt.Sprintf("Would grab %d releases", len(p.Releases))
	case automation.PreviewUnavailable:
		return "Indexers unavailable"
	case automation.PreviewBusy:
		return "Being searched right now — checked again shortly"
	case automation.PreviewNotWanted:
		return "Nothing to look for"
	}
	return "Nothing found yet"
}

func (a *api) handleDeclineRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	// The body is optional: {reason} is what the requester is told.
	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			a.writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	}
	reason, ok := declineReason(w, a, body.Reason)
	if !ok {
		return
	}
	o := requests.DeclineOptions{Reason: reason}
	if u, ok := userFrom(r); ok {
		o.DecidedBy, o.DecidedByName = u.ID, u.Username
	}
	if err := a.deps.Requests.Decline(r.Context(), id, o); err != nil {
		if errors.Is(err, requests.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "request not found")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not decline request")
		return
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"status": "declined"})
}

// declineReason trims a decline reason and refuses one over requests.DeclineReasonMax
// characters with 400 (ok=false: the answer has been written).
func declineReason(w http.ResponseWriter, a *api, raw string) (string, bool) {
	reason := strings.TrimSpace(raw)
	if utf8.RuneCountInString(reason) > requests.DeclineReasonMax {
		a.writeError(w, http.StatusBadRequest, "the reason can be at most 280 characters")
		return "", false
	}
	return reason, true
}

func (a *api) handleDeleteRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := a.pathID(w, r)
	if !ok {
		return
	}
	// Managers can delete anything; everyone else may only withdraw their own
	// request while it's still pending. (The route admits any signed-in requester,
	// so ownership must be checked here.)
	if u, ok := userFrom(r); ok && !u.Role.AtLeast(auth.RoleManager) {
		req, err := a.deps.Requests.Get(r.Context(), id)
		if errors.Is(err, requests.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "request not found")
			return
		}
		if err != nil {
			a.writeError(w, http.StatusInternalServerError, "could not load request")
			return
		}
		if req.RequestedBy != u.ID || req.Status != requests.StatusPending {
			a.writeError(w, http.StatusForbidden, "you can only withdraw your own pending requests")
			return
		}
	}
	if err := a.deps.Requests.Delete(r.Context(), id); err != nil {
		if errors.Is(err, requests.ErrNotFound) {
			a.writeError(w, http.StatusNotFound, "request not found")
			return
		}
		a.writeError(w, http.StatusInternalServerError, "could not delete request")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
