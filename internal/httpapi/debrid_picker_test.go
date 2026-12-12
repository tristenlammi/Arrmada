package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/series"
)

// TorBox's manual picker (Choose release → TorBox): 404 while Off, admin only, tokens of
// this title's search only (and only a film, a season or a whole show), read only while
// Paused (picking 409).
func TestDebridPickerRoutes(t *testing.T) {
	s, calls, svc := newDebridServer(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := s.st.DB()
	coord := automation.New(movies.NewService(db, nil, nil, t.TempDir(), "", nil, log), nil, nil, quality.NewService(db), db, nil, log, "")
	coord.SetSeries(series.NewService(db, nil, t.TempDir(), log), nil)
	coord.SetDebrid(svc)
	s.deps.Automation = coord
	s.h = New(s.deps).Handler
	adminU, admin := s.user(t, "admin", auth.RoleAdmin)
	mgrU, mgr := s.user(t, "mgr", auth.RoleManager)
	if _, err := db.Exec(`INSERT INTO movies (id, tmdb_id, title) VALUES (1, 1, 'Heat')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO series (id, tmdb_id, title) VALUES (2, 2, 'Show')`); err != nil {
		t.Fatal(err)
	}
	cachedHash := strings.Repeat("a", 40) // the fake TorBox has it cached, one file
	film := func(userID int64) string {
		return coord.IssueReleaseToken(automation.ReleaseRef{Indexer: "Fake", Title: "Heat.1995.1080p.BluRay.x264-NEW",
			DownloadURL: "magnet:?xt=urn:btih:" + cachedHash, Transport: "torrent", MediaKind: automation.ReleaseKindMovie, MediaID: 1, UserID: userID})
	}
	tok := film(adminU.ID)
	episode := coord.IssueReleaseToken(automation.ReleaseRef{Indexer: "Fake", Title: "Show.S01E02.1080p.WEB-DL.x264-GRP",
		DownloadURL: "magnet:?xt=urn:btih:" + cachedHash, Transport: "torrent", MediaKind: automation.ReleaseKindSeries, MediaID: 2, Season: 1, Episode: 2, UserID: adminU.ID})
	base := "/api/v1/debrid/movies/1/torbox-releases"
	routes := []struct{ path, body string }{
		{base, `{"tokens":["` + tok + `"]}`},
		{base + "/check", `{"token":"` + tok + `"}`},
		{base + "/plan", `{"token":"` + tok + `"}`},
		{base + "/pick", `{"token":"` + tok + `","rows":[{"kind":"movie","id":1}]}`},
		{"/api/v1/debrid/series/2/torbox-releases", `{"tokens":[]}`},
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
	mgrTok := film(mgrU.ID)
	for _, r := range routes {
		body := strings.ReplaceAll(r.body, tok, mgrTok)
		if rec := s.doJSON("POST", r.path, mgr, body); rec.Code != http.StatusForbidden {
			t.Errorf("%s as a manager: HTTP %d, want 403", r.path, rec.Code)
		}
	}
	// The section: the film's release is cached (the fake's torrent holds a 1000-byte file,
	// no video, so it says why it can't be used).
	rec := s.doJSON("POST", routes[0].path, admin, routes[0].body)
	var list automation.PickerList
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Rows) != 1 || list.Checked != 1 ||
		list.Rows[0].Usable || !strings.Contains(list.Rows[0].Why, "no video") || list.Rows[0].Token != tok || list.ReadOnly {
		t.Fatalf("list: HTTP %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "magnet:") || strings.Contains(rec.Body.String(), cachedHash) {
		t.Error("the listing gives the browser a link or hash")
	}
	rec = s.doJSON("POST", routes[2].path, admin, routes[2].body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"usable":false`) || !strings.Contains(rec.Body.String(), `"tolerance_seconds":120`) {
		t.Errorf("plan: HTTP %d %s", rec.Code, rec.Body)
	}
	// Someone else's token, an episode's search, and no rows.
	if rec := s.doJSON("POST", routes[0].path, admin, `{"tokens":["`+mgrTok+`"]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("another person's token: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/series/2/torbox-releases", admin, `{"tokens":["`+episode+`"]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("an episode's search: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("POST", "/api/v1/debrid/movies/1/torbox-releases/plan", admin, `{"token":"nope"}`); rec.Code != http.StatusGone {
		t.Errorf("an unknown token: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("POST", routes[3].path, admin, `{"token":"`+tok+`","rows":[]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("pick with no rows: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("POST", routes[3].path, admin, routes[3].body); rec.Code != http.StatusAccepted {
		t.Errorf("pick: HTTP %d %s", rec.Code, rec.Body)
	}

	// Paused: the section and the plan answer, read only; picking is refused.
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"paused"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	rec = s.doJSON("POST", routes[0].path, admin, routes[0].body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"read_only":true`) {
		t.Errorf("list while paused: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.doJSON("POST", routes[3].path, admin, routes[3].body); rec.Code != http.StatusConflict {
		t.Errorf("pick while paused: HTTP %d, want 409", rec.Code)
	}
}
