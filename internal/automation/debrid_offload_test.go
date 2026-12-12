package automation

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/library"
)

// Delete (Locally) and Bring back locally (debrid_offload.go) against the fake TorBox
// account and the real movie, series and import code, over temp folders and synthetic
// files. Nothing here touches real media.

// offloadRig is a tbRig with a bin, a fake probe and a short wait for links.
type offloadRig struct {
	*tbRig
	bin string
}

func newOffloadRig(t *testing.T) *offloadRig {
	t.Helper()
	r := &offloadRig{tbRig: newTBRig(t, debrid.StateOn), bin: filepath.Join(t.TempDir(), "bin")}
	r.c.SetBin(library.SingleBin(r.bin))
	r.d.Probe = fakeProbe
	t.Cleanup(debrid.SetLinkWaitForTest(200*time.Millisecond, 10*time.Millisecond))
	return r
}

// fakeProbe reads a synthetic "media" file: "VIDEO<n>" at its start is n seconds of video
// and audio; anything else doesn't probe.
func fakeProbe(_ context.Context, p string) (debrid.Layout, error) {
	f, err := os.Open(p)
	if err != nil {
		return debrid.Layout{}, err
	}
	defer f.Close()
	b := make([]byte, 6)
	if _, err := io.ReadFull(f, b); err != nil || !bytes.HasPrefix(b, []byte("VIDEO")) {
		return debrid.Layout{}, errors.New("not media")
	}
	return debrid.Layout{Seconds: float64(b[5]), Streams: []string{"video:h264", "audio:aac"}}, nil
}

func media(n int, secs byte) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	copy(b, append([]byte("VIDEO"), secs))
	return b
}

