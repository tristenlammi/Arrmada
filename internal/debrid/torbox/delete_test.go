package torbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Deleting a torrent TorBox doesn't have (already removed, purged) is success; any other
// refusal is still an error.
func TestDeleteOfAGoneTorrentIsSuccess(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   map[string]any
		ok     bool
	}{
		{"404", http.StatusNotFound, map[string]any{"success": false, "detail": "Not found"}, true},
		{"code", http.StatusOK, map[string]any{"success": false, "error": "ITEM_NOT_FOUND", "detail": "x"}, true},
		{"detail", http.StatusBadRequest, map[string]any{"success": false, "error": "DATABASE_ERROR", "detail": "Torrent does not exist."}, true},
		{"done", http.StatusOK, map[string]any{"success": true, "detail": "Torrent deleted."}, true},
		{"other", http.StatusInternalServerError, map[string]any{"success": false, "error": "UNKNOWN_ERROR", "detail": "try later"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				_ = json.NewEncoder(w).Encode(c.body)
			}))
			defer srv.Close()
			cl := NewWithKey("k", WithBaseURL(srv.URL), WithInterval(time.Millisecond))
			err := cl.Delete(context.Background(), "42")
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want ok=%v", err, c.ok)
			}
		})
	}
}
