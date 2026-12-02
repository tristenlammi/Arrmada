package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/quality"
)

// Requests (Phase 3): the per-profile policy and per-title keep_local routes. Off they're
// 404 like every other debrid route; on, the policy is admin only and keep_local staff.
func TestDebridRequestRoutes(t *testing.T) {
	s, calls, _ := newDebridServer(t)
	q := quality.NewService(s.st.DB())
	s.deps.Quality = q
	s.h = New(s.deps).Handler
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	_, mgr := s.user(t, "mgr", auth.RoleManager)
	_, req := s.user(t, "kid", auth.RoleRequester)
	profiles, err := q.List(context.Background(), quality.MediaMovie)
	if err != nil || len(profiles) == 0 {
		t.Fatalf("profiles: %v", err)
	}
	ref := profiles[0].Key
	if _, err := s.st.DB().Exec(`INSERT INTO movies (id, tmdb_id, title) VALUES (1, 1, 'Sintel')`); err != nil {
		t.Fatal(err)
	}

	// Off: 404, and TorBox isn't asked.
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/v1/debrid/policies", ""},
		{"PUT", "/api/v1/debrid/policies", `{"profile":"` + ref + `","policy":"never"}`},
		{"PUT", "/api/v1/debrid/movies/1/keep-local", `{"keep_local":true}`},
		{"PUT", "/api/v1/debrid/series/1/keep-local", `{"keep_local":true}`},
	} {
		if rec := s.doJSON(c.method, c.path, admin, c.body); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s while off: HTTP %d, want 404", c.method, c.path, rec.Code)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("TorBox called %d times while off", calls.Load())
	}

	if rec := s.doJSON("PUT", "/api/v1/debrid/key", admin, `{"value":"`+debridTestKey+`"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"on"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}

	rec := s.do("GET", "/api/v1/debrid/policies", admin)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"default":"prefer"`) || !strings.Contains(rec.Body.String(), `"policies":{}`) {
		t.Fatalf("policies: HTTP %d %s", rec.Code, rec.Body)
	}
	rec = s.doJSON("PUT", "/api/v1/debrid/policies", admin, `{"profile":"`+ref+`","policy":"best"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"`+ref+`":"best"`) {
		t.Fatalf("set policy: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/policies", admin, `{"profile":"`+ref+`","policy":"sometimes"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("bad policy: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/policies", admin, `{"profile":"custom:9999","policy":"never"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown profile: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/policies", mgr, `{"profile":"`+ref+`","policy":"never"}`); rec.Code != http.StatusForbidden {
		t.Errorf("manager setting a policy: HTTP %d, want 403", rec.Code)
	}

	rec = s.doJSON("PUT", "/api/v1/debrid/movies/1/keep-local", mgr, `{"keep_local":true}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"keep_local":true`) {
		t.Fatalf("keep local: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.do("GET", "/api/v1/debrid/movies/1", mgr); !strings.Contains(rec.Body.String(), `"keep_local":true`) {
		t.Errorf("title panel: %s", rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/movies/1/keep-local", req, `{"keep_local":false}`); rec.Code != http.StatusForbidden {
		t.Errorf("requester: HTTP %d, want 403", rec.Code)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/movies/404/keep-local", mgr, `{"keep_local":true}`); rec.Code != http.StatusNotFound {
		t.Errorf("unknown film: HTTP %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), debridTestKey) {
		t.Error("the key leaked")
	}
}
