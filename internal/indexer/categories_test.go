package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Issue #139: every category an indexer offers for a kind of search is asked for —
// subcategories and the indexer's own (100000+) ones too — and each kind can be set by hand.

func customCaps(t *testing.T) Caps {
	t.Helper()
	c, err := parseCaps(readFixture(t, "caps_custom.xml"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The tree keeps every category's name and what it's listed under: a standard parent's
// subcategories, an own category nested under a standard one, and one nested under an own one.
func TestParseCapsCategoryTree(t *testing.T) {
	c := customCaps(t)
	byID := map[int]CapsCategory{}
	for _, cc := range c.CategoryTree {
		byID[cc.ID] = cc
	}
	for _, want := range []CapsCategory{
		{ID: 2000, Name: "Movies"},
		{ID: 2040, Name: "Movies/HD", Parent: 2000},
		{ID: 100010, Name: "HD-1080p Remux", Parent: 2000},
		{ID: 3030, Name: "Audio/Audiobook", Parent: 3000},
		{ID: 100001, Name: "Movies-DE"},
		{ID: 100004, Name: "Hörbücher"},
		{ID: 100020, Name: "Kino"},
		{ID: 100021, Name: "Remux", Parent: 100020},
	} {
		if got := byID[want.ID]; got != want {
			t.Errorf("category %d = %+v, want %+v", want.ID, got, want)
		}
	}
	if len(c.CategoryTree) != len(c.Categories) || !slices.IsSorted(c.Categories) {
		t.Errorf("tree %d entries, ids %v", len(c.CategoryTree), c.Categories)
	}
	if c.CategoryTree[0].ID != 2000 || c.CategoryTree[len(c.CategoryTree)-1].ID != 100021 {
		t.Errorf("tree isn't in the indexer's order: %+v", c.CategoryTree)
	}
	if !c.TreeRead() {
		t.Error("TreeRead = false for caps with a tree")
	}
	// Some indexers name a category in description= instead of name=.
	d, err := parseCaps([]byte(`<caps><categories><category id="100050" description="Serien"/></categories></caps>`))
	if err != nil || len(d.CategoryTree) != 1 || d.CategoryTree[0].Name != "Serien" {
		t.Errorf("description-named category = %+v, %v", d.CategoryTree, err)
	}
}

// The word lists, case-insensitive: what each name is sorted into.
func TestNameKinds(t *testing.T) {
	cases := map[string][]string{
		"Movies-DE":           {MediaMovie},
		"FILME/HD":            {MediaMovie},
		"Kinofilme":           {MediaMovie},
		"TV/Serien DE":        {MediaSeries},
		"Shows":               {MediaSeries},
		"Episodes 720p":       {MediaSeries},
		"Anime":               {MediaSeries},
		"Movies/TV-Rip":       {MediaMovie},
		"Music FLAC":          {MediaMusic},
		"MP3 Albums":          {MediaMusic},
		"Musik":               {MediaMusic},
		"Music Videos":        nil,
		"Audiobooks":          {editionAudiobook},
		"Audio Books":         {editionAudiobook},
		"Hörbücher":           {editionAudiobook},
		"Hoerbuch":            {editionAudiobook},
		"eBooks DE":           {editionEbook},
		"Bücher":              {editionEbook},
		"Comics":              nil, // magazines and comics stay out of ebook searches
		"Magazines":           nil,
		"XXX Movies":          nil,
		"Adult TV":            nil,
		"Games":               nil,
		"":                    nil,
		"Software/Apps":       nil,
		"Documentary Film TV": {MediaMovie},
	}
	for name, want := range cases {
		if got := nameKinds(name); !reflect.DeepEqual(got, want) {
			t.Errorf("nameKinds(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestAutoCategories(t *testing.T) {
	c := customCaps(t)
	cases := []struct {
		media, edition string
		want           []int
	}{
		{MediaMovie, "", []int{2000, 2040, 2045, 100001, 100002, 100010, 100020, 100021}},
		{MediaSeries, "", []int{5000, 5040, 5070, 100003}},
		{MediaMusic, "", []int{3000, 3040, 100005}},
		{MediaBook, "", []int{3030, 7000, 7020, 100004, 100008}},
		{MediaBook, "ebook", []int{7000, 7020, 100008}},
		{MediaBook, "audiobook", []int{3030, 100004}},
		{"", "", nil},
	}
	for _, tc := range cases {
		if got := AutoCategories(c, tc.media, tc.edition); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("AutoCategories(%s/%s) = %v, want %v", tc.media, tc.edition, got, tc.want)
		}
	}
	// Never XXX, never a category no kind holds.
	for _, m := range []string{MediaMovie, MediaSeries, MediaMusic, MediaBook} {
		got := AutoCategories(c, m, "")
		if slices.Contains(got, 6000) || slices.Contains(got, 100006) || slices.Contains(got, 100007) {
			t.Errorf("%s asks %v", m, got)
		}
	}
}

// Magazines and comics stay out of an ebook search's Automatic categories: the standard
// Books/Mags (7010) and Books/Comics (7030), and an indexer's own category named like them,
// even listed under Books. Other book categories, and a hand-picked choice, are unaffected.
func TestAutoCategoriesEbookLeavesOutMagsAndComics(t *testing.T) {
	c := Caps{CategoryTree: []CapsCategory{
		{ID: 7000, Name: "Books"},
		{ID: 7010, Name: "Books/Mags", Parent: 7000},
		{ID: 7020, Name: "Books/EBook", Parent: 7000},
		{ID: 7030, Name: "Books/Comics", Parent: 7000},
		{ID: 7040, Name: "Books/Technical", Parent: 7000},
		{ID: 100100, Name: "Comics DE", Parent: 7000},
		{ID: 100101, Name: "Zeitschriften/Magazine", Parent: 7000},
		{ID: 100102, Name: "eBooks DE", Parent: 7000},
		{ID: 100103, Name: "Manga"},
	}}
	if got, want := AutoCategories(c, MediaBook, "ebook"), []int{7000, 7020, 7040, 100102}; !reflect.DeepEqual(got, want) {
		t.Errorf("ebook = %v, want %v", got, want)
	}
	idx := Indexer{SearchCategories: map[string][]int{MediaBook: {7030}}, CapsJSON: capsJSON(t, Caps{Categories: []int{7000, 7010, 7020, 7030, 7040}, CategoryTree: c.CategoryTree})}
	if got, src := searchCategories(idx, SearchQuery{MediaType: MediaBook}); !reflect.DeepEqual(got, []int{7030}) || src != CatsChosen {
		t.Errorf("chosen by hand = %v %s, want [7030] chosen", got, src)
	}
}

// Caps stored before names were read have ids only: Automatic goes by the standard ranges
// (subcategories included), can't place an own category, and the caps count as stale.
func TestAutoCategoriesOldCaps(t *testing.T) {
	old := Caps{Categories: []int{2000, 2040, 3000, 3030, 5000, 5070, 100013}}
	if old.TreeRead() {
		t.Fatal("ids-only caps say the tree was read")
	}
	if got := AutoCategories(old, MediaMovie, ""); !reflect.DeepEqual(got, []int{2000, 2040}) {
		t.Errorf("movie = %v", got)
	}
	if got := AutoCategories(old, MediaSeries, ""); !reflect.DeepEqual(got, []int{5000, 5070}) {
		t.Errorf("series = %v", got)
	}
	if got := AutoCategories(old, MediaMusic, ""); !reflect.DeepEqual(got, []int{3000}) {
		t.Errorf("music = %v", got)
	}
	opts := CategoryOptions(old)
	if opts[1].Name != "Movies/HD" || opts[1].Parent != 2000 || opts[6].Name != "" {
		t.Errorf("options = %+v", opts)
	}

	cutoff := time.Now().Add(-capsRefreshAge)
	fresh := Indexer{Kind: KindNewznab, CapsJSON: capsJSON(t, old), CapsAt: time.Now()}
	if !capsStale(fresh, cutoff) {
		t.Error("ids-only caps on a usenet indexer aren't refreshed")
	}
	fresh.CapsJSON = capsJSON(t, customCaps(t))
	if capsStale(fresh, cutoff) {
		t.Error("fresh usenet caps with names are refreshed")
	}
	if capsStale(Indexer{Kind: KindTorrentLeech}, cutoff) {
		t.Error("a native tracker's caps are refreshed")
	}
	if !capsStale(Indexer{Kind: KindTorznab}, cutoff) {
		t.Error("never-read torznab caps aren't refreshed")
	}
}

// The choice per kind, in order: the query's, the indexer's choice (every category, or a
// list less what the caps dropped), the older one list, Automatic, nothing.
func TestSearchCategoriesChoice(t *testing.T) {
	caps := capsJSON(t, customCaps(t))
	on := func(q SearchQuery) SearchQuery { q.defaultCats = true; return q }
	movie := on(SearchQuery{Text: "x", MediaType: MediaMovie})
	cases := []struct {
		name     string
		idx      Indexer
		q        SearchQuery
		want     []int
		wantFrom CategorySource
	}{
		{"automatic", Indexer{CapsJSON: caps}, movie, []int{2000, 2040, 2045, 100001, 100002, 100010, 100020, 100021}, CatsAutomatic},
		{"automatic with the setting off", Indexer{CapsJSON: caps}, SearchQuery{Text: "x", MediaType: MediaMovie}, nil, CatsNone},
		{"automatic without caps", Indexer{}, movie, nil, CatsNone},
		{"chosen", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaMovie: {100001, 2000}}}, movie, []int{100001, 2000}, CatsChosen},
		{"chosen wins with the setting off", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaMovie: {100001}}}, SearchQuery{Text: "x", MediaType: MediaMovie}, []int{100001}, CatsChosen},
		{"chosen for another kind leaves this one automatic", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaSeries: {5000}}}, on(SearchQuery{MediaType: MediaMusic}), []int{3000, 3040, 100005}, CatsAutomatic},
		{"every category", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaMovie: {}}}, movie, nil, CatsEvery},
		{"chosen less what the caps dropped", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaMovie: {2000, 999999}}}, movie, []int{2000}, CatsChosen},
		{"chosen all dropped is automatic", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaMovie: {999999}}}, movie, []int{2000, 2040, 2045, 100001, 100002, 100010, 100020, 100021}, CatsAutomatic},
		{"chosen without caps is sent as it is", Indexer{SearchCategories: map[string][]int{MediaMovie: {999999}}}, movie, []int{999999}, CatsChosen},
		{"older list for every kind", Indexer{CapsJSON: caps, Categories: []int{2045}}, movie, []int{2045}, CatsLegacy},
		{"chosen beats the older list", Indexer{CapsJSON: caps, Categories: []int{2045}, SearchCategories: map[string][]int{MediaMovie: {2040}}}, movie, []int{2040}, CatsChosen},
		{"query wins", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaMovie: {2040}}}, on(SearchQuery{MediaType: MediaMovie, Categories: []int{2045}}), []int{2045}, CatsQuery},
		{"no media type: the older list only", Indexer{CapsJSON: caps, Categories: []int{2045}, SearchCategories: map[string][]int{MediaMovie: {2040}}}, on(SearchQuery{}), []int{2045}, CatsLegacy},
		{"no media type, no list: nothing", Indexer{CapsJSON: caps, SearchCategories: map[string][]int{MediaMovie: {2040}}}, on(SearchQuery{}), nil, CatsNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, from := searchCategories(c.idx, c.q)
			if !reflect.DeepEqual(got, c.want) || from != c.wantFrom {
				t.Errorf("= %v (%s), want %v (%s)", got, from, c.want, c.wantFrom)
			}
		})
	}
}

