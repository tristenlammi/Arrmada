// Package indexer is Arrmada's search backbone (the Prowlarr-class layer). It
// supports the standard protocols — Torznab (torrent) and Newznab (usenet) — and
// native private-tracker integrations (e.g. TorrentLeech), all behind one
// Searcher interface so every media module searches through one aggregated API.
package indexer

import (
	"context"
	"time"
)

// Kind is the indexer implementation. torznab/newznab speak the standard
// protocols; other kinds (e.g. torrentleech) are native site integrations.
type Kind string

const (
	KindTorznab      Kind = "torznab"      // standard torrent protocol
	KindNewznab      Kind = "newznab"      // standard usenet protocol
	KindTorrentLeech Kind = "torrentleech" // native TorrentLeech integration
	KindX1337        Kind = "1337x"        // native 1337x (public) integration
	KindMAM          Kind = "myanonamouse" // native MyAnonaMouse integration (books)
)

// DefaultSeedHours is the seed goal given to a new indexer that specifies neither a
// ratio nor a time target. Without one, "seed enabled" means seed FOREVER — the torrent
// is never removed and its data holds the downloads dir permanently, which is the
// biggest single way to fill a cache drive.
//
// Deliberately time-based rather than ratio-based: a ratio goal can be met within
// minutes on a well-seeded release and remove the torrent early, breaching a private
// tracker's minimum-seed-time rule. A time goal never removes early.
const DefaultSeedHours = 336 // 14 days

// Transport is the download transport an indexer's releases use.
type Transport string

const (
	TransportTorrent Transport = "torrent"
	TransportUsenet  Transport = "usenet"
)

// Indexer is a configured search source.
type Indexer struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Kind Kind   `json:"kind"`

	// Protocol endpoints (torznab/newznab).
	URL    string `json:"url,omitempty"`
	APIKey string `json:"-"` // secret

	// Credentials for native login-based trackers (e.g. TorrentLeech).
	Username string `json:"username,omitempty"`
	Password string `json:"-"` // secret

	// Categories is one list of categories for every kind of search: a Torznab/Newznab
	// indexer's older setting (kinds on Automatic still use it, see searchCategories), and
	// the native trackers' own category numbers.
	Categories []int `json:"categories,omitempty"`
	// SearchCategories is a Torznab/Newznab indexer's choice per kind of search (movie,
	// series, music, book): no entry is Automatic, an empty list every category, a list
	// exactly those. See categories.go.
	SearchCategories map[string][]int `json:"search_categories,omitempty"`
	// MediaTypes scopes which searches use this indexer (movie | series | book | music).
	// Empty = used for everything (backward compatible).
	MediaTypes  []string `json:"media_types,omitempty"`
	Priority    int      `json:"priority"`     // 1 (highest) .. 50 (lowest)
	MinSeeders  int      `json:"min_seeders"`  // drop torrent results below this (0 = off)
	SeedEnabled bool     `json:"seed_enabled"` // false = delete once imported (no seeding)
	SeedRatio   float64  `json:"seed_ratio"`   // remove after this ratio (0 = no target)
	SeedHours   int      `json:"seed_hours"`   // remove after this many hours (0 = no limit)
	// SeedUseGlobal seeds to the global seed goal (Settings → Downloads) instead of
	// SeedRatio/SeedHours. Its own state, never read from 0/0: an indexer at 0/0 is one
	// its owner set to seed forever (migration 0349).
	SeedUseGlobal bool `json:"seed_use_global"`
	Enabled       bool `json:"enabled"`

	// ProwlarrID is the Prowlarr indexer this row mirrors (0 = not synced from Prowlarr).
	// A sync owns such a row's name, address and key; everything else stays the owner's.
	ProwlarrID int `json:"prowlarr_id,omitempty"`
	// DisabledBy says who switched the row off: DisabledByUser or DisabledByProwlarr. A
	// sync only turns back on what a sync turned off.
	DisabledBy string `json:"disabled_by,omitempty"`
	// ManagedNote is the line a sync leaves on the row, e.g. "Removed from Prowlarr".
	ManagedNote string `json:"managed_note,omitempty"`

	// CapsJSON is the indexer's last capabilities answer (Caps as JSON), read by a passing
	// Test, a Prowlarr sync or the weekly refresh; "" = never read. CapsAt is when.
	CapsJSON string    `json:"-"`
	CapsAt   time.Time `json:"-"`
}

