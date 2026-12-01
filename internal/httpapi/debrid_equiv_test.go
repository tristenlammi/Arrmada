package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
)

// The pace of the search for other cached releases: admin only, 404 while Off, kept within
// its limits, and the card shows the search's progress only while TorBox is on or paused.
func TestDebridEquivalentRate(t *testing.T) {
	s, calls, _ := newDebridServer(t)
	_, admin := s.user(t, "admin", auth.RoleAdmin)
	_, mgr := s.user(t, "mgr", auth.RoleManager)

	if rec := s.doJSON("PUT", "/api/v1/debrid/equivalents", admin, `{"per_hour":10}`); rec.Code != http.StatusNotFound {
		t.Fatalf("while off: HTTP %d", rec.Code)
	}
	if rec := s.do("GET", "/api/v1/debrid", admin); strings.Contains(rec.Body.String(), "equivalents") {
		t.Errorf("the card shows the search while off: %s", rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/key", admin, `{"value":"`+debridTestKey+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("key: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid", admin, `{"state":"paused"}`); rec.Code != http.StatusOK {
		t.Fatalf("paused: HTTP %d %s", rec.Code, rec.Body)
	}
	if rec := s.doJSON("PUT", "/api/v1/debrid/equivalents", mgr, `{"per_hour":10}`); rec.Code != http.StatusForbidden {
		t.Errorf("a manager set the pace: HTTP %d", rec.Code)
	}
	for _, bad := range []string{`{"per_hour":0}`, `{"per_hour":61}`, `{"per_hour":-3}`} {
		if rec := s.doJSON("PUT", "/api/v1/debrid/equivalents", admin, bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d", bad, rec.Code)
		}
	}
	rec := s.doJSON("PUT", "/api/v1/debrid/equivalents", admin, `{"per_hour":12}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("12 an hour: HTTP %d %s", rec.Code, rec.Body)
	}
	var st struct {
		Equivalents *struct {
			PerHour int `json:"per_hour"`
		} `json:"equivalents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Equivalents == nil || st.Equivalents.PerHour != 12 {
		t.Fatalf("card %s (%v)", rec.Body, err)
	}
	before := calls.Load()
	if rec := s.doJSON("PUT", "/api/v1/debrid/equivalents", admin, `{"per_hour":30}`); rec.Code != http.StatusOK {
		t.Fatalf("30 an hour: HTTP %d", rec.Code)
	}
	if calls.Load() != before {
		t.Error("setting the pace called TorBox")
	}
}
