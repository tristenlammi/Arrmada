package jellyfinsvc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tristenlammi/arrmada/internal/apikeys"
	"github.com/tristenlammi/arrmada/internal/jellyfin"
	"github.com/tristenlammi/arrmada/internal/mediaserver"
	"github.com/tristenlammi/arrmada/internal/plexscan"
)

// The Jellyfin connection set up for Silo: two fakes, Silo's Jellyfin-compatible API (the
// shapes in internal/jellyfin/testdata/silo) and Silo's own API (only what the connection
// test reads). Both take only the one key, as Silo would.

type fakeSilo struct {
	compat  *httptest.Server
	native  *httptest.Server
	key     string
	mu      sync.Mutex
	updates [][]jellyfin.MediaUpdate
	native1 []string // the bearer each native call carried
}

func newFakeSilo(t *testing.T, key string) *fakeSilo {
	t.Helper()
	f := &fakeSilo{key: key}
	pub, info, brand := fixture(t, "silo/system_info_public.json"), fixture(t, "silo/system_info.json"), fixture(t, "silo/branding.json")
	vfs, items := fixture(t, "silo/virtual_folders.json"), fixture(t, "silo/items_index.json")
	f.compat = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write(pub)
			return
		case "/Branding/Configuration":
			_, _ = w.Write(brand)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), `Token="`+f.key+`"`) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/System/Info":
			_, _ = w.Write(info)
		case r.URL.Path == "/Library/VirtualFolders":
			_, _ = w.Write(vfs)
		case r.URL.Path == "/Items":
			_, _ = w.Write(items)
		case r.URL.Path == "/Library/Media/Updated" && r.Method == http.MethodPost:
			var body struct{ Updates []jellyfin.MediaUpdate }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.updates = append(f.updates, body.Updates)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.compat.Close)
	f.native = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		f.native1 = append(f.native1, bearer)
		f.mu.Unlock()
		if bearer != f.key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/v2/admin/sessions/capabilities" {
			_, _ = w.Write([]byte(`{"available":true,"allowed":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.native.Close)
	return f
}

func (f *fakeSilo) nativeBearers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.native1...)
}

func newSiloHarness(t *testing.T) (*Service, *memSettings, *fakeSilo) {
	t.Helper()
	t.Setenv("ARRMADA_JELLYFIN_API_KEY", "")
	set := &memSettings{m: map[string]string{}}
	s := New(Options{
		Settings: set, Keys: apikeys.NewStore(set), Version: "0.9-test", Log: quiet(),
		Roots: func(context.Context) map[string]string {
			return map[string]string{plexscan.KindMovie: "/movies", plexscan.KindShow: "/tv"}
		},
	})
	return s, set, newFakeSilo(t, "sa_key-1")
}

func TestSiloConnection(t *testing.T) {
	ctx := context.Background()
	s, set, si := newSiloHarness(t)

	// Test before saving: the compatible API, then Silo's own address with the typed key.
	if r := s.TestConnection(ctx, "silo", si.compat.URL, "", ""); r.OK || !strings.Contains(r.Detail, "Silo answers") || r.ServerName != "silo-den" {
		t.Fatalf("public test = %+v", r)
	}
	if r := s.TestConnection(ctx, "silo", si.compat.URL, "", "sa_key-1"); !r.OK || !strings.Contains(r.Detail, "Add Silo's own address") {
		t.Fatalf("no silo address = %+v", r)
	}
	if r := s.TestConnection(ctx, "silo", si.compat.URL, si.native.URL, "sa_key-1"); !r.OK || r.Detail != "Connected" {
		t.Fatalf("both = %+v", r)
	}
	if r := s.TestConnection(ctx, "silo", si.compat.URL, si.native.URL+"/nope", "sa_key-1"); r.OK || !strings.Contains(r.Detail, "the Silo address doesn't") {
		t.Fatalf("wrong silo address = %+v", r)
	}
	// The compatible API is Silo's, so calling it Jellyfin is caught.
	if r := s.TestFor(ctx, "jellyfin", si.compat.URL, "sa_key-1"); r.OK || !strings.Contains(r.Detail, "choose Silo") {
		t.Fatalf("as jellyfin = %+v", r)
	}
	if r := s.TestFor(ctx, "silo", si.compat.URL, "wrong"); r.OK || !strings.Contains(r.Detail, "Silo rejected the API key") || strings.Contains(r.Detail, "wrong") {
		t.Fatalf("wrong key = %+v", r)
	}

	// Saving: the same address for both is refused (it's the other port).
	if err := s.SaveConnection(ctx, Connection{Kind: "silo", URL: si.compat.URL, SiloURL: si.compat.URL, APIKey: "sa_key-1"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("same address = %v", err)
	}
	if err := s.SaveConnection(ctx, Connection{Kind: "silo", URL: si.compat.URL + "/", SiloURL: si.native.URL + "/", APIKey: "sa_key-1"}); err != nil {
		t.Fatal(err)
	}
	cfg := s.Config(ctx)
	if !s.IsSilo(ctx) || s.Label(ctx) != "Silo" || cfg.SiloURL != si.native.URL || cfg.ServerName != "silo-den" || cfg.Version != "12.1.0" {
		t.Fatalf("config = %+v", cfg)
	}
	if set.m[KeySiloURL] != si.native.URL || s.SiloClient(ctx) == nil {
		t.Fatalf("silo url = %q", set.m[KeySiloURL])
	}
	// The saved connection tests both with the saved key.
	if r := s.Test(ctx, "", ""); !r.OK {
		t.Fatalf("saved test = %+v", r)
	}
	// SaveFor (the old call) keeps the saved Silo address.
	if err := s.SaveFor(ctx, "", si.compat.URL, "", ""); err != nil || s.SiloURL(ctx) != si.native.URL {
		t.Fatalf("save keeps silo address = %v, %q", err, s.SiloURL(ctx))
	}

	// The index reads Silo's libraries by their ids; Watch links open Silo's own app.
	if err := s.idx.rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	it, ok := s.Locate(ctx, "movie", mediaserver.ExternalIDs{TMDB: 603})
	if !ok || it.ID != "02c00103db0400000000000000000000" {
		t.Fatalf("locate = %+v, %v", it, ok)
	}
	if u := s.WatchURL(ctx, "movie", mediaserver.ExternalIDs{TMDB: 603}); u != si.native.URL+"/item/movie-tmdb-603" {
		t.Fatalf("watch url = %s", u)
	}
	if u := s.WatchURL(ctx, "series", mediaserver.ExternalIDs{TVDB: 121361}); u != si.native.URL+"/item/series-tvdb-121361" {
		t.Fatalf("show watch url = %s", u)
	}
	// A public address is where people open Silo.
	if err := s.SaveConnection(ctx, Connection{Kind: "silo", URL: si.compat.URL, PublicURL: "https://silo.example.com", SiloURL: si.native.URL}); err != nil {
		t.Fatal(err)
	}
	if u := s.WatchURL(ctx, "movie", mediaserver.ExternalIDs{TMDB: 603}); u != "https://silo.example.com/item/movie-tmdb-603" {
		t.Fatalf("public watch url = %s", u)
	}

	// A whole-library scan is a /Library/Media/Updated report of the library's folders.
	sc := scanClient{s.Client(ctx)}
	if err := sc.RefreshSection(ctx, "01000000000000000000000000000002"); err != nil {
		t.Fatal(err)
	}
	if err := sc.RefreshSection(ctx, "01000000000000000000000000000009"); !errors.Is(err, jellyfin.ErrNotFound) {
		t.Fatalf("unknown library = %v", err)
	}
	si.mu.Lock()
	got := si.updates
	si.mu.Unlock()
	if len(got) != 1 || len(got[0]) != 2 || got[0][0].Path != "/media/tv" || got[0][1].Path != "/media/anime" {
		t.Fatalf("updates = %+v", got)
	}

	if d := DescribeFor("silo", jellyfin.ErrNotFound); !strings.Contains(d, "Allow Jellyfin apps to connect") {
		t.Errorf("describe 404 = %q", d)
	}

	// Disconnect forgets the Silo address too.
	if err := s.Disconnect(ctx); err != nil {
		t.Fatal(err)
	}
	if s.SiloURL(ctx) != "" || s.SiloClient(ctx) != nil {
		t.Fatal("silo address kept after disconnect")
	}
}

// The saved key goes to Silo's own address only when it's the saved one: a new Silo address
// needs the key typed again, on save and on test.
func TestSiloKeyOnlyToSavedSiloAddress(t *testing.T) {
	ctx := context.Background()
	s, _, si := newSiloHarness(t)
	if err := s.SaveConnection(ctx, Connection{Kind: "silo", URL: si.compat.URL, SiloURL: si.native.URL, APIKey: "sa_key-1"}); err != nil {
		t.Fatal(err)
	}
	other := newFakeSilo(t, "sa_key-1")
	if err := s.SaveConnection(ctx, Connection{Kind: "silo", URL: si.compat.URL, SiloURL: other.native.URL}); !errors.Is(err, ErrKeyForNewAddress) {
		t.Fatalf("new silo address without a key = %v", err)
	}
	if s.SiloURL(ctx) != si.native.URL {
		t.Fatal("the refused save changed the address")
	}
	r := s.TestConnection(ctx, "", "", other.native.URL, "")
	if r.OK || !strings.Contains(r.Detail, "Paste the API key") {
		t.Fatalf("test of a new silo address = %+v", r)
	}
	if b := other.nativeBearers(); len(b) != 0 {
		t.Fatalf("the saved key went to another address: %d calls", len(b))
	}
	// Typed again, it's fine.
	if err := s.SaveConnection(ctx, Connection{Kind: "silo", URL: si.compat.URL, SiloURL: other.native.URL, APIKey: "sa_key-1"}); err != nil {
		t.Fatal(err)
	}
	// Switching to another kind forgets the Silo address.
	if err := s.SaveConnection(ctx, Connection{Kind: "jellyfin", URL: si.compat.URL}); err != nil {
		t.Fatal(err)
	}
	if s.SiloURL(ctx) != "" || s.Config(ctx).SiloURL != "" {
		t.Fatal("silo address kept for a Jellyfin connection")
	}
}