func put(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// localHeat gives Heat a local file imported from heatHD, which TorBox has cached with a
// file of the same size, and its copy waiting in Arrmada's mount under item 601.
func (r *offloadRig) localHeat(t *testing.T, content []byte) string {
	t.Helper()
	p := filepath.Join(r.movies, "Heat (1995)", "Heat (1995).mkv")
	put(t, p, content)
	exec := func(q string, args ...any) {
		if _, err := r.c.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ? WHERE id = ?`, p, fmt.Sprintf(`{"size_bytes": %d}`, len(content)), r.movieID)
	exec(`INSERT INTO imports (download_hash, source_path, target_path, title, movie_id, version_id) VALUES (?, 'dl', ?, 'Heat', ?, 0)`, hashFor(heatHD), p, r.movieID)
	name := heatHD + "/" + heatHD + ".mkv"
	r.tb.cache(heatHD, tbFile(name, int64(len(content))))
	r.tb.ids = []string{"601"}
	put(t, filepath.Join(r.mnt.Arrmada, "601", filepath.FromSlash(name)), content)
	if _, err := r.d.CheckMovie(r.ctx, r.movieID); err != nil {
		t.Fatal(err)
	}
	return p
}

func (r *offloadRig) binHolds(t *testing.T, want []byte) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(r.bin, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasSuffix(p, library.RecycleMetaExt) {
			if b, _ := os.ReadFile(p); bytes.Equal(b, want) {
				n++
			}
		}
		return nil
	})
	return n
}

func TestDeleteMovieLocally(t *testing.T) {
	r := newOffloadRig(t)
	content := media(8192, 100)
	p := r.localHeat(t, content)
	sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Moved != 1 || sum.Stayed != 0 || sum.FreedBytes != int64(len(content)) || len(sum.Results) != 1 || !sum.Results[0].Done {
		t.Fatalf("summary %+v", sum)
	}
	if !debridpath.IsLink(p) {
		t.Fatal("no link at the film's path")
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, content) {
		t.Error("the link doesn't read the same bytes")
	}
	if r.binHolds(t, content) != 1 {
		t.Error("the local file isn't in the recycle bin")
	}
	has, path, source, fid := r.movieRow(t)
	if has != 1 || path != p || source != "debrid" || fid == 0 {
		t.Errorf("row %d %q %s %d", has, path, source, fid)
	}
	var detail string
	_ = r.c.db.QueryRow(`SELECT detail FROM movie_events WHERE movie_id = ? AND event = 'deleted_locally'`, r.movieID).Scan(&detail)
	if !strings.HasPrefix(detail, DeletedLocally) {
		t.Errorf("history %q", detail)
	}
	// It reads as served now: a second run has nothing to do.
	sum, err = r.c.DeleteMovieLocally(r.ctx, r.movieID, []int64{0})
	if err != nil || sum.Moved != 0 || sum.Stayed != 1 || !strings.Contains(sum.Results[0].Reason, "already served") {
		t.Errorf("second run %+v %v", sum, err)
	}
}

// Paused, Off, or a file that isn't cached exactly: nothing happens to the file.
func TestDeleteLocallyRefusals(t *testing.T) {
	r := newOffloadRig(t)
	content := media(8192, 100)
	p := r.localHeat(t, content)
	if _, err := r.d.SetState(r.ctx, debrid.StatePaused); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil); !errors.Is(err, debrid.ErrNotOn) {
		t.Fatalf("paused: %v", err)
	}
	if _, err := r.d.SetState(r.ctx, debrid.StateOn); err != nil {
		t.Fatal(err)
	}
	// No longer cached: the re-check stops it, whatever the badge said.
	r.tb.mu.Lock()
	r.tb.cached = map[string]debrid.Cached{}
	r.tb.mu.Unlock()
	sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, []int64{0})
	if err != nil || sum.Moved != 0 || sum.Stayed != 1 {
		t.Fatalf("uncached: %+v %v", sum, err)
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		t.Fatal("the local file was touched")
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, content) {
		t.Fatal("the local file's bytes changed")
	}
	if r.tb.count("add") != 0 {
		t.Errorf("TorBox got %d adds", r.tb.count("add"))
	}
}

// A season, file by file: the episode whose TorBox copy doesn't match stays local, the
// others go, and each is reported.
func TestDeleteSeasonLocallyPerEpisode(t *testing.T) {
	r := newOffloadRig(t)
	s := r.addShow(t)
	folder := filepath.Join(r.tv, "Lights (2019)", "Season 01")
	var files []debrid.CachedFile
	contents := map[int][]byte{}
	for e := 1; e <= 3; e++ {
		c := media(8192+e, 50)
		contents[e] = c
		p := filepath.Join(folder, fmt.Sprintf("Lights - S01E%02d.mkv", e))
		put(t, p, c)
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, p, len(c), s.ID, e); err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("%s/Lights.S01E%02d.mkv", lightsPack, e)
		files = append(files, debrid.CachedFile{Name: name, Size: int64(len(c))})
		mount := c
		if e == 2 {
			mount = media(len(c), 20) // TorBox's E02 isn't the same media
		}
		put(t, filepath.Join(r.mnt.Arrmada, "701", filepath.FromSlash(name)), mount)
	}
	if _, err := r.c.db.Exec(`INSERT INTO grabs (movie_id, title, indexer, media_type, info_hash, grabbed_at) VALUES (?, ?, 'Fake', 'series', ?, datetime('now'))`, s.ID, lightsPack, hashFor(lightsPack)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.db.Exec(`INSERT INTO imports (download_hash, source_path, target_path, title) VALUES (?, 'dl', 'x', ?)`, hashFor(lightsPack), lightsPack); err != nil {
		t.Fatal(err)
	}
	r.tb.cache(lightsPack, files...)
	r.tb.ids = []string{"701"}
	if _, err := r.d.CheckSeries(r.ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	sum, err := r.c.DeleteSeriesLocally(r.ctx, s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Moved != 2 || sum.Stayed != 1 || len(sum.Results) != 3 {
		t.Fatalf("summary %+v", sum)
	}
	for _, res := range sum.Results {
		p := filepath.Join(folder, fmt.Sprintf("Lights - S01E%02d.mkv", res.Episode))
		if res.Episode == 2 {
			if res.Done || res.Reason == "" {
				t.Errorf("E02: %+v, want it to stay with a reason", res)
			}
			if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
				t.Fatal("E02's local file was touched")
			}
			if got, _ := os.ReadFile(p); !bytes.Equal(got, contents[2]) {
				t.Fatal("E02's bytes changed")
			}
			continue
		}
		if !res.Done || !debridpath.IsLink(p) || r.binHolds(t, contents[res.Episode]) != 1 {
			t.Errorf("E%02d: %+v; want a link and the file in the bin", res.Episode, res)
		}
	}
}

// Two Delete (Locally)s of one title at once: the second is turned away while the first
// runs; the file ends up swapped once.
func TestDeleteLocallyTwiceAtOnce(t *testing.T) {
	r := newOffloadRig(t)
	content := media(8192, 100)
	p := r.localHeat(t, content)
	var wg sync.WaitGroup
	sums := make([]LocalDeleteSummary, 3)
	errs := make([]error, 3)
	for i := range sums {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sums[i], errs[i] = r.c.DeleteMovieLocally(r.ctx, r.movieID, []int64{0})
		}()
	}
	wg.Wait()
	moved := 0
	for i := range sums {
		if errs[i] != nil && !errors.Is(errs[i], ErrLocalDeleteBusy) {
			t.Errorf("run %d: %v", i, errs[i])
		}
		moved += sums[i].Moved
	}
	if moved != 1 || !debridpath.IsLink(p) || r.binHolds(t, content) != 1 {
		t.Fatalf("moved %d, link %v, bin copies %d", moved, debridpath.IsLink(p), r.binHolds(t, content))
	}
}

// Delete (Locally) racing the missing-file sweep, an upgrade and a cache check of the same
// film: none of them takes the file away, and the file is either local or in the bin
// behind a link.
func TestDeleteLocallyRacingRescans(t *testing.T) {
	for i := 0; i < 10; i++ {
		r := newOffloadRig(t)
		content := media(8192, 100)
		p := r.localHeat(t, content)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); _, _ = r.c.DeleteMovieLocally(r.ctx, r.movieID, nil) }()
		go func() { defer wg.Done(); _, _ = r.c.movies.CheckMissingFiles(r.ctx) }()
		go func() { // an upgrade of the film (TorBox's path, then the cache check)
			defer wg.Done()
			m, _ := r.c.movies.Get(r.ctx, r.movieID)
			vs, _ := r.c.movies.VersionRows(r.ctx, r.movieID)
			if len(vs) > 0 {
				r.c.debridMovieUpgrade(r.ctx, m, vs[0], "", indexer.Release{Title: heatHD, Indexer: "Fake", DownloadURL: magnetFor(heatHD)})
			}
			_, _ = r.d.Sweep(r.ctx, debrid.Scope{MovieID: r.movieID})
		}()
		wg.Wait()
		has, path, source, _ := r.movieRow(t)
		if has != 1 || path != p {
			t.Fatalf("round %d: the film lost its file record: %d %q", i, has, path)
		}
		fi, err := os.Lstat(p)
		switch {
		case err != nil:
			t.Fatalf("round %d: nothing at the film's path", i)
		case fi.Mode().IsRegular():
			if got, _ := os.ReadFile(p); !bytes.Equal(got, content) || source != "local" {
				t.Fatalf("round %d: local file changed or row %s", i, source)
			}
		default:
			if r.binHolds(t, content) != 1 || source != "debrid" {
				t.Fatalf("round %d: link without the file in the bin (row %s)", i, source)
			}
		}
	}
}

// Bring back locally, a film: marked, searched as wanted without TorBox (even with a
// cached release), and the local import replaces the link the normal way; the link stays
// until then, and afterwards the row is local, the mark gone and Arrmada's TorBox item
// removed.
func TestBringBackMovieRoundTrip(t *testing.T) {
	r := newOffloadRig(t)
	content := media(8192, 100)
	p := r.localHeat(t, content)
	if sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil); err != nil || sum.Moved != 1 {
		t.Fatalf("offload: %+v %v", sum, err)
	}
	if want := r.c.missingVersions(r.ctx, r.movieID); len(want) != 0 {
		t.Fatalf("a served film reads as missing before bring back: %v", want)
	}
	n, err := r.c.BringBackMovie(r.ctx, r.movieID, nil)
	if err != nil || n != 1 {
		t.Fatalf("bring back: %d %v", n, err)
	}
	if want := r.c.missingVersions(r.ctx, r.movieID); len(want) != 1 {
		t.Fatalf("wanted %v, want the main file", want)
	}
	adds := r.tb.count("add")
	if got := r.grabHeat(t); got != 1 || r.qbitAdds() != 1 || r.tb.count("add") != adds {
		t.Fatalf("grabbed %d, qbit adds %d, TorBox adds %d; want a local download", got, r.qbitAdds(), r.tb.count("add")-adds)
	}
	if !debridpath.IsLink(p) {
		t.Fatal("the link went before the local file was in place")
	}
	// The download finishes and imports the normal way.
	fresh := media(9000, 100)
	dl := filepath.Join(t.TempDir(), heatHD+".mkv")
	put(t, dl, fresh)
	imp := library.NewImporter(r.movies, r.c.log)
	imp.SetRoots(r.movies, r.tv, "", "")
	imp.SetBin(library.SingleBin(r.bin))
	res, err := imp.Import(heatHD, dl)
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.c.AttachMovieImport(r.ctx, library.ImportRecord{Hash: hashFor(heatHD), TargetPath: res.TargetPath, Title: "Heat", Year: 1995,
		SizeBytes: int64(len(fresh)), ReleaseName: heatHD, MovieID: r.movieID, VersionID: 0})
	if err != nil || out != library.Attached {
		t.Fatalf("attach: %v %v", out, err)
	}
	// The import itself replaced the link and made the row local (Phases 2 and 3: the old
	// link goes through the normal recycle, which only unlinks it); no sweep was needed.
	if _, at, src, _ := r.movieRow(t); src != "local" || debridpath.IsLink(at) || debridpath.IsLink(p) {
		t.Errorf("right after the import: %s at %s; want local, the link gone", src, at)
	}
	if _, err := r.d.Repoint(r.ctx); err != nil {
		t.Fatal(err)
	}
	r.d.WaitCleanup()
	has, path, source, fid := r.movieRow(t)
	if has != 1 || source != "local" || fid != 0 {
		t.Fatalf("row %d %q %s %d, want local", has, path, source, fid)
	}
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		t.Fatal("the film's file isn't a local file")
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, fresh) {
		t.Fatal("the film's file isn't the download")
	}
	assertNoLinks(t, r.movies)
	if r.binHolds(t, content) != 1 {
		t.Error("the file Delete (Locally) binned is gone from the bin")
	}
	var marks int
	_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM debrid_bring_back`).Scan(&marks)
	if marks != 0 {
		t.Errorf("%d marks left", marks)
	}
	r.tb.mu.Lock()
	_, kept := r.tb.items["601"]
	r.tb.mu.Unlock()
	if kept {
		t.Error("Arrmada's TorBox item stayed in the account")
	}
}

// Bring back locally, episodes: the search plans them as missing, the import gate takes a
// local file of the same quality over the link, and the link goes only when it's placed.
func TestBringBackEpisodesRoundTrip(t *testing.T) {
	r := newOffloadRig(t)
	s := r.addShow(t)
	r.tb.cache(lightsPack, lightsFiles()...)
	n, _ := r.c.grabSeriesFrom(r.ctx, s, []indexer.Release{{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack), SizeBytes: 8 << 30}})
	if n != 1 {
		t.Fatalf("grabbed %d", n)
	}
	got, err := r.c.BringBackSeries(r.ctx, s.ID, 1, 0)
	if err != nil || got != 4 {
		t.Fatalf("marked %d %v", got, err)
	}
	fresh, _ := r.c.series.Get(r.ctx, s.ID)
	if want, _ := wantedEpisodes(r.c.withBringBack(r.ctx, fresh)); len(want) != 4 {
		t.Fatalf("wanted %v, want all four", want)
	}
	if want, _ := wantedEpisodes(fresh); len(want) != 0 {
		t.Fatalf("the series itself changed: %v", want)
	}
	// Even with the pack cached, the grab goes local.
	adds := r.tb.count("add")
	m, _ := r.c.grabSeriesFrom(r.ctx, r.c.withBringBack(r.ctx, fresh), []indexer.Release{{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack), SizeBytes: 8 << 30}})
	if m != 1 || r.qbitAdds() != 1 || r.tb.count("add") != adds {
		t.Fatalf("grabbed %d, qbit %d, TorBox adds %d", m, r.qbitAdds(), r.tb.count("add")-adds)
	}
	// The pack downloads and imports the normal way.
	dl := filepath.Join(t.TempDir(), lightsPack)
	for e := 1; e <= 4; e++ {
		p := filepath.Join(dl, fmt.Sprintf("Lights.S01E%02d.1080p.WEB-DL.x264-GRP.mkv", e))
		put(t, p, media(64, 100))
		episodeSized(t, p)
	}
	placed, _, _, failed, conflict, scanErr := r.c.importSeriesInto(r.ctx, fresh, dl, forceRule{})
	if len(placed) != 4 || failed != 0 || conflict != "" || scanErr != nil {
		t.Fatalf("import placed %d failed %d conflict %q err %v", len(placed), failed, conflict, scanErr)
	}
	if _, err := r.d.Repoint(r.ctx); err != nil {
		t.Fatal(err)
	}
	r.d.WaitCleanup()
	for e, row := range r.episodes(t, s.ID) {
		if row[0] != "1" || row[2] != "local" || debridpath.IsLink(row[1]) {
			t.Errorf("E%02d: %v, want a local file", e, row)
		}
	}
	assertNoLinks(t, r.tv)
}

