package automation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/quality"
)

// TorBox copies of other releases (debrid_equiv.go) against the fake TorBox account, the
// fake indexer and the real movie, series, quality and import code, over temp folders and
// synthetic files. Most of a library imported by Radarr or Sonarr has no recorded torrent:
// these files have none either.

const (
	heatOld = "Heat.1995.1080p.BluRay.x264-OLD"
	heatAlt = "Heat.1995.1080p.BluRay.x264-NEW"
)

// wideProbe is fakeProbe with a 1080p picture and English audio.
func wideProbe(ctx context.Context, p string) (debrid.Layout, error) {
	l, err := fakeProbe(ctx, p)
	if err == nil {
		l.Width, l.Height, l.AudioLangs = 1920, 1080, []string{"eng"}
	}
	return l, err
}

// big is a synthetic video past the importer's 50 MB floor for a film or episode file: a
// random head ("VIDEO<n>" first, for fakeProbe) and zeros after it, written sparse.
type big struct {
	head []byte
	size int64
}

func bigMedia(n int, secs byte) big {
	return big{head: media(4096, secs), size: library.MinEpisodeVideoSize + 1<<20 + int64(n)}
}

func (b big) put(t *testing.T, p string) {
	t.Helper()
	put(t, p, b.head)
	if err := os.Truncate(p, b.size); err != nil {
		t.Fatal(err)
	}
}

// at reports whether the file at p (followed through a link) is b.
func (b big) at(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() != b.size {
		return false
	}
	head := make([]byte, len(b.head))
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return bytes.Equal(head, b.head)
}

// binHoldsBig is binHolds for a big file.
func (r *offloadRig) binHoldsBig(t *testing.T, b big) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(r.bin, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && b.at(p) {
			n++
		}
		return nil
	})
	return n
}

// equivRig is an offloadRig whose debrid service searches through the coordinator.
func newEquivRig(t *testing.T) *offloadRig {
	t.Helper()
	r := newOffloadRig(t)
	r.d.Probe = wideProbe
	r.d.SetEquivalentFinder(r.c.DebridEquivalents)
	return r
}

