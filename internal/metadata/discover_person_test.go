package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A person's credits keep the always-on filter: adult rows and adult titles are dropped,
// a title they both acted in and directed is one card, directing counts and producing
// doesn't, a talk-show guest spot is dropped, and the most popular comes first. A
// posterless credit and a barely-voted one are still their work (#142).
func TestPersonMapsCreditsThroughToItem(t *testing.T) {
	tm, _ := fakeTMDB(t, `{"id":5,"name":"Ada Mariner","profile_path":"/ada.jpg","known_for_department":"Acting",
		"combined_credits":{
			"cast":[
				{"id":1,"media_type":"movie","title":"Harbour Lights","poster_path":"/a.jpg","vote_count":500,"popularity":20},
				{"id":2,"media_type":"movie","title":"Quiet Evening","poster_path":"/b.jpg","vote_count":500,"adult":true},
				{"id":3,"media_type":"movie","title":"Brazzers Night Shift","poster_path":"/c.jpg","vote_count":500},
				{"id":4,"media_type":"movie","title":"No Poster","vote_count":500},
				{"id":6,"media_type":"tv","name":"Saltwind","poster_path":"/s.jpg","vote_count":90,"popularity":55},
				{"id":7,"media_type":"tv","name":"Late Talk","poster_path":"/t.jpg","vote_count":900,"genre_ids":[10767]},
				{"id":8,"media_type":"movie","title":"Barely Seen","poster_path":"/x.jpg","vote_count":2}
			],
			"crew":[
				{"id":1,"media_type":"movie","title":"Harbour Lights","poster_path":"/a.jpg","vote_count":500,"popularity":20,"job":"Director"},
				{"id":9,"media_type":"movie","title":"Her Own Film","poster_path":"/h.jpg","vote_count":40,"popularity":5,"job":"Director"},
				{"id":10,"media_type":"movie","title":"Money Picture","poster_path":"/m.jpg","vote_count":400,"job":"Producer"}
			]}}`)
	p, err := tm.Person(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, c := range p.Credits {
		got = append(got, c.TMDBID)
	}
	want := []int{6, 1, 9, 4, 8}
	if !slices.Equal(got, want) {
		t.Fatalf("credits = %v, want %v", got, want)
	}
	if c := p.Credits[3]; c.Title != "No Poster" || c.PosterURL != "" {
		t.Errorf("posterless credit = %+v, want no poster url", c)
	}
	if p.Name != "Ada Mariner" || p.ProfileURL == "" || p.KnownForDepartment != "Acting" {
		t.Errorf("person = %+v", p)
	}
}

// A person TMDB flags adult is not found, and so is one TMDB doesn't know.
func TestPersonAdultIsNotFound(t *testing.T) {
	tm, _ := fakeTMDB(t, `{"id":5,"name":"Someone","adult":true,"profile_path":"/p.jpg","combined_credits":{"cast":[]}}`)
	if _, err := tm.Person(context.Background(), 5); !errors.Is(err, ErrNotFound) {
		t.Errorf("adult person: err = %v, want ErrNotFound", err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	tm2 := NewTMDB("k")
	tm2.base = srv.URL
	if _, err := tm2.Person(context.Background(), 6); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown person: err = %v, want ErrNotFound", err)
	}
}

// Search's people: adult performers, people without a photo and near-unknowns are left
// out, and an adult title is never named among what someone is known for.
func TestSearchReturnsPeopleFiltered(t *testing.T) {
	tm, _ := fakeTMDB(t, `{"page":1,"total_pages":1,"results":[
		{"id":1,"media_type":"person","name":"Florence Pugh","profile_path":"/f.jpg","popularity":40,"known_for_department":"Acting",
			"known_for":[{"id":11,"media_type":"movie","title":"Midsommar","poster_path":"/m.jpg"},{"id":12,"media_type":"movie","title":"Vixen Nights","poster_path":"/v.jpg"},{"id":13,"media_type":"movie","title":"Quiet","poster_path":"/q.jpg","adult":true}]},
		{"id":2,"media_type":"person","name":"Adult Performer","profile_path":"/a.jpg","popularity":40,"adult":true},
		{"id":3,"media_type":"person","name":"No Photo","popularity":40},
		{"id":4,"media_type":"person","name":"Nobody Much","profile_path":"/n.jpg","popularity":0.2},
		{"id":20,"media_type":"movie","title":"Little Women","poster_path":"/l.jpg"}]}`)
	sr, err := tm.SearchPage(context.Background(), "florence", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(sr.People) != 1 || sr.People[0].ID != 1 || sr.People[0].ProfileURL == "" {
		t.Fatalf("people = %+v, want only Florence Pugh", sr.People)
	}
	if kf := sr.People[0].KnownFor; len(kf) != 1 || kf[0] != "Midsommar" {
		t.Errorf("known for = %v, want only Midsommar", kf)
	}
	if len(sr.Items) != 1 || sr.Items[0].TMDBID != 20 {
		t.Errorf("items = %+v", sr.Items)
	}
}

// Cast and crew carry their person ids, so a tile can open their page.
func TestCastIDsParsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/movie/603":
			_, _ = w.Write([]byte(`{"id":603,"title":"The Matrix","release_date":"1999-03-31",
				"credits":{"cast":[{"id":6384,"name":"Keanu Reeves","character":"Neo"}],
				"crew":[{"id":9339,"name":"Lana Wachowski","job":"Director"}]}}`))
		case "/tv/1399":
			_, _ = w.Write([]byte(`{"id":1399,"name":"Saltwind","created_by":[{"id":9813,"name":"D. B. Weiss"}],
				"credits":{"cast":[{"id":22970,"name":"Peter Dinklage"}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	tm := NewTMDB("k")
	tm.base = srv.URL
	m, err := tm.MediaDetails(context.Background(), "movie", 603)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Cast) != 1 || m.Cast[0].ID != 6384 || len(m.Crew) != 1 || m.Crew[0].ID != 9339 {
		t.Errorf("movie cast %+v crew %+v", m.Cast, m.Crew)
	}
	s, err := tm.MediaDetails(context.Background(), "series", 1399)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Cast) != 1 || s.Cast[0].ID != 22970 || len(s.Crew) != 1 || s.Crew[0].ID != 9813 || s.Crew[0].Job != "Creator" {
		t.Errorf("series cast %+v crew %+v", s.Cast, s.Crew)
	}
	// Stored cast JSON from before ids were kept still reads.
	d, err := parseTMDBMovie([]byte(`{"id":1,"title":"Old","credits":{"cast":[{"name":"No Id","character":"Someone"}]}}`))
	if err != nil || len(d.Cast) != 1 || d.Cast[0].ID != 0 || d.Cast[0].Name != "No Id" {
		t.Errorf("old cast = %+v, %v", d, err)
	}
}

// #142: a Swedish-language actor's filmography (shaped like Axel Åhman's) is mostly small
// regional films and series with a handful of TMDB votes. Every one of them is listed,
// movies and TV, cast and crew, even with no votes or no poster.
func TestPersonKeepsLowVoteCredits(t *testing.T) {
	tm, _ := fakeTMDB(t, `{"id":1868047,"name":"Axel Åhman","known_for_department":"Acting",
		"combined_credits":{
			"cast":[
				{"id":101,"media_type":"movie","title":"Gambämark","poster_path":"/g.jpg","release_date":"2023-03-03","vote_count":4,"popularity":3.1,"character":"Rolf"},
				{"id":102,"media_type":"movie","title":"Sommarbyn","poster_path":"/s.jpg","release_date":"2021-06-18","vote_count":1,"popularity":1.2,"character":"Jonte"},
				{"id":103,"media_type":"movie","title":"Kortfilm utan röster","release_date":"2019-01-01","vote_count":0,"popularity":0.6,"character":"Pojken"},
				{"id":201,"media_type":"tv","name":"Kustbandet","poster_path":"/k.jpg","first_air_date":"2020-09-01","vote_count":7,"popularity":4.4,"character":"Micke"},
				{"id":202,"media_type":"tv","name":"Österbotten Tonight","poster_path":"/o.jpg","vote_count":2,"popularity":2,"genre_ids":[10767],"character":"Self - Guest"},
				{"id":203,"media_type":"tv","name":"Morgonnytt","poster_path":"/m.jpg","vote_count":3,"popularity":1,"genre_ids":[10763],"character":"Himself"},
				{"id":204,"media_type":"tv","name":"Hans egen kväll","poster_path":"/h.jpg","vote_count":3,"popularity":1.5,"genre_ids":[10767],"character":"Self - Host"},
				{"id":205,"media_type":"tv","name":"Byns hjärta","poster_path":"/b.jpg","vote_count":2,"popularity":0.9,"genre_ids":[10766],"character":"Kalle"},
				{"id":104,"media_type":"movie","title":"","poster_path":"/u.jpg","vote_count":0}
			],
			"crew":[
				{"id":201,"media_type":"tv","name":"Kustbandet","poster_path":"/k.jpg","vote_count":7,"popularity":4.4,"job":"Creator"},
				{"id":301,"media_type":"tv","name":"Skrivet av Axel","poster_path":"/w.jpg","vote_count":1,"popularity":0.8,"job":"Writer"},
				{"id":302,"media_type":"movie","title":"Bara producerad","poster_path":"/p.jpg","vote_count":1,"popularity":9,"job":"Executive Producer"}
			]}}`)
	p, err := tm.Person(context.Background(), 1868047)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	var order []string
	for _, c := range p.Credits {
		got[c.Title] = true
		order = append(order, c.Title)
	}
	for _, title := range []string{"Gambämark", "Sommarbyn", "Kortfilm utan röster", "Kustbandet", "Hans egen kväll", "Byns hjärta", "Skrivet av Axel"} {
		if !got[title] {
			t.Errorf("%q missing from the filmography %v", title, order)
		}
	}
	for _, title := range []string{"Österbotten Tonight", "Morgonnytt", "Bara producerad", ""} {
		if got[title] {
			t.Errorf("%q should not be listed: %v", title, order)
		}
	}
	if len(p.Credits) != 7 {
		t.Errorf("credits = %v, want 7 (Kustbandet once though acted in and created)", order)
	}
	if len(order) < 2 || order[0] != "Kustbandet" || order[1] != "Gambämark" {
		t.Errorf("order = %v, want most popular first", order)
	}
}

// Guest spots on talk and news shows are appearances; hosting one, or a part in one, is work.
func TestIsSelfAppearance(t *testing.T) {
	for _, tc := range []struct {
		genres []int
		char   string
		want   bool
	}{
		{[]int{10767}, "Self", true},
		{[]int{10767}, "Self - Guest", true},
		{[]int{10763}, "Herself", true},
		{[]int{10767, 35}, "", true},
		{[]int{10767}, "Guest", true},
		{[]int{10767}, "Self - Host", false},
		{[]int{10763}, "Anchor", false},
		{[]int{10767}, "Mr. Puppet", false},
		{[]int{99}, "Self", false},    // a documentary is kept
		{[]int{10766}, "Self", false}, // soaps aren't talk or news
		{nil, "", false},
	} {
		if got := isSelfAppearance(tc.genres, tc.char); got != tc.want {
			t.Errorf("isSelfAppearance(%v, %q) = %v, want %v", tc.genres, tc.char, got, tc.want)
		}
	}
}

// A long filmography is not cut at 200: everything up to the pathological-size bound is
// listed, and only past it are the least popular left off.
func TestPersonLongFilmographyNotCut(t *testing.T) {
	build := func(n int) string {
		var b strings.Builder
		b.WriteString(`{"id":7,"name":"Busy Actor","combined_credits":{"cast":[`)
		for i := 1; i <= n; i++ {
			if i > 1 {
				b.WriteString(",")
			}
			b.WriteString(`{"id":` + strconv.Itoa(i) + `,"media_type":"movie","title":"Film ` + strconv.Itoa(i) +
				`","poster_path":"/p.jpg","vote_count":1,"popularity":` + strconv.Itoa(n-i+1) + `}`)
		}
		b.WriteString(`]}}`)
		return b.String()
	}
	p, err := parsePerson([]byte(build(450)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Credits) != 450 {
		t.Errorf("450 credits listed as %d", len(p.Credits))
	}
	p, err = parsePerson([]byte(build(personMaxCredits+5)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Credits) != personMaxCredits || p.Credits[len(p.Credits)-1].TMDBID != personMaxCredits {
		t.Errorf("past the bound: %d credits, last %d", len(p.Credits), p.Credits[len(p.Credits)-1].TMDBID)
	}
}

// The cache key moved to v2: a trimmed v1 answer left on disk is never served, and the
// fresh answer is stored under v2.
func TestPersonCacheKeyVersioned(t *testing.T) {
	tm, seen := fakeTMDB(t, `{"id":9,"name":"Fresh","combined_credits":{"cast":[
		{"id":1,"media_type":"movie","title":"Small Film","poster_path":"/a.jpg","vote_count":2}]}}`)
	c := testDiskCache(t)
	tm.SetDiskCache(c)
	c.put("tmdb:person:v1:9", []byte(`{"id":9,"name":"Stale","credits":[]}`), time.Hour)
	p, err := tm.Person(context.Background(), 9)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "Fresh" || len(p.Credits) != 1 || len(seen()) != 1 {
		t.Fatalf("person = %+v after %d fetches, want the fresh answer", p, len(seen()))
	}
	if personCacheKey != "tmdb:person:v2:" {
		t.Errorf("personCacheKey = %q", personCacheKey)
	}
	if _, _, ok := c.get(personCacheKey + "9"); !ok {
		t.Errorf("not cached under %q", personCacheKey)
	}
	if _, err := tm.Person(context.Background(), 9); err != nil || len(seen()) != 1 {
		t.Errorf("second read refetched (%d fetches), err %v", len(seen()), err)
	}
}
