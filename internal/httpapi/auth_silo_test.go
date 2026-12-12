package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tristenlammi/arrmada/internal/apikeys"
	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/jellyfinsvc"
	"github.com/tristenlammi/arrmada/internal/silo"
)

// Sign in with Silo: the Jellyfin slot set up for Silo signs people in through Silo's
// Jellyfin-compatible API like Jellyfin, but that API calls nobody an administrator, so
// Silo's own API is asked who is. An administrator's profile is never made a requester.
func TestSiloSignIn(t *testing.T) {
	f := newFakeJellyfin(t)
	ownerID, aliceID := silo.PseudoUserID("1", "primary"), silo.PseudoUserID("7", "primary")
	f.user("owner", "owner-password-1", ownerID, false, false) // Silo says false for everyone
	f.user("alice", "alice-password-1", aliceID, false, false)
	var asked atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa_admin-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		asked.Add(1)
		switch r.URL.Path {
		case "/api/v2/admin/users":
			_, _ = w.Write([]byte(`{"items":[{"id":"1","username":"owner","role":"admin","enabled":true,"is_owner":true},{"id":"7","username":"alice","role":"user","enabled":true}],"page":{"has_more":false}}`))
		case "/api/v2/admin/users/1/profiles":
			_, _ = w.Write([]byte(`{"items":[{"id":"primary","name":"","is_primary":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(native.Close)
	var logs lockedBuffer
	s := newRouteServer(t, func(d *Deps) {
		d.Log = slog.New(slog.NewTextHandler(&logs, nil))
		d.Jellyfin = jellyfinsvc.New(jellyfinsvc.Options{Settings: d.Settings, Keys: apikeys.NewStore(d.Settings), Version: "test", Log: d.Log})
	})
	ctx := context.Background()
	for k, v := range map[string]string{jellyfinsvc.KeyURL: f.srv.URL, jellyfinsvc.KeyServerKind: "silo", jellyfinsvc.KeySiloURL: native.URL} {
		_ = s.deps.Settings.Set(ctx, k, v)
	}
	if err := apikeys.NewStore(s.deps.Settings).Set(ctx, apikeys.Jellyfin, "sa_admin-key"); err != nil {
		t.Fatal(err)
	}
	_ = s.deps.Settings.SetBool(ctx, keyJellyfinLoginEnabled, true)

	if rec := s.do("GET", "/api/v1/status", nil); !strings.Contains(rec.Body.String(), `"jellyfin_server_kind":"silo"`) || !strings.Contains(rec.Body.String(), `"jellyfin_quickconnect":true`) {
		t.Errorf("status = %s", rec.Body)
	}

	// Words name Silo.
	rec := jfLogin(s, lan, "alice", "nope-nope-1")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Wrong Silo username or password") {
		t.Fatalf("wrong password: HTTP %d %s", rec.Code, rec.Body)
	}

	// An ordinary Silo user becomes a requester.
	u := signedInAs(t, jfLogin(s, lan, "alice", "alice-password-1"))
	if u.Role != auth.RoleRequester || s.auth.JellyfinIDForUser(ctx, u.ID) != aliceID {
		t.Errorf("alice = %+v", u)
	}

	// Silo's administrator isn't, though Silo's Jellyfin-compatible API said they aren't one.
	before, _ := s.auth.UserCount(ctx)
	rec = jfLogin(s, lan, "owner", "owner-password-1")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Silo administrator") {
		t.Fatalf("silo admin: HTTP %d %s, want 409", rec.Code, rec.Body)
	}
	noSession(t, rec)
	if after, _ := s.auth.UserCount(ctx); after != before {
		t.Errorf("an account was made for Silo's administrator")
	}
	if asked.Load() == 0 {
		t.Error("Silo's own API was never asked")
	}
	if strings.Contains(logs.buf.String(), "sa_admin-key") || strings.Contains(logs.buf.String(), "owner-password-1") {
		t.Error("a secret reached the log")
	}
	if _, _, keyed := f.counts(); keyed != 0 {
		t.Errorf("%d sign-in calls carried the key", keyed)
	}
}

// The connection card's routes carry Silo's own address: saved with the kind, kept when a
// save leaves it out, cleared when blank, and never moved to a new address without the key.
func TestSiloConnectionRoutes(t *testing.T) {
	s := newJellyfinRouteServer(t)
	jf := fakeJellyfinServer(t) // answers the Jellyfin-compatible calls the save makes
	_, admin := s.user(t, "admin@example.com", auth.RoleAdmin)
	put := func(body string) *httptest.ResponseRecorder { return s.doJSON("PUT", "/api/v1/jellyfin", admin, body) }

	rec := put(`{"server_kind":"silo","url":"` + jf.URL + `","silo_url":"http://silo.lan:8090/","api_key":"` + secretJellyfinKey + `"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"server_kind":"silo"`) || !strings.Contains(rec.Body.String(), `"silo_url":"http://silo.lan:8090"`) {
		t.Fatalf("save: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := put(`{"url":"` + jf.URL + `","public_url":""}`); !strings.Contains(rec.Body.String(), `"silo_url":"http://silo.lan:8090"`) {
		t.Errorf("a save without silo_url dropped it: %s", rec.Body)
	}
	if rec := put(`{"url":"` + jf.URL + `","silo_url":"http://elsewhere.example:8090"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errKeyForNewAddress) {
		t.Errorf("new silo address, no key: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := put(`{"url":"` + jf.URL + `","silo_url":""}`); !strings.Contains(rec.Body.String(), `"silo_url":""`) {
		t.Errorf("a blank silo_url kept it: %s", rec.Body)
	}
	rec = put(`{"server_kind":"plex","url":"` + jf.URL + `"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Silo") {
		t.Errorf("unknown kind: HTTP %d %s", rec.Code, rec.Body)
	}
}
