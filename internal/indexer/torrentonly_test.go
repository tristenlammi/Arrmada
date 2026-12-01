package indexer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A torrent-only search (TorBox's search for other cached releases) never asks a Usenet
// indexer, even with a usenet client, so a newznab API quota isn't spent on results it
// would throw away. The normal search still asks it.
func TestTorrentOnlySearchSkipsUsenet(t *testing.T) {
	var hits atomic.Int32
	nzb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`<rss><channel></channel></rss>`))
	}))
	t.Cleanup(nzb.Close)
	s, _, _ := healthService(t)
	ctx := context.Background()
	s.SetUsenetAvailable(func() bool { return true })
	if _, err := s.Create(ctx, Indexer{Name: "NZB", Kind: KindNewznab, URL: nzb.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	q := dune
	q.TorrentOnly = true
	if _, err := s.Search(ctx, q); !errors.Is(err, ErrNoIndexers) {
		t.Fatalf("torrent-only search with only a usenet indexer = %v, want no indexers", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the usenet indexer got %d requests", hits.Load())
	}
	if _, err := s.Search(ctx, dune); err != nil {
		t.Fatal(err)
	}
	if hits.Load() == 0 {
		t.Fatal("the normal search no longer asks the usenet indexer")
	}
}
