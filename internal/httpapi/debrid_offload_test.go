package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/series"
)

// Delete (Locally) and Bring back locally (Phase 4): 404 while Off, admin only, and
// Delete (Locally) refused (409) while Paused.
func TestDebridOffloadRoutes(t *testing.T) {
	s, calls, svc := newDebridServer(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := s.st.DB()
	coord := automation.New(movies.NewService(db, nil, nil, t.TempDir(), "", nil, log), nil, nil, nil, db, nil, log, "")
	coord.SetSeries(series.NewService(db, nil, t.TempDir(), log), nil)
	coord.SetDebrid(svc)
	s.deps.Automation = coord
	s.h = New(s.deps).Handler
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	_, mgr := s.user(t, "mgr", auth.RoleManager)
	if _, err := db.Exec(`INSERT INTO movies (id, tmdb_id, title) VALUES (1, 1, 'Sintel')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO series (id, tmdb_id, title) VALUES (2, 2, 'Show')`); err != nil {
		t.Fatal(err)
	}
	routes := []struct{ path, body string }{
		{"/api/v1/debrid/movies/1/delete-local", `{"version_ids":[0]}`},
		{"/api/v1/debrid/series/2/delete-local", `{"season":1,"episode":2}`},
		{"/api/v1/debrid/movies/1/bring-back", `{}`},
		{"/api/v1/debrid/series/2/bring-back", `{"season":1}`},
		{"/api/v1/debrid/delete-local", `{"media":"movie","ids":[1]}`},
	}
	for _, r := range routes {
		if rec := s.doJSON("POST", r.path, admin, r.body); rec.Code != http.StatusNotFound {
			t.Errorf("%s while off: HTTP %d, want 404", r.path, rec.Code)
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
	for _, r := range routes {
		if rec := s.doJSON("POST", r.path, mgr, r.body); rec.Code != http.StatusForbidden {
			t.Errorf("%s as a manager: HTTP %d, want 403", r.path, rec.Code)
		}
	}
	if rec := s.doJSON("POST", routes[0].path, admin, routes[0].body); rec.Code != http.StatusAccepted {
		t.Errorf("delete-local: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/series/2/delete-local", admin, `{"episode":2}`); rec.Code != http.StatusBadRequest {
		t.Errorf("an episode without its season: HTTP %d", rec.Code)
	}
	// The bulk form, for the lists' selection: one job for the titles.
	if rec := s.doJSON("POST", routes[4].path, admin, routes[4].body); rec.Code != http.StatusAccepted {
		t.Errorf("bulk delete-local: HTTP %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{"media":"book","ids":[1]}`, `{"media":"series","ids":[]}`, `{"media":"movie"}`} {
		if rec := s.doJSON("POST", routes[4].path, admin, body); rec.Code != http.StatusBadRequest {
			t.Errorf("bulk delete-local %s: HTTP %d, want 400", body, rec.Code)
		}
	}
	rec := s.doJSON("POST", routes[2].path, admin, routes[2].body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"marked":0`) || !strings.Contains(rec.Body.String(), `"files"`) {
		t.Errorf("bring-back: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/movies/99/bring-back", admin, `{}`); rec.Code != http.StatusNotFound {
		t.Errorf("bring-back of no film: HTTP %d", rec.Code)
	}

	// Paused: nothing new goes to TorBox, so Delete (Locally) is refused; bringing files
	// back is what Paused is for.
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"paused"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	if rec := s.doJSON("POST", routes[1].path, admin, routes[1].body); rec.Code != http.StatusConflict {
		t.Errorf("delete-local while paused: HTTP %d, want 409", rec.Code)
	}
	if rec := s.doJSON("POST", routes[4].path, admin, `{"media":"series","ids":[2]}`); rec.Code != http.StatusConflict {
		t.Errorf("bulk delete-local while paused: HTTP %d, want 409", rec.Code)
	}
	if rec := s.doJSON("POST", routes[3].path, admin, routes[3].body); rec.Code != http.StatusOK {
		t.Errorf("bring-back while paused: HTTP %d %s", rec.Code, rec.Body)
	}
}