// ---- No code path but Delete (Locally) removes a local file ----

// libraryHashes is every regular file under the roots, by path, with its content's hash.
func libraryHashes(t *testing.T, roots ...string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				t.Errorf("read %s: %v", p, rerr)
				return nil
			}
			out[p] = sha256.Sum256(b)
			return nil
		})
	}
	return out
}

// Every debrid job, sweep, switch change and failure path, run against a library of
// synthetic local files (all of them recorded, most of them cached exactly on TorBox):
// afterwards every file is at its path with every byte as it was. Only an admin's
// Delete (Locally) may remove one; the last step checks it's the only thing that did.
func TestNoDebridPathRemovesLocalFiles(t *testing.T) {
	r := newOffloadRig(t)
	ctx := r.ctx
	p := r.localHeat(t, media(8192, 100))
	// TorBox's copies aren't in the mount (yet): every Delete (Locally) below is refused.
	if err := os.RemoveAll(filepath.Join(r.mnt.Arrmada, "601")); err != nil {
		t.Fatal(err)
	}
	s := r.addShow(t)
	folder := filepath.Join(r.tv, "Lights (2019)", "Season 01")
	var files []debrid.CachedFile
	for e := 1; e <= 4; e++ {
		c := media(9000+e, 50)
		ep := filepath.Join(folder, fmt.Sprintf("Lights - S01E%02d.mkv", e))
		put(t, ep, c)
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, ep, len(c), s.ID, e); err != nil {
			t.Fatal(err)
		}
		files = append(files, debrid.CachedFile{Name: fmt.Sprintf("%s/Lights.S01E%02d.mkv", lightsPack, e), Size: int64(len(c))})
	}
	if _, err := r.c.db.Exec(`INSERT INTO grabs (movie_id, title, indexer, media_type, info_hash, grabbed_at) VALUES (?, ?, 'Fake', 'series', ?, datetime('now'))`, s.ID, lightsPack, hashFor(lightsPack)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.db.Exec(`INSERT INTO imports (download_hash, source_path, target_path, title) VALUES (?, 'dl', 'x', ?)`, hashFor(lightsPack), lightsPack); err != nil {
		t.Fatal(err)
	}
	r.tb.cache(lightsPack, files...)
	// Extras that are never anyone's: a stray file, a subtitle, a file with a temp name.
	put(t, filepath.Join(r.movies, "Heat (1995)", "Heat (1995).en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"))
	put(t, filepath.Join(r.movies, "Stray (2001)", "Stray (2001).mkv"), media(3000, 9))
	put(t, filepath.Join(folder, ".arrmada-offload-1-Lights - S01E09.mkv"), media(500, 9))
	put(t, filepath.Join(folder, ".arrmada-link-1-Lights - S01E09.mkv"), media(500, 9))
	before := libraryHashes(t, r.movies, r.tv)
	check := func(what string) {
		t.Helper()
		r.d.WaitCleanup()
		after := libraryHashes(t, r.movies, r.tv)
		for path, h := range before {
			if got, ok := after[path]; !ok {
				t.Fatalf("%s removed or replaced %s", what, path)
			} else if got != h {
				t.Fatalf("%s changed the bytes of %s", what, path)
			}
		}
		if es, _ := os.ReadDir(r.bin); len(es) != 0 {
			t.Fatalf("%s put something in the recycle bin", what)
		}
	}

	steps := []struct {
		name string
		run  func()
	}{
		{"the cache sweep", func() { _, _ = r.d.Sweep(ctx, debrid.Scope{}) }},
		{"title checks", func() { _, _ = r.d.CheckMovie(ctx, r.movieID); _, _ = r.d.CheckSeries(ctx, s.ID) }},
		{"the repoint sweep (recovery, settle, prune, adding)", func() { _, _ = r.d.Repoint(ctx) }},
		{"a request grab over a local film", func() { r.grabHeat(t) }},
		{"a season pack over local episodes", func() {
			_, _ = r.c.grabSeriesFrom(ctx, s, []indexer.Release{{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack), SizeBytes: 8 << 30}})
		}},
		{"an upgrade of a local film", func() {
			m, _ := r.c.movies.Get(ctx, r.movieID)
			vs, _ := r.c.movies.VersionRows(ctx, r.movieID)
			r.c.debridMovieUpgrade(ctx, m, vs[0], "", indexer.Release{Title: heatHD, Indexer: "Fake", DownloadURL: magnetFor(heatHD)})
		}},
		{"linking over local files", func() {
			for _, path := range []string{p, filepath.Join(folder, "Lights - S01E01.mkv")} {
				_, _ = r.d.LinkFile(ctx, debrid.LinkRequest{Kind: debrid.RowMovie, ID: r.movieID, LibraryPath: path,
					Item: debrid.Item{ID: "9", Hash: hashFor(heatHD), Name: "x"}, File: debrid.File{ID: "1", Name: "x/y.mkv", Size: 1}})
			}
		}},
		{"undoing links at local paths", func() {
			r.d.Unlink(ctx, debrid.UnlinkRequest{Kind: debrid.RowMovie, ID: r.movieID, LibraryPath: p, Target: p, FileID: 1})
			r.d.Unlink(ctx, debrid.UnlinkRequest{Kind: debrid.RowMovie, ID: r.movieID, LibraryPath: p, Target: "/mnt/x", Previous: "/mnt/y", PrevFileID: 1})
		}},
		{"removing links at local paths", func() {
			for path := range before {
				_, _ = debridpath.RemoveLink(path)
				_ = debridpath.SweepTemps(filepath.Dir(path), 0)
			}
		}},
		{"a recovery journal pointing at local files", func() {
			j := fmt.Sprintf(`{%q: {"path": %q, "aside": %q, "target": "/mnt/x", "size": 8192, "rows": [{"kind": "movie", "id": %d}]}}`,
				p, p, filepath.Join(folder, "Lights - S01E01.mkv"), r.movieID)
			_ = r.set.Set(ctx, debrid.KeyOffloadJournal, j)
			r.d.RecoverOffloads(ctx)
		}},
		{"bring back on local files", func() {
			_, _ = r.c.BringBackMovie(ctx, r.movieID, nil)
			_, _ = r.c.BringBackSeries(ctx, s.ID, -1, 0)
			_, _ = r.d.Repoint(ctx)
		}},
		{"Delete (Locally) refused: TorBox's copies aren't there (no mount)", func() {
			_, _ = r.c.DeleteMovieLocally(ctx, r.movieID, nil)
			_, _ = r.c.DeleteSeriesLocally(ctx, s.ID, -1, 0)
		}},
		{"Delete (Locally) refused while Paused", func() {
			_, _ = r.d.SetState(ctx, debrid.StatePaused)
			put(t, filepath.Join(r.mnt.Arrmada, "601", heatHD, heatHD+".mkv"), readAll(t, p))
			_, _ = r.c.DeleteMovieLocally(ctx, r.movieID, nil)
			_, _ = r.d.Repoint(ctx)
		}},
		{"switch changes", func() {
			_, _ = r.d.SetState(ctx, debrid.StateOn)
			_, _ = r.d.SetState(ctx, debrid.StatePaused)
			_, _ = r.d.SetState(ctx, debrid.StateOff)
			_, _ = r.d.Repoint(ctx)
			_, _ = r.d.SetState(ctx, debrid.StateOn)
		}},
		{"TorBox failing every call", func() {
			r.tb.mu.Lock()
			r.tb.checkErr, r.tb.addErr = errors.New("TorBox answered 502"), errors.New("TorBox answered 500")
			r.tb.mu.Unlock()
			_, _ = r.d.Sweep(ctx, debrid.Scope{})
			r.grabHeat(t)
			_, _ = r.c.DeleteMovieLocally(ctx, r.movieID, nil)
			_, _ = r.d.Repoint(ctx)
			r.tb.mu.Lock()
			r.tb.checkErr, r.tb.addErr = nil, nil
			r.tb.mu.Unlock()
		}},
		{"rescans", func() {
			_, _ = r.c.movies.CheckMissingFiles(ctx)
			_ = r.c.RescanSeries(ctx, s.ID)
		}},
	}
	for _, st := range steps {
		st.run()
		check(st.name)
	}

	// The one path that may: an admin's Delete (Locally) of the film, with TorBox's copy
	// in place. Only that file goes, into the bin.
	if _, err := r.d.SetState(ctx, debrid.StateOn); err != nil {
		t.Fatal(err)
	}
	heat := readAll(t, p)
	// TorBox's copy in its own mount (whatever torrent id the account gave it by now).
	put(t, filepath.Join(r.mnt.TorBox, heatHD, heatHD+".mkv"), heat)
	sum, err := r.c.DeleteMovieLocally(ctx, r.movieID, nil)
	if err != nil || sum.Moved != 1 {
		t.Fatalf("Delete (Locally): %+v %v", sum, err)
	}
	after := libraryHashes(t, r.movies, r.tv)
	var gone []string
	for path := range before {
		if _, ok := after[path]; !ok {
			gone = append(gone, path)
		}
	}
	sort.Strings(gone)
	if len(gone) != 1 || gone[0] != p || r.binHolds(t, heat) != 1 {
		t.Fatalf("Delete (Locally) removed %v; want only %s, into the bin", gone, p)
	}
}

