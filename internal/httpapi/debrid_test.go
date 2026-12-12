package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/apikeys"
	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/torbox"
)

const debridTestKey = "tb-live-looking-key-9f8e7d6c5b4a"

// torboxFake stands in for api.torbox.app: a Standard plan for the right key, BAD_TOKEN
// for anything else (echoing what it got, as a careless server might), and one cached
// torrent.
func torboxFake(t *testing.T, calls *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+debridTestKey {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "BAD_TOKEN", "detail": "bad token " + r.Header.Get("Authorization")})
			return
		}
		switch r.URL.Path {
		case "/v1/api/user/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"plan": 3, "email": "owner@example.com"}})
		case "/v1/api/torrents/checkcached":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": []map[string]any{
				{"hash": strings.Repeat("a", 40), "name": "Heat", "size": 1000, "files": []map[string]any{{"name": "Heat/Heat.mkv", "size": 1000}}},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newDebridServer(t *testing.T) (*routeServer, *atomic.Int32, *debrid.Service) {
	t.Helper()
	calls := &atomic.Int32{}
	fake := torboxFake(t, calls)
	var svc *debrid.Service
	s := newRouteServer(t, func(d *Deps) {
		keys := apikeys.NewStore(d.Settings)
		tb := torbox.New(keys.Func(debrid.KeyID), torbox.WithBaseURL(fake.URL), torbox.WithInterval(time.Millisecond))
		svc = &debrid.Service{
			DB: d.Store.DB(), Settings: d.Settings, Keys: keys,
			Provider: tb,
			ForKey:   func(k string) debrid.Provider { return tb.WithKey(k) },
			Log:      d.Log,
		}
		d.Debrid = svc
	})
	return s, calls, svc
}

func statusBody(t *testing.T, s *routeServer, c *http.Cookie) map[string]any {
	t.Helper()
	rec := s.do("GET", "/api/v1/status", c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: HTTP %d", rec.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Off (the default): /status is as it was before debrid, the library routes are 404,
// and nothing calls TorBox.
func TestDebridOffByDefault(t *testing.T) {
	s, calls, _ := newDebridServer(t)
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	_, mgr := s.user(t, "mgr", auth.RoleManager)

	if _, ok := statusBody(t, s, admin)["debrid"]; ok {
		t.Error("/status names debrid while it's off")
	}
	for _, p := range []string{"/api/v1/debrid/movies", "/api/v1/debrid/series", "/api/v1/debrid/movies/1", "/api/v1/debrid/series/1"} {
		if rec := s.do("GET", p, mgr); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s while off: HTTP %d, want 404", p, rec.Code)
		}
	}
	for _, p := range []string{"/api/v1/debrid/movies/1/check", "/api/v1/debrid/series/1/check"} {
		if rec := s.doJSON("POST", p, mgr, ``); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s while off: HTTP %d, want 404", p, rec.Code)
		}
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/sweep", admin, ``); rec.Code != http.StatusNotFound {
		t.Errorf("sweep while off: HTTP %d, want 404", rec.Code)
	}
	rec := s.do("GET", "/api/v1/debrid", admin)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"off"`) || !strings.Contains(rec.Body.String(), `"key_set":false`) {
		t.Errorf("card while off: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.do("GET", "/api/v1/debrid", mgr); rec.Code != http.StatusForbidden {
		t.Errorf("manager reading the card: HTTP %d, want 403", rec.Code)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("TorBox was called %d times while off", n)
	}
}

func TestDebridTurnOnAndIndicator(t *testing.T) {
	s, calls, _ := newDebridServer(t)
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	_, mgr := s.user(t, "mgr", auth.RoleManager)
	_, req := s.user(t, "kid", auth.RoleRequester)

	// On with no key is refused.
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"on"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("on with no key: HTTP %d %s", rec.Code, rec.Body)
	}
	// A wrong key isn't saved, and the answer doesn't carry it.
	rec := s.doJSON("PUT", "/api/v1/debrid/key", admin, `{"value":"wrong-key-123456"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"saved":false`) {
		t.Fatalf("wrong key: HTTP %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "wrong-key-123456") {
		t.Errorf("the answer carries the typed key: %s", rec.Body)
	}
	// The right key is saved, and never comes back.
	rec = s.doJSON("PUT", "/api/v1/debrid/key", admin, `{"value":"`+debridTestKey+`"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"saved":true`) || !strings.Contains(rec.Body.String(), `"plan_name":"Standard"`) {
		t.Fatalf("good key: HTTP %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "owner@example.com") {
		t.Errorf("the account's email reached the browser")
	}
	for _, p := range []string{"/api/v1/debrid", "/api/v1/apikeys"} {
		if rec := s.do("GET", p, admin); strings.Contains(rec.Body.String(), debridTestKey) || strings.Contains(rec.Body.String(), `"torbox"`) {
			t.Errorf("GET %s leaks the key or lists it: %s", p, rec.Body)
		}
	}

	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"on"}`); rec.Code != http.StatusOK {
		t.Fatalf("on: HTTP %d %s", rec.Code, rec.Body)
	}
	if got := statusBody(t, s, mgr)["debrid"]; got != "on" {
		t.Errorf("/status debrid for staff = %v, want on", got)
	}
	if _, ok := statusBody(t, s, req)["debrid"]; ok {
		t.Error("/status tells a requester about debrid")
	}
	if _, ok := statusBody(t, s, nil)["debrid"]; ok {
		t.Error("/status tells an anonymous caller about debrid")
	}
	if rec := s.do("GET", "/api/v1/debrid/movies", req); rec.Code != http.StatusForbidden {
		t.Errorf("requester reading the indicator: HTTP %d, want 403", rec.Code)
	}

	// A film imported from a cached torrent reads exact after a check.
	db := s.st.DB()
	for _, q := range []string{
		`INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json) VALUES (1, 1, 'Heat', 1, '/m/Heat.mkv', '{"size_bytes":1000}')`,
		`INSERT INTO imports (download_hash, source_path, target_path, movie_id, version_id) VALUES ('` + strings.Repeat("a", 40) + `', '/dl', '/m/Heat.mkv', 1, 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	rec = s.doJSON("POST", "/api/v1/debrid/movies/1/check", mgr, ``)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"exact"`) {
		t.Fatalf("check: HTTP %d %s", rec.Code, rec.Body)
	}
	rec = s.do("GET", "/api/v1/debrid/movies", mgr)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"exact_bytes":1000`) {
		t.Errorf("library: HTTP %d %s", rec.Code, rec.Body)
	}
	// A film served from TorBox: the list says so, with the size it no longer takes on
	// disk (the lists show Size minus served_bytes as on disk).
	if _, err := db.Exec(`INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json, source) VALUES (2, 2, 'Ronin', 1, '/mnt/Ronin.mkv', '{"size_bytes":700}', 'debrid')`); err != nil {
		t.Fatal(err)
	}
	rec = s.do("GET", "/api/v1/debrid/movies", mgr)
	var lib struct {
		Titles map[string]struct {
			Served      int   `json:"served"`
			ServedBytes int64 `json:"served_bytes"`
		} `json:"titles"`
		ServedBytes int64 `json:"served_bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lib); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("library: HTTP %d %s (%v)", rec.Code, rec.Body, err)
	}
	if got := lib.Titles["2"]; got.Served != 1 || got.ServedBytes != 700 || lib.ServedBytes != 700 {
		t.Errorf("served film: %+v, list served_bytes %d, want 1 served, 700 bytes", got, lib.ServedBytes)
	}
	if got := lib.Titles["1"]; got.Served != 0 || got.ServedBytes != 0 {
		t.Errorf("local film: %+v, want nothing served", got)
	}
	if _, err := db.Exec(`DELETE FROM movies WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if rec := s.do("GET", "/api/v1/debrid/movies/404", mgr); rec.Code != http.StatusNotFound {
		t.Errorf("unknown film: HTTP %d", rec.Code)
	}
	if calls.Load() == 0 {
		t.Error("TorBox was never called")
	}
	// The file is replaced while TorBox is on: its state goes back to unchecked (the
	// migration's trigger reads the switch the settings service wrote through).
	if _, err := db.Exec(`UPDATE movies SET movie_file_path = '/m/Heat 2.mkv' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = s.do("GET", "/api/v1/debrid/movies/1", mgr)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":""`) {
		t.Errorf("after the file changed: HTTP %d %s", rec.Code, rec.Body)
	}

	// The key can't be removed while on; Paused keeps the indicator; Off hides it again.
	if rec := s.do("DELETE", "/api/v1/debrid/key", admin); rec.Code != http.StatusConflict {
		t.Errorf("clear key while on: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"paused"}`); rec.Code != http.StatusOK {
		t.Fatalf("paused: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.do("GET", "/api/v1/debrid/movies", mgr); rec.Code != http.StatusOK {
		t.Errorf("paused library: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"off"}`); rec.Code != http.StatusOK {
		t.Fatalf("off: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.do("GET", "/api/v1/debrid/movies", mgr); rec.Code != http.StatusNotFound {
		t.Errorf("library after off: HTTP %d", rec.Code)
	}
	if _, ok := statusBody(t, s, admin)["debrid"]; ok {
		t.Error("/status names debrid after turning off")
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"sideways"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("bad state: HTTP %d", rec.Code)
	}
}

// The key and TorBox's echo of it never reach a log line or an API error.
func TestDebridKeyNeverLogged(t *testing.T) {
	var logBuf bytes.Buffer
	calls := &atomic.Int32{}
	fake := torboxFake(t, calls)
	s := newRouteServer(t, func(d *Deps) {
		d.Log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		keys := apikeys.NewStore(d.Settings)
		tb := torbox.New(keys.Func(debrid.KeyID), torbox.WithBaseURL(fake.URL), torbox.WithInterval(time.Millisecond))
		d.Debrid = &debrid.Service{
			DB: d.Store.DB(), Settings: d.Settings, Keys: keys, Log: d.Log,
			Provider: tb,
			ForKey:   func(k string) debrid.Provider { return tb.WithKey(k) },
		}
	})
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	const typed = "typed-secret-key-abcdef123"
	rec := s.doJSON("POST", "/api/v1/debrid/test", admin, `{"value":"`+typed+`"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("test: HTTP %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), typed) {
		t.Errorf("the answer echoes the key: %s", rec.Body)
	}
	if strings.Contains(logBuf.String(), typed) {
		t.Errorf("the log carries the key: %s", logBuf.String())
	}
	if got := s.deps.Settings.Get(context.Background(), "apikey:torbox", ""); got != "" {
		t.Errorf("a tested key was saved")
	}
}
