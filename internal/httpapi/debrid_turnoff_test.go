package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/series"
)

// Turning off with films served from TorBox (Phase 5): 404 while Off, admin only, a plain
// Off refused while anything is served, and dropping ends Off, with the card as on main.
func TestDebridTurnOffRoute(t *testing.T) {
	s, calls, svc := newDebridServer(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := s.st.DB()
	coord := automation.New(movies.NewService(db, nil, nil, t.TempDir(), "", nil, log), nil, nil, nil, db, nil, log, "")
	coord.SetSeries(series.NewService(db, nil, t.TempDir(), log), nil)
	coord.SetDebrid(svc)
	s.deps.Automation = coord
	s.h = New(s.deps).Handler
	t.Cleanup(func() { svc.WaitTurnOff(); svc.WaitCleanup(); svc.WaitKeeper() })
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	_, mgr := s.user(t, "mgr", auth.RoleManager)

	if rec := s.doJSON("POST", "/api/v1/debrid/turn-off", admin, `{"mode":"drop"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("while off: HTTP %d, want 404", rec.Code)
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
	if rec := s.doJSON("POST", "/api/v1/debrid/turn-off", mgr, `{"mode":"drop"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("as a manager: HTTP %d, want 403", rec.Code)
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/turn-off", admin, `{"mode":"sideways"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("an unknown way: HTTP %d", rec.Code)
	}

	// Only a TorBox item left (no film served): the card's count matches what Off checks,
	// and Off answers 409 with the choice.
	if _, err := db.Exec(`INSERT INTO debrid_items (id, provider, remote_id, info_hash, name, status, owned) VALUES (2, 'torbox', '777', '', 'Leftover', 'ok', 0)`); err != nil {
		t.Fatal(err)
	}
	if rec := s.do("GET", "/api/v1/debrid", admin); !strings.Contains(rec.Body.String(), `"traces":1`) {
		t.Fatalf("the card doesn't count the leftover item: %s", rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"off"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"turn_off_choice":true`) {
		t.Fatalf("plain Off with a leftover item: HTTP %d %s", rec.Code, rec.Body)
	}

	// A film served from TorBox (an item the owner added, so nothing is removed from the
	// account), whose link isn't there any more.
	lib := filepath.Join(t.TempDir(), "Sintel (2010)", "Sintel (2010).mkv")
	for _, q := range []string{
		`INSERT INTO movies (id, tmdb_id, title, monitored, has_file, movie_file_path, source, debrid_file_id) VALUES (1, 45745, 'Sintel', 1, 1, '` + lib + `', 'debrid', 1)`,
		`INSERT INTO debrid_items (id, provider, remote_id, info_hash, name, status, owned) VALUES (1, 'torbox', '555', '` + strings.Repeat("a", 40) + `', 'Sintel', 'ok', 0)`,
		`INSERT INTO debrid_files (id, item_id, remote_file_id, path, size) VALUES (1, 1, '1', 'Sintel/Sintel.mkv', 100)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"off"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "bring them back") {
		t.Fatalf("plain Off with a film served: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.do("GET", "/api/v1/debrid", admin); !strings.Contains(rec.Body.String(), `"served":1`) {
		t.Fatalf("the card doesn't say a film is served: %s", rec.Body)
	}
	rec = s.doJSON("POST", "/api/v1/debrid/turn-off", admin, `{"mode":"drop"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("drop: HTTP %d %s", rec.Code, rec.Body)
	}
	svc.WaitTurnOff()
	svc.WaitCleanup()
	rec = s.do("GET", "/api/v1/debrid", admin)
	if body := rec.Body.String(); !strings.Contains(body, `"state":"off"`) || strings.Contains(body, "turn_off") || strings.Contains(body, "served") || strings.Contains(body, "traces") {
		t.Fatalf("after dropping: %s", body)
	}
	var hasFile int
	var source string
	_ = db.QueryRow(`SELECT has_file, source FROM movies WHERE id = 1`).Scan(&hasFile, &source)
	if hasFile != 0 || source != "local" {
		t.Fatalf("the dropped film: has_file %d source %s", hasFile, source)
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/turn-off", admin, `{"mode":"drop"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("after Off: HTTP %d, want 404", rec.Code)
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/unfinished-deletes/forget", admin, `{"path":"/x"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("forget after Off: HTTP %d, want 404", rec.Code)
	}
	if body := statusBody(t, s, admin); body["debrid"] != nil {
		t.Fatalf("/status still carries debrid after Off: %v", body["debrid"])
	}
}
