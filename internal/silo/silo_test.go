package silo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The expected compat ids below were worked out by hand (and with a separate script) from
// Silo's packing rules, not by this package, so a mistake here can't hide in both places.
var compatVectors = map[string]string{
	"movie-tmdb-603":          "02c00103-db04-0000-0000-000000000000",
	"movie-imdb-tt0133093":    "02c00207-e58f-0800-0000-000000000000",
	"series-tvdb-81189":       "02c10305-a5fa-0400-0000-000000000000",
	"episode-tvdb-81189-2-5":  "02c30305-a5fa-0402-0500-000000000000",
	"season-tvdb-81189-2":     "04c20305-a5fa-0402-0000-000000000000",
	"series-tvdb-121361":      "02c10306-91b4-0700-0000-000000000000",
	"episode-tvdb-121361-1-1": "02c30306-91b4-0701-0100-000000000000",
}

func TestCompatIDs(t *testing.T) {
	for cid, want := range compatVectors {
		got, ok := CompatID(cid)
		if !ok || got != want {
			t.Errorf("CompatID(%q) = %q, %v; want %q", cid, got, ok, want)
		}
		for _, form := range []string{want, strings.ReplaceAll(want, "-", ""), strings.ToUpper(want)} {
			if back, ok := ContentIDFromCompat(form); !ok || back != cid {
				t.Errorf("ContentIDFromCompat(%q) = %q, %v; want %q", form, back, ok, cid)
			}
		}
	}
	// A local id (an unmatched file) is its 14 hash bytes.
	local := "local-0123456789abcdef0123456789ab"
	id, ok := CompatID(local)
	if !ok || id != "02c40123-4567-89ab-cdef-0123456789ab" {
		t.Fatalf("local = %q, %v", id, ok)
	}
	if back, ok := ContentIDFromCompat(id); !ok || back != local {
		t.Fatalf("local back = %q, %v", back, ok)
	}
	// IMDb ids keep their leading zeros.
	if back, _ := ContentIDFromCompat(compatVectors["movie-imdb-tt0133093"]); back != "movie-imdb-tt0133093" {
		t.Fatalf("imdb = %q", back)
	}
}

func TestCompatIDsRefuseWhatSiloDidntPack(t *testing.T) {
	for _, id := range []string{
		"",
		"not-a-uuid",
		"01000000-0000-0000-0000-000000000001",         // a library: numeric packing
		"02000000-0000-0000-0000-000000000029",         // an old numeric item id
		"9f1c2b3a-4d5e-5f60-8172-8394a5b6c7d8",         // a hashed (SHA-1) id
		"02c00103-db04-0000-0000-0000000000ff",         // trailing garbage after a movie
		"02c90103-db04-0000-0000-000000000000",         // unknown tag
		"02c00903-db04-0000-0000-000000000000",         // unknown provider
		"0bd5a8c27ab84d2e9a3a2f2b2b1c6c1e",             // a Jellyfin GUID
		"02c00103-db04-0000-0000-000000000000-extra",   // too long
		"zzc00103-db04-0000-0000-000000000000",         // not hex
		"02c00103db0400000000000000000000000000000000", // too many digits
	} {
		if cid, ok := ContentIDFromCompat(id); ok {
			t.Errorf("ContentIDFromCompat(%q) = %q, want none", id, cid)
		}
	}
	for _, cid := range []string{"", "movie-tmdb", "movie-tmdb-abc", "movie-imdb-0133093", "show-tmdb-1", "movie-plex-1", "episode-tvdb-1-2", "movie-tmdb-99999999999999999999999", "local-zz"} {
		if id, ok := CompatID(cid); ok {
			t.Errorf("CompatID(%q) = %q, want none", cid, id)
		}
	}
}

func TestSeriesContentID(t *testing.T) {
	for in, want := range map[string]string{
		"episode-tvdb-121361-1-1": "series-tvdb-121361",
		"season-tmdb-1399-2":      "series-tmdb-1399",
		"movie-tmdb-603":          "",
		"local-0123":              "",
		"episode-tvdb-121361":     "",
	} {
		got, ok := SeriesContentID(in)
		if got != want || ok != (want != "") {
			t.Errorf("SeriesContentID(%q) = %q, %v", in, got, ok)
		}
	}
}

func TestPseudoUserID(t *testing.T) {
	// Worked out with Python's uuid.uuid5 in Silo's namespace.
	for in, want := range map[[2]string]string{
		{"7", "primary"}: "cdecd61de297513cac530600cddb4105",
		{"1", "primary"}: "b5139815f6695bca89c5d671aaa7e06c",
		{"7", "child"}:   "687e9c13ba9e577e84693bf6a4a879c9",
	} {
		if got := PseudoUserID(in[0], in[1]); got != want {
			t.Errorf("PseudoUserID(%v) = %s, want %s", in, got, want)
		}
	}
}

