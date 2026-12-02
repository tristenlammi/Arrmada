package torbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// What requests (Phase 3) read from TorBox: the plan's per-download limit, cooldown_until
// in either form, and one item by id, with the key kept out of every error.
func TestRequestReads(t *testing.T) {
	me := map[string]any{"plan": 2, "cooldown_until": "2026-12-01T10:00:00Z"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/api/user/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": me})
		case "/v1/api/torrents/mylist":
			if r.URL.Query().Get("id") != "42" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "ITEM_NOT_FOUND", "detail": "no item for token=" + testKey})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
				"id": 42, "hash": "ABC", "name": "Sintel", "size": 10, "download_state": "cached",
				"files": []map[string]any{{"id": 0, "name": "Sintel/Sintel.mkv", "size": 10}},
			}})
		}
	}))
	t.Cleanup(srv.Close)
	c := NewWithKey(testKey, WithBaseURL(srv.URL), WithInterval(time.Millisecond))
	ctx := context.Background()

	a, err := c.Account(ctx)
	if err != nil || a.PlanName != "Pro" || a.MaxDownloadBytes != 1<<40 || a.CooldownUntil != "2026-12-01T10:00:00Z" {
		t.Fatalf("Pro account: %+v %v", a, err)
	}
	me = map[string]any{"plan": 3, "cooldown_until": 1_800_000_000}
	if a, _ = c.Account(ctx); a.MaxDownloadBytes != 200<<30 || a.CooldownUntil != time.Unix(1_800_000_000, 0).UTC().Format(time.RFC3339) {
		t.Fatalf("Standard account: %+v", a)
	}
	me = map[string]any{"plan": 1, "cooldown_until": nil}
	if a, _ = c.Account(ctx); a.MaxDownloadBytes != 200<<30 || a.CooldownUntil != "" {
		t.Fatalf("Essential account: %+v", a)
	}

	it, err := c.Item(ctx, "42")
	if err != nil || it.ID != "42" || it.Hash != "abc" || it.State != "cached" || len(it.Files) != 1 || it.Files[0].ID != "0" {
		t.Fatalf("item: %+v %v", it, err)
	}
	_, err = c.Item(ctx, "7")
	if err == nil || strings.Contains(err.Error(), testKey) {
		t.Fatalf("a missing item's error must come back without the key: %v", err)
	}
}

// Transient: TorBox unwell (no answer, a timeout, 5xx, 429) pauses the request path; a
// refusal (another 4xx, a bad key) or the caller's cancellation doesn't.
func TestTransient(t *testing.T) {
	status := 503
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "SOME_ERROR", "detail": "no"})
	}))
	t.Cleanup(srv.Close)
	c := NewWithKey(testKey, WithBaseURL(srv.URL), WithInterval(time.Millisecond))
	ctx := context.Background()
	isTransient := func(err error) bool {
		var tr interface{ Transient() bool }
		return errors.As(err, &tr) && tr.Transient()
	}
	for _, c2 := range []struct {
		status int
		want   bool
	}{{503, true}, {500, true}, {429, true}, {400, false}, {404, false}, {401, false}, {403, false}} {
		status = c2.status
		_, err := c.Account(ctx)
		if err == nil || isTransient(err) != c2.want {
			t.Errorf("HTTP %d: transient=%v, want %v (%v)", c2.status, isTransient(err), c2.want, err)
		}
	}
	dead := NewWithKey(testKey, WithBaseURL("http://127.0.0.1:1"), WithInterval(time.Millisecond))
	if _, err := dead.Account(ctx); !isTransient(err) {
		t.Errorf("no answer: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := dead.Account(cancelled); isTransient(err) {
		t.Errorf("the caller's cancellation read as TorBox unwell: %v", err)
	}
}