// The cat= each kind of search sends, from the URL itself.
func TestBuildURLCategoriesPerMediaType(t *testing.T) {
	idx := Indexer{URL: "http://prowlarr:9696/7/api", APIKey: "k", Kind: KindTorznab, CapsJSON: capsJSON(t, customCaps(t)),
		SearchCategories: map[string][]int{MediaMusic: {100005}, MediaBook: {}}}
	cases := []struct {
		q       SearchQuery
		t, cat  string
		textGot string
	}{
		{SearchQuery{Text: "Heat", MediaType: MediaMovie}, "movie", "2000,2040,2045,100001,100002,100010,100020,100021", "Heat"},
		{SearchQuery{Text: "Dark", MediaType: MediaSeries, Season: 1}, "tvsearch", "5000,5040,5070,100003", "Dark"},
		{SearchQuery{Text: "Radiohead", MediaType: MediaMusic}, "search", "100005", "Radiohead"},
		{SearchQuery{Text: "Dune", MediaType: MediaBook, BookEdition: "audiobook"}, "search", "", "Dune audiobook"},
	}
	for _, c := range cases {
		q := c.q
		q.defaultCats = true
		raw, err := buildURL(idx, "search", q)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(raw)
		got := u.Query()
		if got.Get("t") != c.t || got.Get("cat") != c.cat || got.Get("q") != c.textGot {
			t.Errorf("%s: t=%q cat=%q q=%q, want %q %q %q", q.MediaType, got.Get("t"), got.Get("cat"), got.Get("q"), c.t, c.cat, c.textGot)
		}
	}
	// Automatic audiobook categories already say it: the word isn't added.
	idx.SearchCategories = nil
	raw, _ := buildURL(idx, "search", SearchQuery{Text: "Dune", MediaType: MediaBook, BookEdition: "audiobook", defaultCats: true})
	if u, _ := url.Parse(raw); u.Query().Get("cat") != "3030,100004" || u.Query().Get("q") != "Dune" {
		t.Errorf("automatic audiobook url = %s", raw)
	}
	// A caps request never carries categories.
	raw, _ = buildURL(Indexer{URL: "http://p/api", Categories: []int{2000}}, "caps", SearchQuery{})
	if strings.Contains(raw, "cat=") {
		t.Errorf("caps url = %s", raw)
	}
}