// arrHeat gives Heat a local file Radarr imported (no recorded torrent) under release
// localRel, and puts heatAlt on offer and cached on TorBox, its copy in Arrmada's mount
// under item 601. It runs the film's Check TorBox and answers the local path.
func (r *offloadRig) arrHeat(t *testing.T, content, copy big, localRel string) string {
	t.Helper()
	p := filepath.Join(r.movies, "Heat (1995)", localRel+".mkv")
	content.put(t, p)
	if _, err := r.c.db.Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ?, source_release = ? WHERE id = ?`,
		p, fmt.Sprintf(`{"size_bytes": %d}`, content.size), localRel, r.movieID); err != nil {
		t.Fatal(err)
	}
	r.ix.offer(heatAlt)
	name := heatAlt + "/" + heatAlt + ".mkv"
	r.tb.cache(heatAlt, tbFile(name, copy.size))
	r.tb.ids = []string{"601"}
	copy.put(t, filepath.Join(r.mnt.Arrmada, "601", filepath.FromSlash(name)))
	files, err := r.d.CheckMovie(r.ctx, r.movieID)
	if err != nil {
		t.Fatal(err)
	}
	if len(files.Files) != 1 || files.Files[0].State != debrid.CacheEquivalent || files.Files[0].Other == nil || files.Files[0].Other.Title != heatAlt {
		t.Fatalf("after the check: %+v", files.Files)
	}
	return p
}

// heatIntact checks the film's local file is where and as it was, and its record too.
func (r *offloadRig) heatIntact(t *testing.T, p string, content big, rel string) {
	t.Helper()
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the local file was touched: %v", err)
	}
	if !content.at(p) {
		t.Fatal("the local file's bytes changed")
	}
	if r.binHoldsBig(t, content) != 0 {
		t.Fatal("the local file is in the bin")
	}
	has, path, source, fid := r.movieRow(t)
	var got string
	_ = r.c.db.QueryRow(`SELECT source_release FROM movies WHERE id = ?`, r.movieID).Scan(&got)
	if has != 1 || path != p || source != "local" || fid != 0 || got != rel {
		t.Fatalf("row %d %q %s %d %q", has, path, source, fid, got)
	}
	es, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range es {
		if filepath.Join(filepath.Dir(p), e.Name()) != p && !strings.HasSuffix(e.Name(), ".nfo") && !strings.HasSuffix(e.Name(), ".jpg") {
			t.Errorf("left beside the file: %s", e.Name())
		}
	}
}

// The owner's case: a film with no recorded torrent, another release of it cached. Check
// TorBox finds it; Delete (Locally) swaps the file for it under the name an import of it
// would get, records it as that release, and bins the local file.
func TestDeleteLocallyOntoAnotherRelease(t *testing.T) {
	r := newEquivRig(t)
	content, copy := bigMedia(1, 100), bigMedia(2, 100)
	p := r.arrHeat(t, content, copy, heatOld)
	sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Moved != 1 || sum.FreedBytes != content.size || sum.Results[0].Release != heatAlt {
		t.Fatalf("summary %+v", sum)
	}
	has, path, source, fid := r.movieRow(t)
	if has != 1 || source != "debrid" || fid == 0 || path == p || !debridpath.IsLink(path) {
		t.Fatalf("row %d %q %s %d", has, path, source, fid)
	}
	if !copy.at(path) {
		t.Error("the link doesn't read TorBox's copy")
	}
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the old name is still there: %v", err)
	}
	if r.binHoldsBig(t, content) != 1 {
		t.Error("the local file isn't in the bin")
	}
	var rel, detail string
	_ = r.c.db.QueryRow(`SELECT source_release FROM movies WHERE id = ?`, r.movieID).Scan(&rel)
	_ = r.c.db.QueryRow(`SELECT detail FROM movie_events WHERE movie_id = ? AND event = 'deleted_locally'`, r.movieID).Scan(&detail)
	if rel != heatAlt || !strings.HasPrefix(detail, "Deleted locally (now from TorBox, release "+heatAlt+")") {
		t.Errorf("release %q, history %q", rel, detail)
	}
	var imports int
	_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM imports WHERE download_hash = ? AND target_path = ?`, hashFor(heatAlt), path).Scan(&imports)
	if imports != 1 {
		t.Errorf("imports %d", imports)
	}
	// The next library check reads it as TorBox's exact file.
	if _, err := r.d.CheckMovie(r.ctx, r.movieID); err != nil {
		t.Fatal(err)
	}
	if f, _ := r.d.MovieFiles(r.ctx, r.movieID); !f.Files[0].Served {
		t.Errorf("not served after: %+v", f.Files[0])
	}
}

