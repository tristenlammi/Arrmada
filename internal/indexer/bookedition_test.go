package indexer

import "testing"

// A general tracker has no edition category, so the word in the query is all it has —
// its release NAMES carry "audiobook". This is the case the old code was written for.
func TestTorznabTextAppendsAudiobookOnly(t *testing.T) {
	base := SearchQuery{Text: "Harper L. Woods Coven"}

	audio := base
	audio.BookEdition = "audiobook"
	if got, want := torznabText(audio), "Harper L. Woods Coven audiobook"; got != want {
		t.Errorf("audiobook query = %q, want %q", got, want)
	}

	// "ebook" rarely appears in a release name, so appending it would filter out the very
	// releases it was meant to find.
	ebook := base
	ebook.BookEdition = "ebook"
	if got := torznabText(ebook); got != base.Text {
		t.Errorf("ebook query = %q, want it unchanged", got)
	}
	if got := torznabText(base); got != base.Text {
		t.Errorf("no-edition query = %q, want it unchanged", got)
	}
	// Nothing to append to: a recent-feed query with no text must stay empty, or it turns
	// into a search for the word "audiobook".
	empty := SearchQuery{BookEdition: "audiobook"}
	if got := torznabText(empty); got != "" {
		t.Errorf("empty query = %q, want empty", got)
	}
}
