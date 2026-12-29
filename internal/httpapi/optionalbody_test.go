package httpapi

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/requests"
)

// The routes whose small JSON body may be left out read at most 64 KiB of it: a bigger one
// is refused with 413 and changes nothing. What they did with a missing body, or one that
// isn't JSON, stays as it was.
func TestOptionalBodiesAreCapped(t *testing.T) {
	s := requestsServer(t)
	kidID, _ := s.user(t, "kid@example.com", auth.RoleRequester)
	_, mgr := s.user(t, "mgr@example.com", auth.RoleManager)
	pending := func(tmdb int) string {
		id := addRequest(t, s, tmdb, "Heat", requests.StatusPending, kidID, "kid")
		return "/api/v1/requests/" + strconv.FormatInt(id, 10)
	}
	reqPath := pending(11)
	const series = "/api/v1/books/999/series/add-missing"

	big := `{"quality_profile":"` + strings.Repeat("x", 64<<10) + `"}`
	for _, path := range []string{reqPath + "/approve", reqPath + "/preview", reqPath + "/decline", series} {
		if rec := s.doJSON("POST", path, mgr, big); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s with an oversized body: HTTP %d, want 413: %s", path, rec.Code, rec.Body)
		}
	}
	if got := getList(t, s, "/api/v1/requests", mgr); len(got.Requests) != 1 || got.Requests[0].Status != requests.StatusPending {
		t.Errorf("after the oversized bodies the request is %+v, want it still pending", got.Requests)
	}

	// Preview and decline refuse a body that isn't JSON; approve and add-missing ignore it,
	// so they answer exactly as they do with no body at all.
	for _, path := range []string{reqPath + "/preview", reqPath + "/decline"} {
		if rec := s.doJSON("POST", path, mgr, "{nope"); rec.Code != http.StatusBadRequest {
			t.Errorf("%s with a malformed body: HTTP %d, want 400: %s", path, rec.Code, rec.Body)
		}
	}
	none, bad := s.doJSON("POST", series, mgr, ""), s.doJSON("POST", series, mgr, "{nope")
	if none.Code != bad.Code || none.Body.String() != bad.Body.String() {
		t.Errorf("add-missing: no body HTTP %d %s, malformed HTTP %d %s, want the same", none.Code, none.Body, bad.Code, bad.Body)
	}
	const missing = "/api/v1/requests/999/approve"
	for _, body := range []string{"", "{nope"} {
		if rec := s.doJSON("POST", missing, mgr, body); rec.Code != http.StatusNotFound {
			t.Errorf("approve of an unknown request with body %q: HTTP %d, want 404: %s", body, rec.Code, rec.Body)
		}
	}
	if rec := s.doJSON("POST", reqPath+"/decline", mgr, ""); rec.Code >= 300 {
		t.Errorf("decline without a body: HTTP %d: %s", rec.Code, rec.Body)
	}
}