// Each way it can stop leaves the local file and its record exactly as they were.
func TestDeleteLocallyOntoAnotherReleaseRefusals(t *testing.T) {
	cases := map[string]struct {
		local string
		setup func(r *offloadRig, p string)
		adds  bool   // TorBox gets an add before it stops
		rel   string // the release recorded afterwards, when the setup changed it
	}{
		"not cached any more": {local: heatOld, setup: func(r *offloadRig, _ string) {
			r.tb.mu.Lock()
			r.tb.cached = map[string]debrid.Cached{}
			r.tb.mu.Unlock()
		}},
		// The local file is 2160p now (recorded after the search found the 1080p copy, which
		// the search no longer records for a 2160p file: see TestSearchRecordsOnlyWhatCanGo).
		"worse quality": {local: heatOld, setup: func(r *offloadRig, _ string) {
			if _, err := r.c.db.Exec(`UPDATE movies SET source_release = ? WHERE id = ?`, heatUHD, r.movieID); err != nil {
				t.Fatal(err)
			}
		}, rel: heatUHD},
		"duration mismatch": {local: heatOld, adds: true, setup: func(r *offloadRig, _ string) {
			name := heatAlt + "/" + heatAlt + ".mkv"
			bigMedia(2, 30).put(t, filepath.Join(r.mnt.Arrmada, "601", filepath.FromSlash(name)))
		}},
		"adds avoided audio": {local: heatOld, adds: true, setup: func(r *offloadRig, _ string) {
			r.d.Probe = func(ctx context.Context, p string) (debrid.Layout, error) {
				l, err := wideProbe(ctx, p)
				if debridpath.IsLink(p) || strings.Contains(p, ".arrmada-offload-") {
					l.AudioLangs = []string{"rus"}
				}
				return l, err
			}
			avoidRussian(t, r)
		}},
		"the new name is taken": {local: heatOld, adds: true, setup: func(r *offloadRig, p string) {
			put(t, heatTarget(t, r), []byte("someone else's"))
		}},
		"another cut": {local: heatOld, setup: func(r *offloadRig, p string) {
			// The local file is the extended cut; the cached release isn't.
			if _, err := r.c.db.Exec(`UPDATE movies SET source_release = ? WHERE id = ?`, "Heat.1995.EXTENDED.1080p.BluRay.x264-OLD", r.movieID); err != nil {
				t.Fatal(err)
			}
		}, rel: "Heat.1995.EXTENDED.1080p.BluRay.x264-OLD"},
		"the recycle bin is off": {local: heatOld, setup: func(r *offloadRig, _ string) {
			r.c.SetBin(library.SingleBin(""))
		}},
		"a dropped audio language": {local: heatOld, adds: true, setup: func(r *offloadRig, _ string) {
			r.d.Probe = func(ctx context.Context, p string) (debrid.Layout, error) {
				l, err := wideProbe(ctx, p)
				if debridpath.IsLink(p) || strings.Contains(p, ".arrmada-offload-") {
					l.AudioLangs = []string{"jpn"}
				} else {
					l.AudioLangs = []string{"eng", "jpn"}
				}
				return l, err
			}
		}},
		"a crash part way": {local: heatOld, adds: true, setup: func(r *offloadRig, _ string) {
			t.Cleanup(debrid.SetOffloadStepForTest(func(step string) {
				if step == "recorded" {
					panic("boom")
				}
			}))
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newEquivRig(t)
			content := bigMedia(1, 100)
			p := r.arrHeat(t, content, bigMedia(2, 100), c.local)
			if c.setup != nil {
				c.setup(r, p)
			}
			taken := heatTarget(t, r)
			before, _ := os.ReadFile(taken)
			sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, []int64{0})
			if err != nil || sum.Moved != 0 || sum.Stayed != 1 || sum.Results[0].Reason == "" {
				t.Fatalf("summary %+v %v", sum, err)
			}
			t.Log(sum.Results[0].Reason)
			r.d.WaitCleanup()
			if before != nil {
				if after, _ := os.ReadFile(taken); !bytes.Equal(after, before) {
					t.Fatal("the file at the new name changed")
				}
				_ = os.Remove(taken)
			}
			rel := c.local
			if c.rel != "" {
				rel = c.rel
			}
			r.heatIntact(t, p, content, rel)
			if got := r.tb.count("add"); (got > 0) != c.adds {
				t.Errorf("TorBox got %d adds", got)
			}
			// An item Arrmada added for it is removed again.
			r.tb.mu.Lock()
			left := len(r.tb.items)
			r.tb.mu.Unlock()
			if left != 0 {
				t.Errorf("%d items left in the account", left)
			}
		})
	}
}

