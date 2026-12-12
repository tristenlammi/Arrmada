package health

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A retired indexer row is said once per row, with the note left on it and a link to its
// card; nothing is said when there are none, or when the list can't be read.
func TestRetiredIndexersCheck(t *testing.T) {
	ctx := context.Background()
	note := "The built-in integration was removed. Add it in Prowlarr instead."
	rows := []RetiredIndexer{{ID: 7, Name: "Old (removed)", Note: note}, {ID: 9, Name: "Bare"}}
	got := RetiredIndexersCheck(func(context.Context) ([]RetiredIndexer, error) { return rows, nil }).Run(ctx)
	if len(got) != 2 {
		t.Fatalf("findings = %+v", got)
	}
	if got[0].Key != "indexers.retired.7" || got[0].Level != LevelWarning || got[0].Message != "Old (removed): "+note {
		t.Errorf("first finding = %+v", got[0])
	}
	if got[0].Fix == nil || !strings.Contains(got[0].Fix.Path, "indexer-7") {
		t.Errorf("first finding doesn't link to its card: %+v", got[0].Fix)
	}
	if !strings.Contains(got[1].Message, "Prowlarr") {
		t.Errorf("a row with no note gets no guidance: %q", got[1].Message)
	}

	if got := RetiredIndexersCheck(func(context.Context) ([]RetiredIndexer, error) { return nil, nil }).Run(ctx); len(got) != 0 {
		t.Errorf("no rows, findings = %+v", got)
	}
	if got := RetiredIndexersCheck(func(context.Context) ([]RetiredIndexer, error) { return rows, errors.New("db") }).Run(ctx); len(got) != 0 {
		t.Errorf("unreadable list, findings = %+v", got)
	}
}
