package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/jobs"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/series"
)

// TorBox's manual picker: the TorBox section of Choose release (docs/roadmap/DEBRID.md "As
// built (manual picker)"). Admin only; 404 while TorBox is Off. While Paused the section,
// a release's check and its plan answer (read only); picking needs it On (409).
//
// The section names the releases of the search the admin is looking at by their tokens:
// the download links stay on the server, and a token only works for the title and the
// person it was issued to (and its scope: a film's track, a season, the whole show).

// pickerMaxTokens bounds one listing's tokens (a search answers a few hundred at most).
const pickerMaxTokens = 500

// torboxPickerTimeout bounds a listing, a check or a plan: a few .torrent fetches and TorBox.
const torboxPickerTimeout = 90 * time.Second

func (a *api) registerDebridPickerRoutes(mux *router) {
	for _, media := range []string{"movies", "series"} {
		base := "/api/v1/debrid/" + media + "/{id}/torbox-releases"
		mux.HandleFunc("POST "+base, a.requireRole(auth.RoleAdmin, a.debridRoute(a.pickerHandler(media, a.handlePickerList))))
		mux.HandleFunc("POST "+base+"/check", a.requireRole(auth.RoleAdmin, a.debridRoute(a.pickerHandler(media, a.handlePickerCheck))))
		mux.HandleFunc("POST "+base+"/plan", a.requireRole(auth.RoleAdmin, a.debridRoute(a.pickerHandler(media, a.handlePickerPlan))))
		mux.HandleFunc("POST "+base+"/pick", a.requireRole(auth.RoleAdmin, a.debridRoute(a.pickerHandler(media, a.handlePickerPick))))
	}
}

// pickerReq is what every picker route reads: the path's title and the body.
type pickerReq struct {
	kind  string // automation.ReleaseKindMovie | ReleaseKindSeries
	media string // debrid.MediaMovie | MediaSeries
	id    int64
	body  struct {
		Tokens []string        `json:"tokens"`
		Token  string          `json:"token"`
		Rows   []debrid.RowRef `json:"rows"`
	}
}

func (a *api) pickerHandler(media string, h func(w http.ResponseWriter, r *http.Request, p *pickerReq)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := a.pathID(w, r)
		if !ok {
			return
		}
		p := &pickerReq{id: id, kind: automation.ReleaseKindMovie, media: debrid.MediaMovie}
		if media == "series" {
			p.kind, p.media = automation.ReleaseKindSeries, debrid.MediaSeries
		}
		if !a.decodeJSON(w, r, &p.body) {
			return
		}
		if a.deps.Automation == nil {
			a.writeError(w, http.StatusServiceUnavailable, "grabbing isn't available")
			return
		}
		h(w, r, p)
	}
}

// pickerRelease resolves one token of this title's search.
func (a *api) pickerRelease(w http.ResponseWriter, r *http.Request, p *pickerReq, token string) (automation.PickerRelease, bool) {
	ref, ok := a.resolveRelease(w, r, token, p.kind, p.id)
	if !ok {
		return automation.PickerRelease{}, false
	}
	if _, err := automation.PickerScopeOf(ref); err != nil {
		a.writeError(w, http.StatusBadRequest, err.Error())
		return automation.PickerRelease{}, false
	}
	return automation.PickerRelease{Token: token, Ref: ref}, true
}

// pickerAudio is each local file's audio languages (ISO 639-1) by path, from the library
// index (never a probe), for the picker's "audio lost" warning.
func (a *api) pickerAudio(ctx context.Context, media string, id int64) map[string][]string {
	if a.deps.Convert == nil {
		return nil
	}
	mt := "movie"
	if media == debrid.MediaSeries {
		mt = "episode"
	}
	files, err := a.deps.Convert.AudioFor(ctx, mt, id)
	if err != nil {
		return nil
	}
	out := map[string][]string{}
	for path, fa := range files {
		for _, b := range fa.Badges {
			if b.Code != "" {
				out[path] = append(out[path], b.Code)
			}
		}
	}
	return out
}