func TestDashedCompact(t *testing.T) {
	if Dashed("02C00103DB0400000000000000000000") != "02c00103-db04-0000-0000-000000000000" {
		t.Error("dashed")
	}
	if Compact("02c00103-db04-0000-0000-000000000000") != "02c00103db0400000000000000000000" {
		t.Error("compact")
	}
	if Dashed("1201") != "1201" || Compact("") != "" {
		t.Error("non-uuid values must pass through")
	}
}

// fakeSilo answers Silo's own admin API from the fixtures for one key.
type fakeSilo struct {
	*httptest.Server
	mu    sync.Mutex
	seen  []*http.Request
	key   string
	admin bool
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newFakeSilo(t *testing.T) *fakeSilo {
	t.Helper()
	f := &fakeSilo{key: "sa_test", admin: true}
	sessions, page2 := fixture(t, "admin_sessions.json"), fixture(t, "admin_sessions_page2.json")
	users, profiles := fixture(t, "admin_users.json"), fixture(t, "admin_profiles.json")
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r)
		admin := f.admin
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+f.key {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"title":"Unauthorized","status":401}`))
			return
		}
		if !admin {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/admin/sessions":
			if r.URL.Query().Get("cursor") == "c2Vzc2lvbnM6MQ" {
				_, _ = w.Write(page2)
				return
			}
			_, _ = w.Write(sessions)
		case "/api/v2/admin/sessions/capabilities":
			_, _ = w.Write([]byte(`{"available":true,"allowed":true}`))
		case "/api/v2/admin/users":
			_, _ = w.Write(users)
		case "/api/v2/admin/users/1/profiles", "/api/v2/admin/users/7/profiles":
			_, _ = w.Write(profiles)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func TestSessionsPagesThrough(t *testing.T) {
	f := newFakeSilo(t)
	c := New(f.URL+"/", "sa_test", nil)
	got, err := c.Sessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].MediaItemID != "movie-tmdb-603" || got[2].SessionID != "4013" {
		t.Fatalf("sessions = %+v", got)
	}
	ep := got[1]
	if ep.ProfileName != "Kids" || ep.SeasonNumber != 1 || ep.EpisodeNum != 1 || ep.StreamBitrateKbps == nil || *ep.StreamBitrateKbps != 6000 || !ep.TranscodeAudio {
		t.Fatalf("episode = %+v", ep)
	}
	if got[0].FileDuration == nil || *got[0].FileDuration != 8184 || got[2].FileDuration != nil {
		t.Fatal("file_duration null handling")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) != 2 || f.seen[0].URL.Query().Get("limit") != "200" || f.seen[1].URL.Query().Get("cursor") == "" {
		t.Fatalf("requests = %d", len(f.seen))
	}
	for _, r := range f.seen {
		if strings.Contains(r.URL.RawQuery, "sa_test") {
			t.Fatal("key in the query")
		}
	}
}

func TestAdminUserIDs(t *testing.T) {
	f := newFakeSilo(t)
	ids, err := New(f.URL, "sa_test", nil).AdminUserIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The owner's two profiles; alice (an ordinary account) isn't asked about at all.
	if len(ids) != 2 || !ids[PseudoUserID("1", "primary")] || !ids[PseudoUserID("1", "child")] || ids[PseudoUserID("7", "primary")] {
		t.Fatalf("admins = %v", ids)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.seen {
		if r.URL.Path == "/api/v2/admin/users/7/profiles" {
			t.Fatal("asked for an ordinary account's profiles")
		}
	}
}

func TestErrors(t *testing.T) {
	f := newFakeSilo(t)
	ctx := context.Background()
	err := New(f.URL, "sa_wrong", nil).SessionCapabilities(ctx)
	if !errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), "sa_wrong") {
		t.Fatalf("wrong key = %v", err)
	}
	f.mu.Lock()
	f.admin = false
	f.mu.Unlock()
	if err := New(f.URL, "sa_test", nil).SessionCapabilities(ctx); !errors.Is(err, ErrForbidden) {
		t.Fatalf("not an admin = %v", err)
	}
	f.mu.Lock()
	f.admin = true
	f.mu.Unlock()
	if err := New("", "sa_test", nil).SessionCapabilities(ctx); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no address = %v", err)
	}
	if err := New("http://127.0.0.1:1", "sa_test", nil).SessionCapabilities(ctx); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("nothing there = %v", err)
	}
	if _, err := New(f.URL+"/nope", "sa_test", nil).Sessions(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong address = %v", err)
	}
}