func readAll(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// lightsSeason gives Lights n local episodes in season 1, each one TorBox has cached
// exactly (its copy waiting in Arrmada's mount under item 701). It answers the local
// paths and contents by episode.
func (r *offloadRig) lightsSeason(t *testing.T, showID int64, n int) (map[int]string, map[int][]byte) {
	t.Helper()
	folder := filepath.Join(r.tv, "Lights (2019)", "Season 01")
	paths, contents := map[int]string{}, map[int][]byte{}
	var files []debrid.CachedFile
	for e := 1; e <= n; e++ {
		c := media(8192+e, 50)
		p := filepath.Join(folder, fmt.Sprintf("Lights - S01E%02d.mkv", e))
		put(t, p, c)
		paths[e], contents[e] = p, c
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, p, len(c), showID, e); err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("%s/Lights.S01E%02d.mkv", lightsPack, e)
		files = append(files, debrid.CachedFile{Name: name, Size: int64(len(c))})
		put(t, filepath.Join(r.mnt.Arrmada, "701", filepath.FromSlash(name)), c)
	}
	if _, err := r.c.db.Exec(`INSERT INTO grabs (movie_id, title, indexer, media_type, info_hash, grabbed_at) VALUES (?, ?, 'Fake', 'series', ?, datetime('now'))`, showID, lightsPack, hashFor(lightsPack)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.db.Exec(`INSERT INTO imports (download_hash, source_path, target_path, title) VALUES (?, 'dl', 'x', ?)`, hashFor(lightsPack), lightsPack); err != nil {
		t.Fatal(err)
	}
	r.tb.cache(lightsPack, files...)
	r.tb.ids = []string{"701"}
	if _, err := r.d.CheckSeries(r.ctx, showID); err != nil {
		t.Fatal(err)
	}
	return paths, contents
}

// A season's Delete (Locally) tells its job file by file how far it has got.
func TestDeleteLocallyReportsFiles(t *testing.T) {
	r := newOffloadRig(t)
	s := r.addShow(t)
	r.lightsSeason(t, s.ID, 3)
	var heard []string
	ctx := WithFileProgress(r.ctx, func(done, total int) { heard = append(heard, fmt.Sprintf("%d/%d", done, total)) })
	sum, err := r.c.DeleteSeriesLocally(ctx, s.ID, 1, 0)
	if err != nil || sum.Moved != 3 {
		t.Fatalf("summary %+v %v", sum, err)
	}
	if want := "0/3 1/3 2/3 3/3"; strings.Join(heard, " ") != want {
		t.Errorf("progress heard %v, want %s", heard, want)
	}
}

// A Delete (Locally) whose job reaches its time limit part way stops the safe way: the
// files it finished stay served from TorBox, the file in flight either stops before its
// swap (and stays local, byte for byte) or, once swapped, finishes on its own, and every
// file after it stays local. No journal entry, temp link or bin copy is left over.
func TestDeleteLocallyStopsSafelyAtItsLimit(t *testing.T) {
	for _, c := range []struct {
		at   string // the second file's step at which the limit passes
		done int    // files served from TorBox at the end
	}{
		{"linked", 1},  // before the swap: E02 stays local
		{"swapped", 2}, // after it: E02 finishes, E03 stays local
	} {
		t.Run(c.at, func(t *testing.T) {
			r := newOffloadRig(t)
			s := r.addShow(t)
			paths, contents := r.lightsSeason(t, s.ID, 3)
			// The probe watches its context, as ffprobe run under it does.
			r.d.Probe = func(ctx context.Context, p string) (debrid.Layout, error) {
				if err := ctx.Err(); err != nil {
					return debrid.Layout{}, err
				}
				return fakeProbe(ctx, p)
			}
			ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
			defer cancel()
			seen := 0
			defer debrid.SetOffloadStepForTest(func(step string) {
				if step != c.at {
					return
				}
				if seen++; seen == 2 {
					<-ctx.Done() // the job's limit passes here
				}
			})()
			sum, err := r.c.DeleteSeriesLocally(ctx, s.ID, 1, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("the limit never passed: %v", ctx.Err())
			}
			r.d.WaitCleanup()
			if sum.Moved != c.done || sum.Stayed != 3-c.done || len(sum.Results) != 3 {
				t.Fatalf("summary %+v", sum)
			}
			for e := 1; e <= 3; e++ {
				p := paths[e]
				if e <= c.done {
					if !debridpath.IsLink(p) || r.binHolds(t, contents[e]) != 1 {
						t.Errorf("E%02d should be served from TorBox with its file in the bin", e)
					}
					continue
				}
				fi, err := os.Lstat(p)
				if err != nil || !fi.Mode().IsRegular() {
					t.Fatalf("E%02d isn't a local file any more", e)
				}
				if got, _ := os.ReadFile(p); !bytes.Equal(got, contents[e]) || r.binHolds(t, contents[e]) != 0 {
					t.Errorf("E%02d's local file was touched", e)
				}
				var source string
				_ = r.c.db.QueryRow(`SELECT source FROM episodes WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, s.ID, e).Scan(&source)
				if source == "debrid" {
					t.Errorf("E%02d is recorded as served from TorBox", e)
				}
			}
			if j := r.set.m[debrid.KeyOffloadJournal]; j != "" && j != "[]" && j != "{}" {
				t.Errorf("journal left: %s", j)
			}
			entries, _ := os.ReadDir(filepath.Dir(paths[1]))
			if len(entries) != 3 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("season folder holds %v, want the three episodes only", names)
			}
		})
	}
}
