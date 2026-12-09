package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/quality"
)

// "Replace for" accepts language (#125) on create and update, and still refuses a value
// it doesn't know, naming every one it does.
func TestQualityProfileUpgradeTriggerValidation(t *testing.T) {
	s := newRouteServer(t, func(d *Deps) { d.Quality = quality.NewService(d.Store.DB()) })
	_, mgr := s.user(t, "mgr@example.com", auth.RoleManager)

	rec := s.doJSON("POST", "/api/v1/quality/profiles", mgr,
		`{"media_type":"movie","name":"Italian first","upgrades_enabled":true,"upgrade_trigger":"language","ideal":{"language":{"it":"must","en":"avoid"}}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with language: HTTP %d: %s", rec.Code, rec.Body)
	}
	var created quality.StoredProfile
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.UpgradeTrigger != quality.TriggerLanguage {
		t.Fatalf("created with trigger %q, want language", created.UpgradeTrigger)
	}

	path := fmt.Sprintf("/api/v1/quality/profiles/%d", created.ID)
	created.UpgradeTrigger = quality.TriggerResolution
	body, _ := json.Marshal(created)
	if rec := s.doJSON("PUT", path, mgr, string(body)); rec.Code != http.StatusOK {
		t.Fatalf("update to resolution: HTTP %d: %s", rec.Code, rec.Body)
	}
	created.UpgradeTrigger = quality.TriggerLanguage
	body, _ = json.Marshal(created)
	if rec := s.doJSON("PUT", path, mgr, string(body)); rec.Code != http.StatusOK {
		t.Fatalf("update back to language: HTTP %d: %s", rec.Code, rec.Body)
	}
	got, err := s.deps.Quality.GetStored(t.Context(), fmt.Sprintf("custom:%d", created.ID))
	if err != nil || got.UpgradeTrigger != quality.TriggerLanguage {
		t.Fatalf("stored trigger %q (%v), want language", got.UpgradeTrigger, err)
	}

	rec = s.doJSON("POST", "/api/v1/quality/profiles", mgr, `{"media_type":"movie","name":"Bad","upgrade_trigger":"audio"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "language") {
		t.Errorf("unknown trigger: HTTP %d: %s", rec.Code, rec.Body)
	}
}
