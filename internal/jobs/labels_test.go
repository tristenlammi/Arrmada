package jobs

import (
	"context"
	"testing"
)

// A kind in words: its own label, else spelled out from its key.
func TestKindLabel(t *testing.T) {
	for kind, want := range map[string]string{
		"debrid.torbox_pick":  "Take from TorBox",
		"debrid.delete_local": "Delete (Locally)",
		"task":                "Run now",
		"convert.group_retry": "Convert group retry",
		"":                    "Background work",
	} {
		if got := KindLabel(kind); got != want {
			t.Errorf("KindLabel(%q) = %q, want %q", kind, got, want)
		}
	}
	if !Labelled("movie.search") || Labelled("convert.group_retry") {
		t.Error("Labelled is wrong")
	}
}

// job.updated carries the kind in words, so a page that first hears of a job on the
// socket can name it without asking.
func TestUpdatedEventCarriesLabel(t *testing.T) {
	r, bus, _ := newRunner(t)
	id, _, _ := r.Submit(context.Background(), Spec{Kind: "debrid.torbox_pick", Target: "series:1", Fn: func(context.Context, *Progress) (any, error) { return nil, nil }})
	waitJob(t, r, id)
	bus.mu.Lock()
	defer bus.mu.Unlock()
	if len(bus.evs) == 0 {
		t.Fatal("no events")
	}
	for _, e := range bus.evs {
		if e["label"] != "Take from TorBox" {
			t.Fatalf("event %v has no label", e)
		}
	}
}
