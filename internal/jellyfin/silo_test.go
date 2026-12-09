package jellyfin

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// The same client speaking to Silo's Jellyfin-compatible API. The fixtures in testdata/silo/
// follow the response shapes in Silo's source and docs (internal/jellycompat and
// docs/jellycompat-api.md in Silo-Server/silo-server), not a captured server. What each test
// pins is the difference from Jellyfin: dashed item ids, no refresh routes, /Sessions that
// only knows the caller, and the Watch link into Silo's own web app.

func (f *fake) silo() *Client {
	return NewFor(ServerSilo, f.srv.URL+"/", "sa_the-api-key", "dev-1", "0.9.1", nil)
}

func TestSiloKind(t *testing.T) {
	for in, want := range map[string]string{"silo": ServerSilo, " Silo ": ServerSilo, "SILO": ServerSilo, "silos": ServerJellyfin} {
		if got := NormalizeServerKind(in); got != want {
			t.Errorf("NormalizeServerKind(%q) = %q, want %q", in, got, want)
		}
	}
	if ServerLabel("silo") != "Silo" {
		t.Error("label")
	}
	c := NewFor("silo", "http://x", "", "", "", nil)
	if !c.IsSilo() || c.IsEmby() || c.Kind() != ServerSilo {
		t.Error("kind")
	}
}

func TestSiloHeadersAndIdentity(t *testing.T) {
	f := newFake(t)
	f.json("GET /System/Info", "silo/system_info.json")
	si, err := f.silo().SystemInfo(bg)
	if err != nil {
		t.Fatal(err)
	}
	if si.ServerName != "silo-den" || si.Version != "12.1.0" || si.ProductName != "Jellyfin Server" {
		t.Errorf("system info = %+v", si)
	}
	r, _ := f.last()
	// Silo reads Jellyfin's own header; no Emby headers, nothing in the query.
	if got := authParts(t, r.Header.Get("Authorization")); got["Token"] != "sa_the-api-key" || got["Client"] != "Arrmada" {
		t.Errorf("authorization = %v", got)
	}
	if r.Header.Get("X-Emby-Token") != "" || r.URL.Path != "/System/Info" || strings.Contains(r.URL.RawQuery, "sa_") {
		t.Errorf("request = %s %q %q", r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Emby-Token"))
	}

	// Branding names Silo; a Jellyfin's doesn't.
	f.json("GET /Branding/Configuration", "silo/branding.json")
	b, err := f.silo().Branding(bg)
	if err != nil || !b.LooksLikeSilo() {
		t.Fatalf("branding = %+v, %v", b, err)
	}
	if r, _ := f.last(); r.Header.Get("Authorization") == "" || strings.Contains(r.Header.Get("Authorization"), "sa_") {
		t.Errorf("branding must go without the key: %q", r.Header.Get("Authorization"))
	}
	if (Branding{LoginDisclaimer: "Welcome to the den"}).LooksLikeSilo() {
		t.Error("an ordinary disclaimer isn't Silo")
	}
}

func TestSiloItemIDs(t *testing.T) {
	f := newFake(t)
	f.json("GET /Items", "silo/items_latest.json")
	f.json("GET /Library/VirtualFolders", "silo/virtual_folders.json")
	c := f.silo()

	items, err := c.RecentlyAdded(bg, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	ep := items[0]
	// Silo's dashed ids come back as Jellyfin's 32 hex digits.
	if ep.ID != "02c3030691b407010100000000000000" || ep.SeriesID != "02c1030691b407000000000000000000" || ep.SeasonID != "04c2030691b407010000000000000000" {
		t.Errorf("episode ids = %q %q %q", ep.ID, ep.SeriesID, ep.SeasonID)
	}
	if items[1].ID != "02c00103db0400000000000000000000" || items[1].ProviderIDs.TMDB != 603 {
		t.Errorf("movie = %+v", items[1])
	}

	// And go out dashed again.
	if _, err := c.Items(bg, ItemsQuery{IDs: []string{items[1].ID, "1201"}, ParentID: "01000000000000000000000000000001"}); err != nil {
		t.Fatal(err)
	}
	r, _ := f.last()
	if q := r.URL.Query(); q.Get("ids") != "02c00103-db04-0000-0000-000000000000,1201" || q.Get("parentId") != "01000000-0000-0000-0000-000000000001" {
		t.Errorf("query = %q", r.URL.RawQuery)
	}

	vfs, err := c.VirtualFolders(bg)
	if err != nil || len(vfs) != 2 || vfs[1].ItemID != "01000000000000000000000000000002" || len(vfs[1].Locations) != 2 {
		t.Fatalf("libraries = %+v, %v", vfs, err)
	}
}

func TestSiloImageDashed(t *testing.T) {
	f := newFake(t)
	f.routes["GET /Items/02c00103-db04-0000-0000-000000000000/Images/Primary"] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/webp")
		_, _ = w.Write([]byte("img"))
	}
	resp, err := f.silo().Image(bg, "02c00103db0400000000000000000000", ImagePrimary, 300)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// Emby's numbers aren't ids Silo knows.
	if _, err := f.silo().Image(bg, "1201", ImagePrimary, 0); err == nil {
		t.Error("a numeric id was fetched from Silo")
	}
}

func TestSiloUnsupported(t *testing.T) {
	f := newFake(t)
	c := f.silo()
	if err := c.RefreshLibrary(bg); !errors.Is(err, ErrUnsupported) {
		t.Errorf("refresh library = %v", err)
	}
	if err := c.RefreshItem(bg, "01000000000000000000000000000001", false); !errors.Is(err, ErrUnsupported) {
		t.Errorf("refresh item = %v", err)
	}
	if _, err := c.Sessions(bg, 0); !errors.Is(err, ErrUnsupported) {
		t.Errorf("sessions = %v", err)
	}
	f.mu.Lock()
	n := len(f.seen)
	f.mu.Unlock()
	if n != 0 {
		t.Errorf("%d requests sent for calls Silo doesn't offer", n)
	}
}

func TestSiloSignIn(t *testing.T) {
	f := newFake(t)
	f.json("POST /Users/AuthenticateByName", "silo/authenticate_by_name.json")
	f.routes["GET /QuickConnect/Enabled"] = func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("true")) }
	c := f.silo()
	res, err := c.AuthenticateByName(bg, "alice#Kids", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if res.User.ID != "687e9c13ba9e577e84693bf6a4a879c9" || res.User.Name != "alice#Kids" || res.User.Policy.IsAdministrator {
		t.Fatalf("user = %+v", res.User)
	}
	r, body := f.last()
	if strings.Contains(r.Header.Get("Authorization"), "sa_") || !strings.Contains(body, `"Username":"alice#Kids"`) {
		t.Errorf("sign-in sent the key or the wrong name: %q %s", r.Header.Get("Authorization"), body)
	}
	// Silo has Quick Connect.
	if on, err := c.QuickConnectEnabled(bg); err != nil || !on {
		t.Errorf("quick connect = %v, %v", on, err)
	}
}

