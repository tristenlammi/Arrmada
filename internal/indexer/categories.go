package indexer

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"
)

// Search categories (issue #139): which of a Torznab/Newznab indexer's categories a search
// asks for.
//
// For each kind of search (movie, series, music, book) an indexer is on one of three
// choices, stored per kind in Indexer.SearchCategories:
//
//   - Automatic (no entry, the default): the kind's standard Newznab category, every
//     subcategory of it the indexer lists, and the indexer's own categories (100000 and up)
//     that sit under one of those or whose name says they hold that kind ("Movies-DE",
//     "Filme", "TV/Serien"). Only categories the indexer's caps list are asked for, only
//     while the global "Search the usual categories" setting is on, and only once its caps
//     have been read: without them, or with the setting off, no cat is sent at all — what
//     searches have always done.
//   - Every category (an empty list): no cat, whatever the setting says.
//   - Chosen categories (a list): exactly those.
//
// The older Indexer.Categories (one list for every kind of search) still works: a kind on
// Automatic uses it when it's set. Migration 0363 turned every Torznab/Newznab row's list
// into the same choice for each kind, so it only comes back through the API.

// kindWords are the words that put one of an indexer's own categories with a kind of
// search, matched case-insensitively anywhere in its name ("Filme/HD-DE" holds "film").
// avoid words keep a name out of that kind even when one of its words matches: an
// audiobook category isn't music, a music-video one isn't albums.
//
// Kept in one place so the matching can be read, and tested, at a glance.
var kindWords = map[string]struct{ match, avoid []string }{
	MediaMovie:  {match: []string{"movie", "film", "kino", "cinema"}},
	MediaSeries: {match: []string{"tv", "series", "serie", "show", "episode", "anime"}, avoid: []string{"movie", "film"}},
	MediaMusic:  {match: []string{"audio", "music", "musik", "flac", "mp3", "lossless"}, avoid: []string{"book", "buch", "bücher", "hörb", "hoerb", "video", "clip"}},
	// "hörb"/"hoerb" catch Hörbuch and Hörbücher (German audiobooks) alike.
	editionEbook: {match: []string{"book", "buch", "bücher", "epub", "novel"},
		avoid: append([]string{"audio", "hörb", "hoerb", "audible"}, notEbookWords...)},
	editionAudiobook: {match: []string{"audiobook", "audio book", "audio-book", "hörb", "hoerb", "audible"}},
}

// notEbookWords keep magazines and comics out of an ebook search's Automatic categories,
// even when they're listed under Books: a book request wants the book, and a magazine or
// comic release named like it is a wrong grab. They can still be chosen by hand.
var notEbookWords = []string{"comic", "magazin", "mags", "manga", "graphic novel"}

// Standard book categories Automatic leaves out of an ebook search (Books/Mags,
// Books/Comics), for the same reason.
const (
	catBookMags   = 7010
	catBookComics = 7030
)

// adultWords keep a category out of every kind: adult releases are never searched for
// (and dropped if they turn up anyway, see filterAdult).
var adultWords = []string{"xxx", "porn", "adult", "erotic"}

// The two halves of a book search, as the kinds categories are sorted into.
const (
	editionEbook     = "ebook"
	editionAudiobook = "audiobook"
)

// nameKinds is which kinds a category's name says it holds (several for "TV/Movies").
func nameKinds(name string) []string {
	n := strings.ToLower(name)
	if n == "" {
		return nil
	}
	for _, w := range adultWords {
		if strings.Contains(n, w) {
			return nil
		}
	}
	var out []string
	for _, kind := range []string{MediaMovie, MediaSeries, MediaMusic, editionEbook, editionAudiobook} {
		words := kindWords[kind]
		hit := false
		for _, w := range words.match {
			if strings.Contains(n, w) {
				hit = true
				break
			}
		}
		for _, w := range words.avoid {
			if hit && strings.Contains(n, w) {
				hit = false
			}
		}
		if hit {
			out = append(out, kind)
		}
	}
	return out
}

