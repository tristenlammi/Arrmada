package torbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// Deleting a torrent TorBox says (in its own JSON) it doesn't have is success; anything
// else, a bare 404 or a "not exist" message without the code included, is still an error.
func TestDeleteOfAGoneTorrentIsSuccess(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   any // a map is sent as JSON; a string as HTML
		ok     bool
	}{
		{"item not found", http.StatusNotFound, map[string]any{"success": false, "error": "ITEM_NOT_FOUND", "detail": "The item you queried cannot be found."}, true},
		{"not owner", http.StatusConflict, map[string]any{"success": false, "error": "NOT_OWNER", "detail": "The item does not exist, or does not belong to the user."}, true},
		{"deleted", http.StatusOK, map[string]any{"success": true, "detail": "Torrent deleted successfully."}, true},
		{"bare 404 page", http.StatusNotFound, "<html>Not Found</html>", false},
		{"endpoint not found", http.StatusNotFound, map[string]any{"success": false, "error": "ENDPOINT_NOT_FOUND", "detail": "Not found"}, false},
		{"not-exist text, other code", http.StatusBadRequest, map[string]any{"success": false, "error": "DATABASE_ERROR", "detail": "Torrent does not exist."}, false},
		{"server error", http.StatusInternalServerError, map[string]any{"success": false, "error": "UNKNOWN_ERROR", "detail": "try later"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if s, ok := c.body.(string); ok {
					w.Header().Set("Content-Type", "text/html")
					w.WriteHeader(c.status)
					_, _ = w.Write([]byte(s))
					return
				}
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

// List pages through mylist (offset, limit) until a short page: the whole account.
func TestListPages(t *testing.T) {
	const total = 2*ListPage + 37
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		var page []map[string]any
		for i := off; i < total && i < off+lim; i++ {
			page = append(page, map[string]any{"id": i + 1, "name": "x", "hash": "h"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": page})
	}))
	defer srv.Close()
	cl := NewWithKey("k", WithBaseURL(srv.URL), WithInterval(time.Millisecond))
	items, err := cl.List(context.Background())
	if err != nil || len(items) != total || items[total-1].ID != strconv.Itoa(total) || calls != 3 {
		t.Fatalf("%d items in %d calls, %v", len(items), calls, err)
	}
}

// A page that fails makes the whole listing fail: never a partial list.
func TestListNeverPartial(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		page := make([]map[string]any, ListPage)
		for i := range page {
			page[i] = map[string]any{"id": i + 1}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": page})
	}))
	defer srv.Close()
	cl := NewWithKey("k", WithBaseURL(srv.URL), WithInterval(time.Millisecond))
	if items, err := cl.List(context.Background()); err == nil || items != nil {
		t.Fatalf("a failed page gave %d items, err %v", len(items), err)
	}
}