func TestSiloWatchURL(t *testing.T) {
	const web, compat, server = "https://silo.example.com/", "http://192.168.1.30:8096", "8f0c3a52-6d1e-4b7a-9c35-2e4f6a8b0d17"
	if u := SiloWatchURL(web, compat, server, "02c00103db0400000000000000000000"); u != "https://silo.example.com/item/movie-tmdb-603" {
		t.Errorf("movie = %s", u)
	}
	if u := WatchURLFor(ServerSilo, web, server, "02c10306-91b4-0700-0000-000000000000"); u != "https://silo.example.com/item/series-tvdb-121361" {
		t.Errorf("show = %s", u)
	}
	// An id that doesn't translate opens in the Jellyfin web app Silo serves.
	if u := SiloWatchURL(web, compat, server, "9f1c2b3a4d5e5f6081728394a5b6c7d8"); u != compat+"/web/#/details?id=9f1c2b3a-4d5e-5f60-8172-8394a5b6c7d8&serverId="+server {
		t.Errorf("fallback = %s", u)
	}
	// So does any id when no Silo web address is known.
	if u := SiloWatchURL("", compat, server, "02c00103db0400000000000000000000"); !strings.HasPrefix(u, compat+"/web/#/details?id=02c00103-db04") {
		t.Errorf("no web address = %s", u)
	}
	if SiloWatchURL(web, compat, server, "") != "" {
		t.Error("no item, no link")
	}
}