// heatTarget is where an import of heatAlt's file would put it.
func heatTarget(t *testing.T, r *offloadRig) string {
	t.Helper()
	_, target, err := r.c.movies.ImportTarget(r.ctx, r.movieID, 0, heatAlt+".mkv")
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// avoidRussian puts Heat on a profile whose Audio language row requires English and
// avoids Russian.
func avoidRussian(t *testing.T, r *offloadRig) {
	t.Helper()
	sp, err := r.c.quality.Create(r.ctx, quality.StoredProfile{Name: "No Russian", MediaType: quality.MediaMovie,
		AllowedResolutions: []string{"720p", "1080p", "2160p"},
		Ideal:              &quality.IdealFile{Language: map[string]string{"ru": quality.PrefAvoid, "en": quality.PrefMust}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.db.Exec(`UPDATE movies SET quality_profile = ? WHERE id = ?`, fmt.Sprint("custom:", sp.ID), r.movieID); err != nil {
		t.Fatal(err)
	}
}

// A season, file by file: the pack TorBox has cached no longer holds S01E03 when it's
// added, so E03 stays local with a reason and the others go.
func TestDeleteSeasonLocallyOntoAnotherRelease(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	folder := filepath.Join(r.tv, "Lights (2019)", "Season 01")
	contents := map[int]big{}
	var files []debrid.CachedFile
	for e := 1; e <= 3; e++ {
		c := bigMedia(e, 50)
		contents[e] = c
		p := filepath.Join(folder, fmt.Sprintf("Lights.S01E%02d.720p.HDTV.x264-OLD.mkv", e))
		c.put(t, p)
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, p, c.size, s.ID, e); err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("%s/Lights.S01E%02d.1080p.WEB-DL.x264-GRP.mkv", lightsPack, e)
		cp := bigMedia(100+e, 50)
		files = append(files, debrid.CachedFile{Name: name, Size: cp.size})
		cp.put(t, filepath.Join(r.mnt.Arrmada, "701", filepath.FromSlash(name)))
	}
	r.ix.offerForSeason(1, map[string]float64{lightsPack: 6})
	r.tb.cache(lightsPack, files...)
	r.tb.ids = []string{"701"}
	got, err := r.d.CheckSeries(r.ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range got.Files {
		if f.State != debrid.CacheEquivalent || f.Other == nil || f.Other.Title != lightsPack || f.Other.FileSize != bigMedia(100+f.Episode, 50).size {
			t.Fatalf("after the check: %+v %+v", f, f.Other)
		}
	}
	// Added now, the pack lists no E03.
	r.tb.cache(lightsPack, files[0], files[1])
	sum, err := r.c.DeleteSeriesLocally(r.ctx, s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Moved != 2 || sum.Stayed != 1 {
		t.Fatalf("summary %+v", sum)
	}
	for _, res := range sum.Results {
		old := filepath.Join(folder, fmt.Sprintf("Lights.S01E%02d.720p.HDTV.x264-OLD.mkv", res.Episode))
		if res.Episode == 3 {
			if res.Done || !strings.Contains(res.Reason, "S01E03") {
				t.Errorf("E03: %+v", res)
			}
			if !contents[3].at(old) {
				t.Fatal("E03's local file changed")
			}
			continue
		}
		var path, rel, source string
		_ = r.c.db.QueryRow(`SELECT file_path, source_release, source FROM episodes WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, s.ID, res.Episode).Scan(&path, &rel, &source)
		if !res.Done || source != "debrid" || !debridpath.IsLink(path) || !strings.Contains(rel, "1080p.WEB-DL") || r.binHoldsBig(t, contents[res.Episode]) != 1 {
			t.Errorf("E%02d: %+v; row %q %q %s", res.Episode, res, path, rel, source)
		}
		if _, err := os.Lstat(old); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("E%02d's old name is still there", res.Episode)
		}
	}
	var hist int
	_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM series_events WHERE series_id = ? AND detail LIKE '%deleted locally (now from TorBox, release `+lightsPack+`)%'`, s.ID).Scan(&hist)
	if hist != 2 {
		t.Errorf("%d history lines", hist)
	}
}

// Like TestNoDebridPathRemovesLocalFiles, for the search for other releases: title checks
// and the paced library search, with everything cached, never touch a local file, never
// add anything to TorBox, and never run while Off. Only an admin's Delete (Locally) then
// removes exactly the one file it was asked to, into the bin.
func TestNoEquivalentSearchRemovesLocalFiles(t *testing.T) {
	r := newEquivRig(t)
	content := bigMedia(1, 100)
	p := r.arrHeat(t, content, bigMedia(2, 100), heatOld)
	s := r.addShow(t)
	ep := filepath.Join(r.tv, "Lights (2019)", "Season 01", "Lights.S01E01.720p.HDTV.x264-OLD.mkv")
	epBytes := bigMedia(3, 50)
	epBytes.put(t, ep)
	if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number = 1`, ep, epBytes.size, s.ID); err != nil {
		t.Fatal(err)
	}
	r.ix.offerForSeason(1, map[string]float64{lightsPack: 6})
	r.tb.cache(lightsPack, tbFile(lightsPack+"/Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", epBytes.size))
	check := func(when string) {
		t.Helper()
		for path, want := range map[string]big{p: content, ep: epBytes} {
			if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("%s: %s isn't a local file any more", when, path)
			}
			if !want.at(path) {
				t.Fatalf("%s: %s changed", when, path)
			}
		}
		if r.binHoldsBig(t, content)+r.binHoldsBig(t, epBytes) != 0 {
			t.Fatalf("%s: something is in the bin", when)
		}
		if n := r.tb.count("add"); n != 0 {
			t.Fatalf("%s: %d adds to TorBox", when, n)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := r.d.CheckSeries(r.ctx, s.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.d.CheckMovie(r.ctx, r.movieID); err != nil {
			t.Fatal(err)
		}
		r.d.ContinueEquivalents(r.ctx)
		if err := r.d.SearchEquivalentsIfDue(r.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := r.d.Sweep(r.ctx, debrid.Scope{}); err != nil {
			t.Fatal(err)
		}
	}
	check("on")
	var epState string
	_ = r.c.db.QueryRow(`SELECT cache_state FROM episodes WHERE series_id = ? AND season_number = 1 AND episode_number = 1`, s.ID).Scan(&epState)
	if epState != debrid.CacheEquivalent {
		t.Fatalf("the episode reads %q, want equivalent (the search found nothing to prove anything)", epState)
	}
	if _, err := r.d.SetState(r.ctx, debrid.StatePaused); err != nil {
		t.Fatal(err)
	}
	r.d.ContinueEquivalents(r.ctx)
	_ = r.d.SearchEquivalentsIfDue(r.ctx)
	if _, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil); !errors.Is(err, debrid.ErrNotOn) {
		t.Fatalf("Delete (Locally) while Paused: %v", err)
	}
	check("paused")
	if _, err := r.d.SetState(r.ctx, debrid.StateOff); err != nil {
		t.Fatal(err)
	}
	searches := r.ix.searchCount()
	calls := r.tb.torboxCalls()
	_ = r.d.SearchEquivalentsIfDue(r.ctx)
	if r.ix.searchCount() != searches || r.tb.torboxCalls() != calls {
		t.Fatal("the search ran while Off")
	}
	check("off")
	if _, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil); !errors.Is(err, debrid.ErrNotOn) {
		t.Fatalf("Delete (Locally) while Off: %v", err)
	}
	if _, err := r.c.DeleteSeriesLocally(r.ctx, s.ID, 1, 0); !errors.Is(err, debrid.ErrNotOn) {
		t.Fatalf("Delete (Locally) of a season while Off: %v", err)
	}
	check("off, asked to delete")
	if _, err := r.d.SetState(r.ctx, debrid.StateOn); err != nil {
		t.Fatal(err)
	}
	sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil)
	if err != nil || sum.Moved != 1 {
		t.Fatalf("the admin's Delete (Locally): %+v %v", sum, err)
	}
	if r.binHoldsBig(t, content) != 1 || r.binHoldsBig(t, epBytes) != 0 {
		t.Fatal("the bin doesn't hold exactly the film")
	}
	if !epBytes.at(ep) {
		t.Fatal("the episode changed")
	}
}

// The search records only a release Delete (Locally) would take: a 2160p file's 1080p copy
// isn't recorded, so no badge or total counts it and no Delete (Locally) is offered.
func TestSearchRecordsOnlyWhatCanGo(t *testing.T) {
	r := newEquivRig(t)
	p := filepath.Join(r.movies, "Heat (1995)", heatUHD+".mkv")
	content := bigMedia(1, 100)
	content.put(t, p)
	if _, err := r.c.db.Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ?, source_release = ? WHERE id = ?`,
		p, fmt.Sprintf(`{"size_bytes": %d}`, content.size), heatUHD, r.movieID); err != nil {
		t.Fatal(err)
	}
	r.ix.offer(heatAlt)
	r.tb.cache(heatAlt, tbFile(heatAlt+"/"+heatAlt+".mkv", bigMedia(2, 100).size))
	files, err := r.d.CheckMovie(r.ctx, r.movieID)
	if err != nil {
		t.Fatal(err)
	}
	if f := files.Files[0]; f.State == debrid.CacheEquivalent || f.Other != nil {
		t.Fatalf("a release the delete would refuse was recorded: %+v", f)
	}
	sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil)
	if err != nil || sum.Moved != 0 || len(sum.Results) != 0 {
		t.Fatalf("Delete (Locally) offered something: %+v %v", sum, err)
	}
}
