package automation

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/series"
)

// textFeed adds an indexer to h that answers every text search with titles.
func textFeed(t *testing.T, h *stallHarness, titles ...string) *idTorznab {
	t.Helper()
	feed := &idTorznab{textTitles: titles}
	srv := httptest.NewServer(feed)
	t.Cleanup(srv.Close)
	if _, err := h.c.indexers.Create(h.ctx, indexer.Indexer{Name: "Feed", Kind: indexer.KindTorznab, URL: srv.URL, Priority: 5, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return feed
}

func asked(f *idTorznab) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, q := range f.queries {
		out = append(out, q.Get("q"))
	}
	return out
}

func rowNames(rows []RankedRelease) string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Title)
	}
	return strings.Join(out, " ")
}

// #156: a release the search didn't recognise is listed apart with why, can be grabbed
// (it has a link), and is never recommended; a typed search asks for exactly those words.
func TestMovieSearchListsUnrecognisedReleases(t *testing.T) {
	h := newStallHarness(t)
	feed := textFeed(t, h, "Arrival.2016.1080p.BluRay.x264-GRP", "Ankunft.2016.German.1080p.BluRay.x264-GRP", "Arrival.1996.1080p.BluRay.x264-GRP")
	m, err := movies.NewRepo(h.c.db).Create(h.ctx, movies.Movie{TMDBID: 329865, Title: "Arrival", Year: 2016, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	list, err := h.c.RankReleases(h.ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowNames(list.Releases); got != "Arrival.2016.1080p.BluRay.x264-GRP" {
		t.Errorf("releases = %s", got)
	}
	if len(list.Others) != 2 {
		t.Fatalf("others = %+v, want the two unrecognised", list.Others)
	}
	for _, r := range list.Others {
		if r.Eligible || r.Recommended || r.DownloadURL == "" || !strings.HasPrefix(r.RejectReason, "Not recognised as Arrival") {
			t.Errorf("unrecognised row = %+v", r)
		}
	}
	before := len(asked(feed))
	if _, err := h.c.RankReleases(WithReleaseQuery(h.ctx, "  Ankunft   GRP "), m.ID); err != nil {
		t.Fatal(err)
	}
	if got := asked(feed)[before:]; len(got) != 1 || got[0] != "Ankunft GRP" {
		t.Errorf("a typed search asked %q, want just the words typed", got)
	}
}

func TestSeriesSearchListsOtherEpisodesAndNames(t *testing.T) {
	h, _, sr := translatedSearchHarness(t, nil)
	textFeed(t, h, "Money.Heist.S01E01.1080p.WEB.x264-GRP", "Money.Heist.S04E07.1080p.WEB.x264-GRP", "Something.Else.S01E01.1080p.WEB.x264-GRP")
	list, err := h.c.RankSeriesReleases(h.ctx, sr.ID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	why := map[string]string{}
	for _, r := range list.Others {
		why[r.Title] = r.RejectReason
	}
	if !strings.HasPrefix(why["Money.Heist.S04E07.1080p.WEB.x264-GRP"], "Not what you searched for") ||
		!strings.HasPrefix(why["Something.Else.S01E01.1080p.WEB.x264-GRP"], "Not recognised as Money Heist") {
		t.Errorf("others = %v", why)
	}
	if strings.Contains(rowNames(list.Releases), "S04E07") || why["Money.Heist.S01E01.1080p.WEB.x264-GRP"] != "" {
		t.Errorf("releases = %s, others = %v", rowNames(list.Releases), why)
	}
}

// #157: the search also asks by the title's German spelling.
func TestGermanSpellingIsSearched(t *testing.T) {
	qs := seriesScopeQueries(series.Series{Title: "Das Mädchen"}, 1, 2, 0, nil)
	if len(qs) != 2 || qs[0].Text != "Das Madchen" || qs[1].Text != "Das Maedchen" || qs[1].Season != 1 || qs[1].Episode != 2 {
		t.Errorf("queries = %+v", qs)
	}
	if n := len(seriesScopeQueries(series.Series{Title: "Pokémon"}, 1, 2, 0, nil)); n != 1 {
		t.Errorf("a title without umlauts asks %d queries, want 1", n)
	}
	m := movies.Movie{Title: "Das Mädchen", Year: 2020}
	if got := otherTitleQueries(m, movies.TitleKeys(m, nil)); len(got) != 1 || got[0] != "Das Maedchen 2020" {
		t.Errorf("movie queries = %q", got)
	}
}

// #156: a file whose name says nothing imports as the episode and quality chosen, and the
// source stays; a choice the show can't take changes nothing.
func TestManualImportAsChosenEpisode(t *testing.T) {
	h := newLifecycleHarness(t)
	const name = "Folge zwei"
	src := filepath.Join(h.download(t, name, name+".mkv"), name+".mkv")
	for _, bad := range []EpisodeChoice{{Season: 1}, {Season: 1, Episodes: []int{999}}, {Season: 1, Episodes: []int{2}, Quality: "../x"}, {Season: 1, Episodes: []int{2}, Quality: "nonsense"}} {
		if err := h.c.ManualImportSeriesAs(h.ctx, h.seriesID, src, bad); !errors.Is(err, ErrBadMapping) {
			t.Errorf("%+v: %v, want ErrBadMapping", bad, err)
		}
	}
	if cur := h.c.series.CurrentEpisodeFile(h.ctx, h.seriesID, 1, 2); cur.Path != "" {
		t.Fatalf("a refused choice placed %s", cur.Path)
	}
	if err := h.c.ManualImportSeriesAs(h.ctx, h.seriesID, src, EpisodeChoice{Season: 1, Episodes: []int{2}, Quality: "1080p WEB-DL"}); err != nil {
		t.Fatal(err)
	}
	cur := h.c.series.CurrentEpisodeFile(h.ctx, h.seriesID, 1, 2)
	if !strings.Contains(filepath.Base(cur.Path), "S01E02") {
		t.Errorf("placed at %q", cur.Path)
	}
	if p := parser.Parse(cur.SourceRelease); p.Resolution != parser.Res1080p || p.Source != parser.SourceWebDL {
		t.Errorf("recorded release %q doesn't say the chosen quality", cur.SourceRelease)
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("the source file is gone")
	}
}
