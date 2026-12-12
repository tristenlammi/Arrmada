package indexer

import (
	"context"
	"reflect"
	"testing"
)

// A book tracker Prowlarr syncs (testdata's MyAnonamouse, Prowlarr id 2) is an ordinary
// Torznab row on Prowlarr's proxy: searched like any other, and nothing about it is
// special-cased. A row left over from the old built-in integration (switched off, secret
// wiped by migration 0364) is neither adopted nor touched by the sync.
func TestProwlarrSyncedBookTrackerIsPlainTorznab(t *testing.T) {
	f := newFakeProwlarr(t)
	s, _, _ := healthService(t)
	ctx := context.Background()
	old, err := s.Create(ctx, Indexer{Name: "MyAnonaMouse (removed)", Kind: Kind("myanonamouse"), ManagedNote: "retired"})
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
	if !s.Supports(row.Kind) || !s.Searched(row) {
		t.Fatalf("the synced row isn't searched: %+v", row)
	}
	if want := []string{MediaBook}; !reflect.DeepEqual(row.MediaTypes, want) {
		t.Fatalf("media = %v, want %v", row.MediaTypes, want)
	}

	got, err := s.Get(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != Kind("myanonamouse") || got.ProwlarrID != 0 || got.Enabled || got.Name != old.Name || got.ManagedNote != "retired" {
		t.Fatalf("the sync touched the retired row: %+v", got)
	}
	if s.Supports(got.Kind) {
		t.Fatal("the retired kind still has a searcher")
	}
}