func TestNormalizeSearchCategories(t *testing.T) {
	got := NormalizeSearchCategories(map[string][]int{
		MediaMovie:  {100001, 2000, 2000, -5, 0},
		MediaSeries: {},
		MediaMusic:  nil,
		"games":     {1000},
	})
	want := map[string][]int{MediaMovie: {2000, 100001}, MediaSeries: {}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("= %#v, want %#v", got, want)
	}
	if NormalizeSearchCategories(map[string][]int{"games": {1}}) != nil || NormalizeSearchCategories(nil) != nil {
		t.Error("nothing to keep isn't nil")
	}
	if enc := encodeSearchCats(want); enc != `{"movie":[2000,100001],"series":[]}` {
		t.Errorf("encoded %s", enc)
	}
	if got := decodeSearchCats(`{"movie":[2000],"series":[],"book":null}`); !reflect.DeepEqual(got, map[string][]int{MediaMovie: {2000}, MediaSeries: {}}) {
		t.Errorf("decoded %#v", got)
	}
	if decodeSearchCats("not json") != nil || decodeSearchCats("") != nil {
		t.Error("unreadable isn't Automatic")
	}
}

// The choice is stored and read back, an empty list (every category) included, and a
// Prowlarr sync's update of the row it mirrors leaves it alone.
func TestSearchCategoriesStoredAndKeptBySync(t *testing.T) {
	s, _, ix := healthService(t, "http://prowlarr:9696/3/api")
	ctx := context.Background()
	idx := ix[0]
	idx.SearchCategories = map[string][]int{MediaMovie: {2000, 100001}, MediaBook: {}}
	if err := s.Update(ctx, idx); err != nil {
		t.Fatal(err)
	}
	if err := updateManaged(ctx, s.repo.db, idx.ID, 3, "Renamed", "http://prowlarr:9696/3/api", "newkey"); err != nil {
		t.Fatal(err)
	}
	got, err := s.repo.Get(ctx, idx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string][]int{MediaMovie: {2000, 100001}, MediaBook: {}}; !reflect.DeepEqual(got.SearchCategories, want) {
		t.Errorf("stored %#v, want %#v", got.SearchCategories, want)
	}
}

