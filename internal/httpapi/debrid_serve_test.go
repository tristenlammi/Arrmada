package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/apikeys"
	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/dav"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/debrid/torbox"
)

// newDebridDAVServer is newDebridServer with Arrmada's WebDAV wired in.
func newDebridDAVServer(t *testing.T) *routeServer {
	t.Helper()
	calls := &atomic.Int32{}
	fake := torboxFake(t, calls)
	s := newRouteServer(t, func(d *Deps) {
		keys := apikeys.NewStore(d.Settings)
		tb := torbox.New(keys.Func(debrid.KeyID), torbox.WithBaseURL(fake.URL), torbox.WithInterval(time.Millisecond))
		svc := &debrid.Service{
			DB: d.Store.DB(), Settings: d.Settings, Keys: keys,
			Provider: tb,
			ForKey:   func(k string) debrid.Provider { return tb.WithKey(k) },
			Log:      d.Log,
		}
		d.Debrid = svc
		d.DebridDAV = &dav.Handler{Source: svc, Prefix: debrid.DAVPath, Log: d.Log}
	})
	t.Cleanup(func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil) })
	return s
}

func (s *routeServer) dav(method, path, remote, user, pass, ctype, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://arrmada.local"+path, strings.NewReader(body))
	r.RemoteAddr = remote
	if user != "" {
		r.SetBasicAuth(user, pass)
	}
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	r.Header.Set("Depth", "1")
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, r)
	return rec
}

// The WebDAV is 404 while Off; On, rclone signs in with the mount login (an admin-only
// route shows it), PROPFIND with an XML body gets through, and it stays LAN only.
func TestDebridDAVRoute(t *testing.T) {
	s := newDebridDAVServer(t)
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	_, mgr := s.user(t, "mgr", auth.RoleManager)
	const lan = "172.17.0.5:40000"
	const body = `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:allprop/></d:propfind>`

	// Off: nothing answers, and there's no login to show.
	if rec := s.dav("PROPFIND", "/dav/debrid/", lan, "arrmada", "x", "application/xml", body); rec.Code != http.StatusNotFound {
		t.Fatalf("off: HTTP %d", rec.Code)
	}
	if rec := s.do("GET", "/api/v1/debrid/mount", admin); rec.Code != http.StatusNotFound {
		t.Fatalf("mount info while off: HTTP %d", rec.Code)
	}
	if rec := s.do("GET", "/api/v1/dashboard", admin); strings.Contains(rec.Body.String(), `"debrid"`) {
		t.Errorf("the dashboard names debrid while it's off")
	}

	if rec := s.doJSON("PUT", "/api/v1/debrid/key", admin, `{"value":"`+debridTestKey+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("key: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"on"}`); rec.Code != http.StatusOK {
		t.Fatalf("on: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.do("GET", "/api/v1/debrid/mount", mgr); rec.Code != http.StatusForbidden {
		t.Errorf("manager reading the mount login: HTTP %d", rec.Code)
	}
	rec := s.do("GET", "/api/v1/debrid/mount", admin)
	var m debrid.Mount
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &m) != nil || m.User != "arrmada" || len(m.Password) < 32 ||
		m.ArrmadaRoot != debridpath.DefaultArrmada || m.TorBoxRoot != debridpath.DefaultTorBox {
		t.Fatalf("mount: HTTP %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), debridTestKey) {
		t.Error("the mount answer carries the TorBox key")
	}

	if rec := s.dav("PROPFIND", "/dav/debrid/", lan, "", "", "application/xml", body); rec.Code != http.StatusUnauthorized {
		t.Errorf("no login: HTTP %d", rec.Code)
	}
	if rec := s.dav("PROPFIND", "/dav/debrid/", lan, "arrmada", "wrong", "application/xml", body); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password: HTTP %d", rec.Code)
	}
	rec = s.dav("PROPFIND", "/dav/debrid/", lan, "arrmada", m.Password, "application/xml", body)
	if rec.Code != http.StatusMultiStatus || !strings.Contains(rec.Body.String(), "<D:href>/dav/debrid/</D:href>") {
		t.Fatalf("propfind: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.dav("PROPFIND", "/dav/debrid/", lan, "arrmada", m.Password, "text/xml", body); rec.Code != http.StatusMultiStatus {
		t.Errorf("text/xml body: HTTP %d", rec.Code)
	}
	// rclone sends its PROPFIND body with no Content-Type at all.
	if rec := s.dav("PROPFIND", "/dav/debrid/", lan, "arrmada", m.Password, "", body); rec.Code != http.StatusMultiStatus {
		t.Errorf("untyped body (rclone): HTTP %d %s", rec.Code, rec.Body)
	}
	// Any other declared type is still refused.
	if rec := s.dav("PROPFIND", "/dav/debrid/", lan, "arrmada", m.Password, "text/plain", body); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain body: HTTP %d, want 415", rec.Code)
	}
	if rec := s.dav("OPTIONS", "/dav/debrid/", lan, "arrmada", m.Password, "", ""); rec.Code != http.StatusOK || rec.Header().Get("DAV") == "" {
		t.Errorf("options: HTTP %d", rec.Code)
	}
	// From outside the network: refused before the login is even looked at.
	if rec := s.dav("PROPFIND", "/dav/debrid/", "203.0.113.9:5000", "arrmada", m.Password, "application/xml", body); rec.Code != http.StatusForbidden {
		t.Errorf("from outside: HTTP %d, want 403", rec.Code)
	}

	// The dashboard counts what's served from TorBox apart from local space.
	rec = s.do("GET", "/api/v1/dashboard", admin)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"debrid":{"files":0,"bytes":0}`) {
		t.Errorf("dashboard: HTTP %d %s", rec.Code, rec.Body)
	}

	// Moving the mounts: validated.
	if rec := s.doJSON("PUT", "/api/v1/debrid/mount", admin, `{"arrmada_root":"/mnt/a","torbox_root":"/mnt/a/b"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("nested mounts: HTTP %d", rec.Code)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/mount", admin, `{"arrmada_root":"/mnt/x/arrmada","torbox_root":"/mnt/x/torbox"}`); rec.Code != http.StatusOK {
		t.Errorf("new mounts: HTTP %d %s", rec.Code, rec.Body)
	}
	if r, ok := debridpath.Current(); !ok || r.Arrmada != "/mnt/x/arrmada" {
		t.Errorf("debridpath not moved: %+v %v", r, ok)
	}

	// Off again: 404, and the login no longer works.
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"off"}`); rec.Code != http.StatusOK {
		t.Fatalf("off: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.dav("PROPFIND", "/dav/debrid/", lan, "arrmada", m.Password, "application/xml", body); rec.Code != http.StatusNotFound {
		t.Errorf("off again: HTTP %d", rec.Code)
	}
	if debridpath.Active() {
		t.Error("off left the debrid paths set")
	}
}
