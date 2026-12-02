package automation

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/series"
)

// The search for other releases, per season: a .torrent fetch budget of its own for each
// season a show's check searches, fetches that stop at the search's time limit, and the
// counts the panel shows.

// twoSeasonShow gives Lights a second season and a local 720p file for S01E01 and S02E01,
// and offers four 1080p season packs for each season, as .torrent links (a hash needs a
// fetch); every pack is cached, with its episode's file listed. It answers the show's id.
func twoSeasonShow(t *testing.T, r *offloadRig) int64 {
	t.Helper()
	s := r.addShow(t)
	repo := series.NewRepo(r.c.db)
	s2 := series.Season{SeasonNumber: 2, Monitored: true, Episodes: []series.Episode{{SeasonNumber: 2, EpisodeNumber: 1, AirDate: "2020-01-07", Monitored: true}}}
	if err := repo.InsertSeasons(r.ctx, s.ID, []series.Season{s2}); err != nil {
		t.Fatal(err)
	}
	for sn := 1; sn <= 2; sn++ {
		p := filepath.Join(r.tv, "Lights (2019)", fmt.Sprintf("Season %02d", sn), fmt.Sprintf("Lights.S%02dE01.720p.HDTV.x264-OLD.mkv", sn))
		c := bigMedia(sn, 50)
		c.put(t, p)
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = ? AND episode_number = 1`, p, c.size, s.ID, sn); err != nil {
			t.Fatal(err)
		}
		packs := map[string]float64{}
		for _, g := range []string{"AAA", "BBB", "CCC", "DDD"} {
			title := fmt.Sprintf("Lights.S%02d.1080p.WEB-DL.x264-%s", sn, g)
			packs[title] = 6
			r.tb.cache(title, debrid.CachedFile{Name: fmt.Sprintf("%s/Lights.S%02dE01.1080p.WEB-DL.x264-%s.mkv", title, sn, g), Size: 2 << 30})
		}
		r.ix.offerForSeason(sn, packs)
	}
	r.ix.mu.Lock()
	r.ix.torrentLinks = true
	r.ix.mu.Unlock()
	return s.ID
}

// fetchCounter answers a fetch of a fakeTorznab .torrent link with its magnet, and counts.
type fetchCounter struct {
	mu    sync.Mutex
	n     int
	block bool // wait for the fetch's context to end instead
}

func (f *fetchCounter) fetch(ctx context.Context, _, link string) (indexer.FetchResult, error) {
	f.mu.Lock()
	f.n++
	block := f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return indexer.FetchResult{}, ctx.Err()
	}
	title, err := url.QueryUnescape(strings.TrimPrefix(link, TorrentLinkPrefix))
	if err != nil {
		return indexer.FetchResult{}, err
	}
	return indexer.FetchResult{URL: magnetFor(title)}, nil
}

func (f *fetchCounter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// A show's check fetches up to three .torrent files for each season it searches (not three
// for the whole show), and its answer says what the search found.
func TestEquivalentFetchBudgetPerSeason(t *testing.T) {
	r := newEquivRig(t)
	id := twoSeasonShow(t, r)
	fc := &fetchCounter{}
	r.c.fetchRelease = fc.fetch
	files, err := r.d.CheckSeries(r.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if fc.count() != 2*debridFetches {
		t.Fatalf("%d .torrent fetches, want %d (%d a season)", fc.count(), 2*debridFetches, debridFetches)
	}
	for _, f := range files.Files {
		if f.State != debrid.CacheEquivalent {
			t.Errorf("S%02dE%02d reads %q: each season's packs were hashed with its own budget", f.Season, f.Episode, f.State)
		}
	}
	sum := files.EquivSearch
	if sum == nil {
		t.Fatal("no summary of the search")
	}
	want := debrid.EquivSearchSummary{
		EquivalentStats: debrid.EquivalentStats{Releases: 8, Eligible: 8, Cached: 2 * debridFetches, Matched: 2},
		SeasonsSearched: 2, SeasonsTotal: 2,
	}
	if *sum != want {
		t.Errorf("summary %+v, want %+v", *sum, want)
	}
}

// The fetches stop at the search's time limit, like the season searches: a check whose
// fetches hang still answers well inside its request, with what it could hash.
func TestEquivalentFetchesStopAtTheTimeLimit(t *testing.T) {
	r := newEquivRig(t)
	id := twoSeasonShow(t, r)
	fc := &fetchCounter{block: true}
	r.c.fetchRelease = fc.fetch
	// Two seconds for searching and fetching, then the reserve for answering.
	ctx, cancel := context.WithTimeout(r.ctx, equivAnswerReserve+2*time.Second)
	defer cancel()
	start := time.Now()
	res, err := r.c.DebridEquivalents(ctx, debrid.EquivalentQuery{Media: debrid.MediaSeries, ID: id, Season: -1})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 6*time.Second {
		t.Fatalf("took %s: the fetches ran past the search's time limit", took)
	}
	if len(res.Rows) != 0 || fc.count() == 0 {
		t.Errorf("rows %v, %d fetches", res.Rows, fc.count())
	}
}