// handlePickerList is POST …/torbox-releases {"tokens": [...]}: the search's releases
// TorBox has cached now, each with what picking it would do.
func (a *api) handlePickerList(w http.ResponseWriter, r *http.Request, p *pickerReq) {
	if len(p.body.Tokens) > pickerMaxTokens {
		a.writeError(w, http.StatusBadRequest, "too many releases")
		return
	}
	var rels []automation.PickerRelease
	for _, t := range p.body.Tokens {
		rel, ok := a.pickerRelease(w, r, p, t)
		if !ok {
			return
		}
		rels = append(rels, rel)
	}
	ctx, cancel := context.WithTimeout(r.Context(), torboxPickerTimeout)
	defer cancel()
	list, err := a.deps.Automation.PickerList(ctx, rels, automation.PickerFetches, a.pickerAudio(ctx, p.media, p.id))
	a.pickerAnswer(w, list, err)
}

// handlePickerCheck is POST …/torbox-releases/check {"token"}: one release whose hash the
// listing didn't read, its .torrent fetched now.
func (a *api) handlePickerCheck(w http.ResponseWriter, r *http.Request, p *pickerReq) {
	rel, ok := a.pickerRelease(w, r, p, p.body.Token)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), torboxPickerTimeout)
	defer cancel()
	list, err := a.deps.Automation.PickerList(ctx, []automation.PickerRelease{rel}, 1, a.pickerAudio(ctx, p.media, p.id))
	a.pickerAnswer(w, list, err)
}

// handlePickerPlan is POST …/torbox-releases/plan {"token"}: exactly what picking that
// release would do, for the confirm dialog.
func (a *api) handlePickerPlan(w http.ResponseWriter, r *http.Request, p *pickerReq) {
	rel, ok := a.pickerRelease(w, r, p, p.body.Token)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), torboxPickerTimeout)
	defer cancel()
	plan, err := a.deps.Automation.PickPlanFor(ctx, rel, a.pickerAudio(ctx, p.media, p.id))
	a.pickerAnswer(w, plan, err)
}

// handlePickerPick is POST …/torbox-releases/pick {"token", "rows": [{kind, id}]}: take the
// release for the rows the admin confirmed (the plan's), as a job whose result is the
// per-file summary. Only while On.
func (a *api) handlePickerPick(w http.ResponseWriter, r *http.Request, p *pickerReq) {
	rel, ok := a.pickerRelease(w, r, p, p.body.Token)
	if !ok {
		return
	}
	if len(p.body.Rows) == 0 {
		a.writeError(w, http.StatusBadRequest, "choose what to take from TorBox")
		return
	}
	if !a.debridOffloadOK(w, r) {
		return
	}
	rows := p.body.Rows
	jid, existing, ok := a.submitOr503(w, r, jobs.Spec{
		// The rows are the plan's files the admin confirmed (a double episode is two rows,
		// which only lengthens the limit): the time limit grows with them.
		Kind: "debrid.torbox_pick", Target: jobTarget(p.kind, p.id), Trigger: triggerFor(r), Timeout: debridFileRunTimeout(len(rows)),
		Fn: func(ctx context.Context, jp *jobs.Progress) (any, error) {
			return a.deps.Automation.PickFromTorBox(automation.WithFileProgress(ctx, fileProgress(jp)), rel, rows)
		},
	})
	if ok {
		a.accepted(w, jid, existing, nil)
	}
}

func (a *api) pickerAnswer(w http.ResponseWriter, out any, err error) {
	switch {
	case err == nil:
		a.writeJSON(w, http.StatusOK, out)
	case errors.Is(err, debrid.ErrOff):
		a.writeError(w, http.StatusNotFound, debridOffMessage)
	case errors.Is(err, movies.ErrNotFound), errors.Is(err, series.ErrNotFound):
		a.writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, automation.ErrPickerScope):
		a.writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, automation.ErrPickerNoHash), errors.Is(err, automation.ErrPickerGone):
		a.writeError(w, http.StatusConflict, err.Error())
	default:
		a.deps.Log.Warn("debrid: TorBox picker failed", "err", err)
		a.writeError(w, http.StatusBadGateway, err.Error())
	}
}