// standardKind is the kind a standard Newznab category holds ("" for one Arrmada never
// searches: console, PC, XXX, other).
func standardKind(id int) string {
	switch {
	case id == catAudiobook:
		return editionAudiobook
	case id >= 2000 && id < 3000:
		return MediaMovie
	case id >= 3000 && id < 4000:
		return MediaMusic
	case id >= 5000 && id < 6000:
		return MediaSeries
	case id == catBookMags || id == catBookComics:
		return ""
	case id >= 7000 && id < 8000:
		return editionEbook
	}
	return ""
}

// notEbookName reports a category named like magazines or comics (notEbookWords).
func notEbookName(name string) bool {
	n := strings.ToLower(name)
	for _, w := range notEbookWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// customCategory: an indexer's own category, outside the standard Newznab numbers.
func customCategory(id int) bool { return id >= 100000 }

// categoryTree is the caps' categories with names and parents. Caps stored before the tree
// was read have only ids: each becomes a category with no name, under its standard parent.
func categoryTree(c Caps) []CapsCategory {
	if len(c.CategoryTree) > 0 {
		return c.CategoryTree
	}
	out := make([]CapsCategory, 0, len(c.Categories))
	for _, id := range c.Categories {
		cc := CapsCategory{ID: id}
		if !customCategory(id) && id%1000 != 0 {
			cc.Parent = id / 1000 * 1000
		}
		out = append(out, cc)
	}
	return out
}

// categoryKinds sorts every category in the tree into the kinds it holds. A standard one
// goes by its number; one of the indexer's own goes with the category it's listed under
// when that holds anything, otherwise by its name.
func categoryKinds(tree []CapsCategory) map[int][]string {
	byID := make(map[int]CapsCategory, len(tree))
	for _, c := range tree {
		byID[c.ID] = c
	}
	out := make(map[int][]string, len(tree))
	var kinds func(c CapsCategory, depth int) []string
	kinds = func(c CapsCategory, depth int) []string {
		if !customCategory(c.ID) {
			if k := standardKind(c.ID); k != "" {
				// A standard category never borrows a name's kind: 2000 is movies, whatever
				// the indexer called it.
				return []string{k}
			}
			return nil
		}
		if c.Parent != 0 && depth < 8 {
			p, ok := byID[c.Parent]
			if !ok {
				p = CapsCategory{ID: c.Parent}
			}
			if k := kinds(p, depth+1); len(k) > 0 {
				if slices.Contains(k, editionEbook) && notEbookName(c.Name) {
					return slices.DeleteFunc(slices.Clone(k), func(s string) bool { return s == editionEbook })
				}
				return k
			}
		}
		return nameKinds(c.Name)
	}
	for _, c := range tree {
		if k := kinds(c, 0); len(k) > 0 {
			out[c.ID] = k
		}
	}
	return out
}

// wantedKinds is which kinds a search of this media type (and book edition) asks for.
func wantedKinds(mediaType, edition string) []string {
	switch mediaType {
	case MediaMovie, MediaSeries, MediaMusic:
		return []string{mediaType}
	case MediaBook:
		switch edition {
		case editionEbook:
			return []string{editionEbook}
		case editionAudiobook:
			return []string{editionAudiobook}
		}
		return []string{editionEbook, editionAudiobook}
	}
	return nil
}

// AutoCategories is what Automatic asks this indexer for in a search of mediaType (a book
// search's edition narrows it: "ebook", "audiobook" or "" for both), from its caps. Every
// id is one the indexer lists, ascending; none in common is nil.
func AutoCategories(c Caps, mediaType, edition string) []int {
	want := wantedKinds(mediaType, edition)
	if len(want) == 0 {
		return nil
	}
	tree := categoryTree(c)
	kinds := categoryKinds(tree)
	var out []int
	for _, cat := range tree {
		for _, k := range kinds[cat.ID] {
			if slices.Contains(want, k) {
				out = append(out, cat.ID)
				break
			}
		}
	}
	sort.Ints(out)
	return slices.Compact(out)
}

// CategorySource says where a search's categories came from, for the log line.
type CategorySource string

const (
	CatsQuery     CategorySource = "query"     // the search named its own
	CatsChosen    CategorySource = "chosen"    // the indexer's choice for this kind
	CatsEvery     CategorySource = "every"     // the indexer asks every category for this kind
	CatsLegacy    CategorySource = "legacy"    // the indexer's one list for every kind
	CatsAutomatic CategorySource = "automatic" // read from its caps
	CatsNone      CategorySource = "none"      // no cat: no caps, nothing in common, or the setting off
)

// searchCategories is the cat a search sends this Torznab/Newznab indexer, and why:
//
//  1. the query's own categories;
//  2. the indexer's choice for this kind of search: an empty list asks every category,
//     a list asks those (less any its caps no longer list; if that leaves none, it's
//     Automatic again);
//  3. its one list for every kind (Categories), when it has one;
//  4. Automatic, while the global setting is on and its caps have been read;
//  5. nothing: every category, as searches always did.
func searchCategories(idx Indexer, q SearchQuery) ([]int, CategorySource) {
	if len(q.Categories) > 0 {
		return q.Categories, CatsQuery
	}
	if chosen, ok := idx.SearchCategories[q.MediaType]; ok && q.MediaType != "" {
		if len(chosen) == 0 {
			return nil, CatsEvery
		}
		if kept := stillOffered(idx, chosen); len(kept) > 0 {
			return kept, CatsChosen
		}
	}
	if len(idx.Categories) > 0 {
		return idx.Categories, CatsLegacy
	}
	if cats := defaultCategories(idx, q); len(cats) > 0 {
		return cats, CatsAutomatic
	}
	return nil, CatsNone
}

// stillOffered drops chosen categories the indexer's stored caps no longer list (a tracker
// that renumbered, a category Prowlarr dropped): asking for one would match nothing, and
// some indexers refuse the whole search. Without caps the choice is sent as it is.
func stillOffered(idx Indexer, chosen []int) []int {
	caps, ok := idx.StoredCaps()
	if !ok || len(caps.Categories) == 0 {
		return chosen
	}
	var out []int
	for _, c := range chosen {
		if slices.Contains(caps.Categories, c) {
			out = append(out, c)
		}
	}
	return out
}

// NormalizeSearchCategories cleans a choice sent by the page: only the four kinds, each
// list positive ids, ascending, once each. An empty list stays empty (every category); a
// kind left out (or null) is Automatic.
func NormalizeSearchCategories(in map[string][]int) map[string][]int {
	if len(in) == 0 {
		return nil
	}
	out := map[string][]int{}
	for _, kind := range []string{MediaMovie, MediaSeries, MediaMusic, MediaBook} {
		cats, ok := in[kind]
		if !ok || cats == nil {
			continue // left out, or null: Automatic
		}
		clean := make([]int, 0, len(cats))
		for _, c := range cats {
			if c > 0 {
				clean = append(clean, c)
			}
		}
		sort.Ints(clean)
		out[kind] = slices.Compact(clean)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// standardNames are the Newznab standard category names, for a category whose caps were
// read before names were (or an indexer that sends none).
var standardNames = map[int]string{
	1000: "Console", 2000: "Movies", 2010: "Movies/Foreign", 2020: "Movies/Other", 2030: "Movies/SD",
	2040: "Movies/HD", 2045: "Movies/UHD", 2050: "Movies/BluRay", 2060: "Movies/3D", 2070: "Movies/DVD",
	2080: "Movies/WEB-DL", 2090: "Movies/x265",
	3000: "Audio", 3010: "Audio/MP3", 3020: "Audio/Video", 3030: "Audio/Audiobook", 3040: "Audio/Lossless",
	3050: "Audio/Other", 3060: "Audio/Foreign",
	4000: "PC", 5000: "TV", 5010: "TV/WEB-DL", 5020: "TV/Foreign", 5030: "TV/SD", 5040: "TV/HD",
	5045: "TV/UHD", 5050: "TV/Other", 5060: "TV/Sport", 5070: "TV/Anime", 5080: "TV/Documentary",
	5090: "TV/x265", 6000: "XXX",
	7000: "Books", 7010: "Books/Mags", 7020: "Books/EBook", 7030: "Books/Comics", 7040: "Books/Technical",
	7050: "Books/Other", 7060: "Books/Foreign", 8000: "Other",
}

// CategoryOption is one category the indexer offers, as the editor lists it.
type CategoryOption struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Parent int    `json:"parent,omitempty"`
	// Kinds are the kinds of search Automatic would ask it for (movie, series, music,
	// book); empty for one it never would.
	Kinds []string `json:"kinds,omitempty"`
}

// CategoryOptions lists every category in the caps for the editor, in the indexer's own
// order, each named (the standard name when the indexer sent none) and with the kinds of
// search Automatic puts it in.
func CategoryOptions(c Caps) []CategoryOption {
	tree := categoryTree(c)
	kinds := categoryKinds(tree)
	out := make([]CategoryOption, 0, len(tree))
	for _, cat := range tree {
		o := CategoryOption{ID: cat.ID, Name: cat.Name, Parent: cat.Parent}
		if o.Name == "" {
			o.Name = standardNames[cat.ID]
		}
		for _, k := range kinds[cat.ID] {
			if k == editionEbook || k == editionAudiobook {
				k = MediaBook
			}
			if !slices.Contains(o.Kinds, k) {
				o.Kinds = append(o.Kinds, k)
			}
		}
		out = append(out, o)
	}
	return out
}

// CategoryChoices is what the indexer editor shows about an indexer's search categories.
type CategoryChoices struct {
	// Supported: a Torznab/Newznab indexer. The native trackers have their own categories.
	Supported bool `json:"supported"`
	// Read: its capabilities have been read (a Test, a Prowlarr sync or the daily
	// refresh); ReadAt is when. NamesRead: with category names, which Automatic needs to
	// place the indexer's own categories.
	Read      bool       `json:"read"`
	NamesRead bool       `json:"names_read"`
	ReadAt    *time.Time `json:"read_at,omitempty"`
	// Categories is every category it offers, in its own order.
	Categories []CategoryOption `json:"categories"`
	// Automatic is, per kind of search, what Automatic asks for while the global setting
	// is on (a book search: ebook and audiobook together).
	Automatic map[string][]int `json:"automatic"`
	// DefaultCategoriesOn is the global "Search the usual categories" setting. Off,
	// Automatic sends no cat: every category.
	DefaultCategoriesOn bool `json:"default_categories_on"`
	// Legacy is the older one list for every kind, still used by kinds on Automatic.
	Legacy []int `json:"legacy,omitempty"`
}

// CategoryChoices reads what the editor shows for indexer id.
func (s *Service) CategoryChoices(ctx context.Context, id int64) (CategoryChoices, error) {
	idx, err := s.repo.Get(ctx, id)
	if err != nil {
		return CategoryChoices{}, err
	}
	out := CategoryChoices{
		Supported:           idx.Kind == KindTorznab || idx.Kind == KindNewznab,
		Categories:          []CategoryOption{},
		Automatic:           map[string][]int{},
		DefaultCategoriesOn: s.defaultCats == nil || s.defaultCats(ctx),
	}
	if !out.Supported {
		return out, nil
	}
	out.Legacy = idx.Categories
	caps, ok := idx.StoredCaps()
	if !ok {
		return out, nil
	}
	out.Read = true
	out.NamesRead = caps.TreeRead()
	if !idx.CapsAt.IsZero() {
		at := idx.CapsAt
		out.ReadAt = &at
	}
	out.Categories = CategoryOptions(caps)
	for _, kind := range []string{MediaMovie, MediaSeries, MediaMusic, MediaBook} {
		out.Automatic[kind] = orEmpty(AutoCategories(caps, kind, ""))
	}
	return out, nil
}

func orEmpty(xs []int) []int {
	if xs == nil {
		return []int{}
	}
	return xs
}