// Who switched an indexer off (Indexer.DisabledBy).
const (
	DisabledByUser     = "user"
	DisabledByProwlarr = "prowlarr"
)

// Media types an indexer can be scoped to.
const (
	MediaMovie  = "movie"
	MediaSeries = "series"
	MediaBook   = "book"
	MediaMusic  = "music"
)

// Serves reports whether this indexer should be queried for the given media type. An indexer with
// no media types set serves everything; an empty query type also matches (e.g. a manual test search).
func (i Indexer) Serves(mediaType string) bool {
	if mediaType == "" || len(i.MediaTypes) == 0 {
		return true
	}
	for _, t := range i.MediaTypes {
		if t == mediaType {
			return true
		}
	}
	return false
}

// Transport reports whether this indexer yields torrents or usenet.
func (i Indexer) Transport() Transport {
	if i.Kind == KindNewznab {
		return TransportUsenet
	}
	return TransportTorrent
}

// SearchQuery is a normalized search request across indexers.
type SearchQuery struct {
	Text       string
	Categories []int
	MediaType  string // movie | series | book | music — restricts to indexers that serve it
	Limit      int
	// Offset is the Torznab pagination cursor. Indexers commonly cap a response at their
	// own page size regardless of Limit, so results beyond the first page are only
	// reachable by asking for them.
	Offset int

	// Season and Episode narrow a TV search. Torznab's tvsearch takes these directly,
	// which is how season packs are found: a generic query returns one capped page of
	// whatever the indexer felt like, while season=7 asks for that season specifically.
	// Zero means unset.
	Season  int
	Episode int

	// BookEdition narrows a book search to "ebook" or "audiobook". Empty means either.
	//
	// It exists because the two kinds of book tracker want opposite things. A general
	// tracker has no notion of an edition, so the only way to bias toward audio is to put
	// the word "audiobook" in the query and hope it appears in the release name. A book
	// tracker like MyAnonaMouse categorises the edition properly — and matches ALL query
	// words, so that same appended word matches nothing and returns an empty result set.
	// Each searcher now applies the edition the way its own API expects.
	BookEdition string

	// IMDBID ("tt0111161"), TMDBID and TVDBID name the title being searched for. A
	// Torznab indexer whose stored caps list the matching parameter for this kind of
	// search is asked by id instead of by text (see idParam), which finds the film or
	// show whatever its releases are called; any other indexer, and one whose id search
	// comes back empty, gets the text query as before. Zero values mean unknown.
	IMDBID string
	TMDBID int
	TVDBID int

	// Author and BookTitle (a book), Artist and Album (an album) are the same search in
	// parts. An indexer whose caps say its book-search (music-search) takes them is asked
	// t=book&author=…&title=… (t=music&artist=…&album=…) instead of a bare q; any other
	// gets Text as before. Empty means not known.
	Author    string
	BookTitle string
	Artist    string
	Album     string

	// TorrentOnly asks torrent indexers only (Usenet ones are skipped, their API quota
	// untouched): TorBox's search for other cached releases, which can only use torrents.
	// False is every indexer, as always.
	TorrentOnly bool

	// defaultCats lets an indexer with stored caps and no categories of its own be asked
	// for this media type's usual categories (defaultCategories). Service.Search sets it
	// from the indexer_default_categories setting; it's unexported so nothing else can.
	defaultCats bool
}

// withoutIDs is the same query as plain text: what an indexer is asked when its id
// search found nothing.
func (q SearchQuery) withoutIDs() SearchQuery {
	q.IMDBID, q.TMDBID, q.TVDBID = "", 0, 0
	return q
}

// Recenter is an optional capability: fetch the newest releases (an RSS-style
// feed) with no search term. RSS sync polls this to catch new uploads promptly
// and gently, instead of firing a title search per wanted movie.
type Recenter interface {
	Recent(ctx context.Context, idx Indexer, limit int) ([]Release, error)
}