// Caps that can't be read leave nothing stored, and the search sends no cat: today's URL.
// Once they're read, the same search asks Automatic's categories.
func TestCapsFailureFallsBackToNoCategories(t *testing.T) {
	var mu sync.Mutex
	var cats []string
	capsOK := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Query().Get("t") == "caps" {
			if !capsOK {
				fmt.Fprint(w, `<?xml version="1.0"?><error code="100" description="Incorrect user credentials"/>`)
				return
			}
			w.Write(readFixture(t, "caps_custom.xml"))
			return
		}
		cats = append(cats, r.URL.Query().Get("cat"))
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel></channel></rss>`)
	}))
	defer srv.Close()
	s, _, ix := healthService(t, srv.URL)
	ctx := context.Background()
	if err := s.RefreshCaps(ctx, []int64{ix[0].ID}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.repo.Get(ctx, ix[0].ID); got.CapsJSON != "" {
		t.Fatalf("failed caps stored: %s", got.CapsJSON)
	}
	if _, err := s.Search(ctx, dune); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	capsOK = true
	mu.Unlock()
	if err := s.RefreshCaps(ctx, []int64{ix[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Search(ctx, dune); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cats) != 2 || cats[0] != "" || cats[1] != "2000,2040,2045,100001,100002,100010,100020,100021" {
		t.Fatalf("cat per search = %q", cats)
	}
}

// What the editor reads: every category with names and kinds, Automatic per kind, and the
// global setting; nothing for a native tracker or before the caps are read.
func TestCategoryChoices(t *testing.T) {
	s, _, ix := healthService(t, "http://prowlarr:9696/3/api")
	ctx := context.Background()
	got, err := s.CategoryChoices(ctx, ix[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Supported || got.Read || len(got.Categories) != 0 || !got.DefaultCategoriesOn {
		t.Errorf("unread = %+v", got)
	}
	if err := s.repo.SetCaps(ctx, ix[0].ID, capsJSON(t, customCaps(t))); err != nil {
		t.Fatal(err)
	}
	s.SetDefaultCategories(func(context.Context) bool { return false })
	got, err = s.CategoryChoices(ctx, ix[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Read || !got.NamesRead || got.ReadAt == nil || got.DefaultCategoriesOn {
		t.Errorf("read = %+v", got)
	}
	if !reflect.DeepEqual(got.Automatic[MediaBook], []int{3030, 7000, 7020, 100004, 100008}) || len(got.Automatic[MediaMovie]) != 8 {
		t.Errorf("automatic = %v", got.Automatic)
	}
	var hoer, games CategoryOption
	for _, o := range got.Categories {
		switch o.ID {
		case 100004:
			hoer = o
		case 100007:
			games = o
		}
	}
	if hoer.Name != "Hörbücher" || !reflect.DeepEqual(hoer.Kinds, []string{MediaBook}) || games.Name != "Games" || len(games.Kinds) != 0 {
		t.Errorf("options: %+v %+v", hoer, games)
	}

	tl, err := s.Create(ctx, Indexer{Name: "TL", Kind: KindTorrentLeech, Username: "u", Password: "p", Categories: []int{14}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.CategoryChoices(ctx, tl.ID); got.Supported || got.Legacy != nil {
		t.Errorf("native tracker = %+v", got)
	}
	if _, err := s.CategoryChoices(ctx, 9999); err != ErrNotFound {
		t.Errorf("missing = %v", err)
	}
}
