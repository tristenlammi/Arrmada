package automation

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

// Episodes of another release are matched strictly: by the S01E02 each pack file's own name
// states, never by order, position or title, and never for anime, whose episodes are
// numbered absolutely and can be seconds apart in length.

// lightsSeason gives Lights three local episodes and caches a pack whose files are named
// names (S01E01-style), each a copy in Arrmada's mount under item 701.
func lightsSeason(t *testing.T, r *offloadRig, names ...string) (int64, map[int]big) {
	t.Helper()
	s := r.addShow(t)
	folder := filepath.Join(r.tv, "Lights (2019)", "Season 01")
	contents := map[int]big{}
	for e := 1; e <= 3; e++ {
		c := bigMedia(e, 50)
		contents[e] = c
		p := filepath.Join(folder, fmt.Sprintf("Lights.S01E%02d.720p.HDTV.x264-OLD.mkv", e))
		c.put(t, p)
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, p, c.size, s.ID, e); err != nil {
			t.Fatal(err)
		}
	}
	var files []debrid.CachedFile
	for i, n := range names {
		name := lightsPack + "/" + n
		cp := bigMedia(100+i, 50)
		files = append(files, debrid.CachedFile{Name: name, Size: cp.size})
		cp.put(t, filepath.Join(r.mnt.Arrmada, "701", filepath.FromSlash(name)))
	}
	r.ix.offerForSeason(1, map[string]float64{lightsPack: 6})
	r.tb.cache(lightsPack, files...)
	r.tb.ids = []string{"701"}
	return s.ID, contents
}

func (r *offloadRig) episodeStates(t *testing.T, id int64) []string {
	t.Helper()
	rows, err := r.c.db.Query(`SELECT cache_state FROM episodes WHERE series_id = ? AND has_file = 1 ORDER BY episode_number`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

// A pack numbered unlike the show (a file for an episode it doesn't have, or two files
// for one episode: another order) is never offered, for any of its episodes.
func TestPackNumberedUnlikeTheShowIsRefused(t *testing.T) {
	for name, files := range map[string][]string{
		"an episode the show doesn't have": {"Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E03.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E09.1080p.WEB-DL.x264-GRP.mkv"},
		"two files for one episode":        {"Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E02.Part.2.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E03.1080p.WEB-DL.x264-GRP.mkv"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEquivRig(t)
			id, _ := lightsSeason(t, r, files...)
			if _, err := r.d.CheckSeries(r.ctx, id); err != nil {
				t.Fatal(err)
			}
			for i, st := range r.episodeStates(t, id) {
				if st == debrid.CacheEquivalent {
					t.Errorf("E%02d reads equivalent from a pack numbered unlike the show", i+1)
				}
			}
		})
	}
	// A file whose name states no episode counts for none: the other episodes still match,
	// each by its own name.
	r := newEquivRig(t)
	id, _ := lightsSeason(t, r, "Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", "Lights.Episode.Two.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E03.1080p.WEB-DL.x264-GRP.mkv")
	if _, err := r.d.CheckSeries(r.ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := r.episodeStates(t, id); strings.Join(got, ",") != "equivalent,,equivalent" {
		t.Errorf("states %v, want E01 and E03 only", got)
	}
}

// Anime: nothing is searched or recorded, and a Delete (Locally) onto another release
// (from a record made before) is refused with the reason; the files stay.
func TestAnimeOnlySameFile(t *testing.T) {
	r := newEquivRig(t)
	id, contents := lightsSeason(t, r, "Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E03.1080p.WEB-DL.x264-GRP.mkv")
	if _, err := r.c.db.Exec(`UPDATE series SET series_type = 'anime' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	searches := r.ix.searchCount()
	if _, err := r.d.CheckSeries(r.ctx, id); err != nil {
		t.Fatal(err)
	}
	if r.ix.searchCount() != searches {
		t.Error("an anime show was searched for other releases")
	}
	for _, st := range r.episodeStates(t, id) {
		if st == debrid.CacheEquivalent {
			t.Fatal("an anime episode reads equivalent")
		}
	}
	// A record from before (the show was flagged anime since).
	var epID int64
	var path string
	var size int64
	_ = r.c.db.QueryRow(`SELECT id, file_path, size_bytes FROM episodes WHERE series_id = ? AND episode_number = 1`, id).Scan(&epID, &path, &size)
	if _, err := r.c.db.Exec(`UPDATE episodes SET cache_state = 'equivalent' WHERE id = ?`, epID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.db.Exec(`INSERT INTO debrid_equivalents (kind, row_id, info_hash, release_title, local_path, local_size) VALUES ('episode', ?, ?, ?, ?, ?)`,
		epID, hashFor(lightsPack), lightsPack, path, size); err != nil {
		t.Fatal(err)
	}
	sum, err := r.c.DeleteSeriesLocally(r.ctx, id, 1, 1)
	if err != nil || sum.Moved != 0 || len(sum.Results) != 1 || !strings.Contains(sum.Results[0].Reason, "anime") {
		t.Fatalf("summary %+v %v", sum, err)
	}
	if !contents[1].at(path) {
		t.Fatal("the anime episode's file changed")
	}
	if r.tb.count("add") != 0 {
		t.Error("TorBox got an add")
	}
}

// A show's Check TorBox answers in one request. Season searches slower than the time it
// has left are cut off early enough to answer: the check still answers with its files, says
// what wasn't searched, and doesn't record the cut-off season as failed or searched.
func TestSlowSeasonSearchStillAnswers(t *testing.T) {
	r := newEquivRig(t)
	id, _ := lightsSeason(t, r, "Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E03.1080p.WEB-DL.x264-GRP.mkv")
	r.ix.mu.Lock()
	r.ix.delay = 5 * time.Second
	r.ix.mu.Unlock()
	// One second for searching, then the reserve for answering.
	ctx, cancel := context.WithTimeout(r.ctx, equivAnswerReserve+time.Second)
	defer cancel()
	start := time.Now()
	files, err := r.d.CheckSeries(ctx, id)
	if err != nil {
		t.Fatalf("the check failed instead of answering: %v", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("took %s: the slow search wasn't cut off", took)
	}
	if len(files.Files) != 3 {
		t.Errorf("answered %d files, want 3", len(files.Files))
	}
	if !strings.Contains(files.EquivNote, "Searched 0 of 1 seasons") {
		t.Errorf("note %q, want it to say the season wasn't searched", files.EquivNote)
	}
	if got := r.episodeStates(t, id); strings.Join(got, ",") != ",," {
		t.Errorf("states %v: nothing was searched, so nothing should read equivalent", got)
	}

	// With time enough (a fresh rig: the pace allows one title check at a time), the same
	// check searches the season and finds the pack.
	r = newEquivRig(t)
	id, _ = lightsSeason(t, r, "Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E03.1080p.WEB-DL.x264-GRP.mkv")
	files, err = r.d.CheckSeries(r.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if files.EquivNote != "" {
		t.Errorf("note %q after a full search", files.EquivNote)
	}
	if got := r.episodeStates(t, id); strings.Join(got, ",") != "equivalent,equivalent,equivalent" {
		t.Errorf("states %v, want all three equivalent", got)
	}
}
