package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/indexer"
)

// The built-in MyAnonaMouse kind is gone: adding, testing or keeping one is refused with
// a 400 that says to go through Prowlarr instead, rather than a bare "unknown kind".
func TestRetiredIndexerKindIsRefused(t *testing.T) {
	a, svc := indexerAPI(t)
	ctx := context.Background()

	errorOf := func(t *testing.T, body string) string {
		t.Helper()
		var out struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal([]byte(body), &out)
		return out.Message
	}
	wantProwlarr := func(t *testing.T, what string, code int, body string) {
		t.Helper()
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400 (%s)", what, code, body)
		}
		if msg := errorOf(t, body); !strings.Contains(msg, "Prowlarr") || !strings.Contains(msg, "removed") {
			t.Fatalf("%s: message %q doesn't point to Prowlarr", what, msg)
		}
	}

	w := callIndexer(t, a.handleCreateIndexer, http.MethodPost, "/api/v1/indexers", "",
		`{"name":"MAM","kind":"myanonamouse","api_key":"session"}`)
	wantProwlarr(t, "create", w.Code, w.Body.String())
	if list, _ := svc.List(ctx); len(list) != 0 {
		t.Fatalf("a refused create still saved a row: %+v", list)
	}

	w = callIndexer(t, a.handleTestIndexerSettings, http.MethodPost, "/api/v1/indexers/test", "",
		`{"name":"MAM","kind":"myanonamouse","api_key":"session"}`)
	wantProwlarr(t, "test settings", w.Code, w.Body.String())

	// A row the migration retired: an edit that keeps its kind (switching it back on, say)
	// is refused too, so it can't come back to life.
	row, err := svc.Create(ctx, indexer.Indexer{Name: "MAM (removed)", Kind: indexer.Kind("myanonamouse")})
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(row.ID, 10)
	w = callIndexer(t, a.handleUpdateIndexer, http.MethodPut, "/api/v1/indexers/"+id, id,
		`{"name":"MAM","kind":"myanonamouse","enabled":true}`)
	wantProwlarr(t, "update", w.Code, w.Body.String())
	if got, _ := svc.Get(ctx, row.ID); got.Enabled {
		t.Fatalf("a refused update switched the row on: %+v", got)
	}
	if svc.Supports(indexer.Kind("myanonamouse")) {
		t.Fatal("the retired kind still has a searcher")
	}

	// Every kind that's still built in is still accepted the same way.
	for _, k := range []indexer.Kind{indexer.KindTorznab, indexer.KindNewznab, indexer.KindTorrentLeech, indexer.KindX1337} {
		if !svc.Supports(k) {
			t.Errorf("kind %q lost its searcher", k)
		}
	}
	w = callIndexer(t, a.handleCreateIndexer, http.MethodPost, "/api/v1/indexers", "",
		`{"name":"Elsewhere","kind":"bogus"}`)
	if w.Code != http.StatusBadRequest || errorOf(t, w.Body.String()) != "unknown indexer kind" {
		t.Fatalf("an unknown kind: %d %s", w.Code, w.Body)
	}
}
