package indexer

import (
	"context"
	"reflect"
	"testing"
)

// A book tracker Prowlarr syncs (testdata's MyAnonamouse, Prowlarr id 2) is an ordinary
// Torznab row on Prowlarr's proxy: searched like any other, and nothing about it is
// special-cased, and never mapped to the built-in kind. A built-in MyAnonaMouse row is
// neither adopted nor touched by the sync.
func TestProwlarrSyncedBookTrackerIsPlainTorznab(t *testing.T) {
	f := newFakeProwlarr(t)
	s, _, _ := healthService(t)
	ctx := context.Background()
	old, err := s.Create(ctx, Indexer{Name: "MyAnonaMouse", Kind: KindMAM, ManagedNote: "mine"})
	if err != nil {
		t.Fatal(err)
	}

	f.sync(t, s)
	row, ok := byProwlarrID(t, s)[2]
	if !ok {
		t.Fatal("the Prowlarr book tracker wasn't synced")
	}
	if row.Kind != KindTorznab || row.URL != f.srv.URL+"/2/api" || row.APIKey != "prowlarr-key" || !row.Enabled {
		t.Fatalf("synced row = %+v, want an enabled Torznab row on Prowlarr's proxy", row)
	}
	if want := []string{MediaBook}; !reflect.DeepEqual(row.MediaTypes, want) {
		t.Fatalf("media = %v, want %v", row.MediaTypes, want)
	}

	got, err := s.Get(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != KindMAM || got.ProwlarrID != 0 || got.Enabled || got.Name != old.Name || got.ManagedNote != "mine" {
		t.Fatalf("the sync touched the built-in row: %+v", got)
	}
}
