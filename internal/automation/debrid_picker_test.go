package automation

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/series"
)

// TorBox's manual picker (debrid_picker.go) against the fake TorBox account and the real
// movie, series, quality and import code, over temp folders and synthetic files. The
// owner's rule: never ruin a library. Every test that picks checks that nothing but the
// files the admin confirmed changed, byte for byte.

const (
	lightsComplete = "Lights.Complete.Series.1080p.WEB-DL.x264-ALL"
	lightsLower    = "Lights.S01.480p.DVDRip.x264-LOW"
)

// lightsShow adds Lights with seasons × eps aired episodes and no files.
func (r *offloadRig) lightsShow(t *testing.T, seasons, eps int) series.Series {
	t.Helper()
	repo := series.NewRepo(r.c.db)
	s, err := repo.Create(r.ctx, series.Series{TMDBID: 1399, Title: "Lights", Year: 2019, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	var all []series.Season
	for sn := 1; sn <= seasons; sn++ {
		season := series.Season{SeasonNumber: sn, Monitored: true}
		for e := 1; e <= eps; e++ {
			season.Episodes = append(season.Episodes, series.Episode{SeasonNumber: sn, EpisodeNumber: e,
				AirDate: time.Date(2018+sn, 1, 7*e, 0, 0, 0, 0, time.UTC).Format("2006-01-02"), Monitored: true})
		}
		all = append(all, season)
	}
	if err := repo.InsertSeasons(r.ctx, s.ID, all); err != nil {
		t.Fatal(err)
	}
	got, err := r.c.series.Get(r.ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// localEp gives an episode a local 720p HDTV file and answers its path.
func (r *offloadRig) localEp(t *testing.T, sid int64, sn, e int, c big) string {
	t.Helper()
	p := filepath.Join(r.tv, "Lights (2019)", fmt.Sprintf("Season %02d", sn), fmt.Sprintf("Lights.S%02dE%02d.720p.HDTV.x264-OLD.mkv", sn, e))
	c.put(t, p)
	if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = ? AND episode_number = ?`,
		p, c.size, sid, sn, e); err != nil {
		t.Fatal(err)
	}
	return p
}

// packFile is one file of a cached pack and its copy in Arrmada's mount under item id
// (nil copy: TorBox lists it, but it never shows up in the mount).
type packFile struct {
	sn, e int
	copy  *big
	name  string // overrides the S01E01 name
}

// cachePack caches pack with files (TorBox lists them) and writes their copies under the
// mount as item id would serve them. No files: TorBox lists none.
func (r *offloadRig) cachePack(t *testing.T, pack, id string, files ...packFile) {
	t.Helper()
	var listed []debrid.CachedFile
	for i, f := range files {
		name := f.name
		if name == "" {
			name = fmt.Sprintf("S%02d/Lights.S%02dE%02d.1080p.WEB-DL.x264-GRP.mkv", f.sn, f.sn, f.e)
		}
		name = pack + "/" + name
		size := bigMedia(900+i, 50).size
		if f.copy != nil {
			size = f.copy.size
			f.copy.put(t, filepath.Join(r.mnt.Arrmada, id, filepath.FromSlash(name)))
		}
		listed = append(listed, debrid.CachedFile{Name: name, Size: size})
	}
	r.tb.cache(pack, listed...)
}

func seriesRel(sid int64, season int, title string) PickerRelease {
	return PickerRelease{Token: "tok-" + title, Ref: ReleaseRef{Indexer: "Fake", DownloadURL: magnetFor(title), Title: title,
		Transport: string(indexer.TransportTorrent), MediaKind: ReleaseKindSeries, MediaID: sid, Season: season, SizeGB: 6}}
}

func movieRel(id int64, title string) PickerRelease {
	return PickerRelease{Token: "tok-" + title, Ref: ReleaseRef{Indexer: "Fake", DownloadURL: magnetFor(title), Title: title,
		Transport: string(indexer.TransportTorrent), MediaKind: ReleaseKindMovie, MediaID: id, SizeGB: 10}}
}

func epRow(t *testing.T, r *offloadRig, sid int64, sn, e int) debrid.RowRef {
	t.Helper()
	id, err := r.c.episodeRowID(r.ctx, sid, sn, e)
	if err != nil {
		t.Fatal(err)
	}
	return debrid.RowRef{Kind: debrid.RowEpisode, ID: id}
}

func (r *offloadRig) epRecord(t *testing.T, sid int64, sn, e int) (has int, path, source, state string) {
	t.Helper()
	if err := r.c.db.QueryRow(`SELECT has_file, file_path, source, cache_state FROM episodes WHERE series_id = ? AND season_number = ? AND episode_number = ?`,
		sid, sn, e).Scan(&has, &path, &source, &state); err != nil {
		t.Fatal(err)
	}
	return
}

// links is every symlink under the roots.
func links(t *testing.T, roots ...string) []string {
	t.Helper()
	var out []string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type()&fs.ModeSymlink != 0 {
				out = append(out, p)
			}
			return nil
		})
	}
	sort.Strings(out)
	return out
}

// assertLayout checks every regular file under the library is as it was in before, except
// the ones in gone (which must be gone from their paths), and no regular file was added.
func assertLayout(t *testing.T, before map[string][32]byte, gone []string, roots ...string) {
	t.Helper()
	after := libraryHashes(t, roots...)
	skip := map[string]bool{}
	for _, g := range gone {
		skip[g] = true
		if _, ok := after[g]; ok {
			t.Errorf("%s should have gone to the bin", g)
		}
	}
	for p, h := range before {
		if skip[p] {
			continue
		}
		if got, ok := after[p]; !ok {
			t.Errorf("%s was removed or moved", p)
		} else if got != h {
			t.Errorf("%s changed", p)
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok && !metadataSidecar(p) {
			t.Errorf("a regular file appeared in the library: %s", p)
		}
	}
}

// metadataSidecar is a file an import writes beside a new file (an .nfo, artwork): never
// media, and never one of the library's files.
func metadataSidecar(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".nfo", ".jpg", ".png":
		return true
	}
	return false
}

// ---- Listing ----

// A season's TorBox section: only season-level releases holding the season, only those
// TorBox has cached, each with what picking it would do. A release whose hash wasn't read
// within the fetch budget is listed to check on its own; the check fetches its .torrent.
func TestPickerListSeason(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t) // S01E01-E04, aired
	p1 := r.localEp(t, s.ID, 1, 1, bigMedia(1, 50))
	r.localEp(t, s.ID, 1, 2, bigMedia(2, 50))
	var files []packFile
	for e := 1; e <= 4; e++ {
		files = append(files, packFile{sn: 1, e: e})
	}
	r.cachePack(t, lightsPack, "701", files...)
	r.cachePack(t, lightsComplete, "702") // cached, but TorBox lists no files
	r.tb.cache("Lights.S01E02.1080p.WEB-DL.x264-GRP", tbFile("Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv", 1<<30))
	tor := "Lights.S01.2160p.WEB-DL.x265-TOR"
	torRel := seriesRel(s.ID, 1, tor)
	torRel.Ref.DownloadURL = "http://tracker/dl/9"
	usenet := seriesRel(s.ID, 1, "Lights.S01.1080p.WEB-DL.x264-NZB")
	usenet.Ref.Transport = string(indexer.TransportUsenet)
	rels := []PickerRelease{
		seriesRel(s.ID, 1, lightsPack),
		seriesRel(s.ID, 1, "Lights.S01.720p.HDTV.x264-NOPE"), // not cached
		seriesRel(s.ID, 1, lightsComplete),
		seriesRel(s.ID, 1, "Lights.S01E02.1080p.WEB-DL.x264-GRP"), // an episode: never listed
		usenet, torRel,
	}
	before := libraryHashes(t, r.tv)
	list, err := r.c.PickerList(r.ctx, rels, 0, map[string][]string{p1: {"en"}})
	if err != nil {
		t.Fatal(err)
	}
	if list.ReadOnly || list.Checked != 3 || len(list.Rows) != 2 || len(list.Unchecked) != 1 || list.Unchecked[0].Title != tor {
		t.Fatalf("list %+v", list)
	}
	pack, complete := list.Rows[0], list.Rows[1]
	if pack.Title != lightsPack || pack.Pack != "season" || pack.Coverage == nil || pack.Coverage.Label != "4/4 episodes" ||
		pack.Fill != 2 || pack.Replace != 2 || pack.Compare != quality.SwapBetter || !pack.Usable || pack.Amber {
		t.Errorf("season pack %+v %+v", pack, pack.Coverage)
	}
	if complete.Title != lightsComplete || complete.Pack != "complete" || complete.Coverage != nil || complete.Fill != 2 || complete.Replace != 2 || !complete.Usable {
		t.Errorf("complete pack %+v", complete)
	}
	if r.tb.count("add") != 0 {
		t.Error("listing added something to TorBox")
	}
	assertLayout(t, before, nil, r.tv)

	// The release with no hash, checked: its .torrent is fetched once.
	torrent := []byte("d4:infod6:lengthi1e4:name5:light12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee")
	h, err := hashOfTorrent(torrent)
	if err != nil {
		t.Fatal(err)
	}
	fetched := 0
	r.c.fetchRelease = func(_ context.Context, _, url string) (indexer.FetchResult, error) {
		fetched++
		return indexer.FetchResult{File: torrent}, nil
	}
	r.tb.mu.Lock()
	r.tb.cached[h] = debrid.Cached{Hash: h, Name: tor, Size: 8 << 30}
	r.tb.mu.Unlock()
	one, err := r.c.PickerList(r.ctx, []PickerRelease{torRel}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fetched != 1 || len(one.Rows) != 1 || one.Rows[0].Title != tor || one.Rows[0].Coverage != nil {
		t.Errorf("check: fetched %d, %+v", fetched, one)
	}
}

// The whole show's section takes complete-series and multi-season packs, with coverage
// across every season they hold, and one season's pack as that season.
func TestPickerListCompleteSeries(t *testing.T) {
	r := newEquivRig(t)
	s := r.lightsShow(t, 2, 3)
	r.localEp(t, s.ID, 2, 1, bigMedia(1, 50))
	var files []packFile
	for sn := 1; sn <= 2; sn++ {
		for e := 1; e <= 3; e++ {
			files = append(files, packFile{sn: sn, e: e})
		}
	}
	r.cachePack(t, lightsComplete, "701", files...)
	multi := "Lights.S01-S02.1080p.BluRay.x264-TWO"
	r.cachePack(t, multi, "702", files[:5]...)
	r.cachePack(t, lightsPack, "703", files[:3]...)
	list, err := r.c.PickerList(r.ctx, []PickerRelease{seriesRel(s.ID, -1, lightsComplete), seriesRel(s.ID, -1, multi), seriesRel(s.ID, -1, lightsPack)}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Rows) != 3 {
		t.Fatalf("rows %+v", list.Rows)
	}
	c, m, sp := list.Rows[0], list.Rows[1], list.Rows[2]
	if sp.Pack != "season" || sp.Coverage == nil || sp.Coverage.Label != "3/3 episodes" || sp.Fill != 3 || sp.Replace != 0 {
		t.Errorf("season pack in the whole show %+v %+v", sp, sp.Coverage)
	}
	if c.Pack != "complete" || c.PackLabel != "S01–S02 complete" || c.Coverage == nil || c.Coverage.Label != "S01–S02: 6/6" || c.Fill != 5 || c.Replace != 1 {
		t.Errorf("complete %+v %+v", c, c.Coverage)
	}
	if m.Pack != "seasons" || m.Coverage == nil || m.Coverage.Label != "S01–S02: 5/6" {
		t.Errorf("multi-season %+v %+v", m, m.Coverage)
	}
	// In a season's section the complete pack counts that season only.
	one, err := r.c.PickerList(r.ctx, []PickerRelease{seriesRel(s.ID, 2, lightsComplete)}, 0, nil)
	if err != nil || len(one.Rows) != 1 || one.Rows[0].Coverage.Label != "3/3 episodes" || one.Rows[0].Fill != 2 || one.Rows[0].Replace != 1 {
		t.Fatalf("season 2: %+v %v", one, err)
	}
}

// A film's row says what it would lose: a lower quality under the profile, another cut,
// audio the local file has that the release's name doesn't. Amber, but still usable.
func TestPickerListFilmFlags(t *testing.T) {
	r := newEquivRig(t)
	local := "Heat.1995.Extended.1080p.BluRay.x264-OLD"
	p := filepath.Join(r.movies, "Heat (1995)", local+".mkv")
	c := bigMedia(1, 100)
	c.put(t, p)
	if _, err := r.c.db.Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ?, source_release = ? WHERE id = ?`,
		p, fmt.Sprintf(`{"size_bytes": %d}`, c.size), local, r.movieID); err != nil {
		t.Fatal(err)
	}
	lower := "Heat.1995.720p.WEB-DL.x264-NEW"
	r.tb.cache(lower, tbFile(lower+"/"+lower+".mkv", bigMedia(2, 100).size))
	same := "Heat.1995.Extended.1080p.BluRay.x264-NEW"
	r.tb.cache(same, tbFile(same+"/"+same+".mkv", bigMedia(3, 100).size))
	list, err := r.c.PickerList(r.ctx, []PickerRelease{movieRel(r.movieID, lower), movieRel(r.movieID, same)}, 0, map[string][]string{p: {"en", "fr"}})
	if err != nil || len(list.Rows) != 2 {
		t.Fatalf("%+v %v", list, err)
	}
	lo, ok := list.Rows[0], list.Rows[1]
	joined := strings.Join(lo.Warnings, " | ")
	if lo.Compare != quality.SwapLower || !lo.Amber || !lo.Usable || lo.Replace != 1 ||
		!strings.Contains(joined, "different cut") || !strings.Contains(joined, "French") || !strings.Contains(joined, "Lower quality") {
		t.Errorf("lower release %+v", lo)
	}
	if ok.Compare != quality.SwapSame || strings.Contains(strings.Join(ok.Warnings, " "), "cut") {
		t.Errorf("same-cut release %+v", ok)
	}
}

// ---- Picking ----

// Picking onto episodes with no file links them from TorBox the TorBox-first way (From
// TorBox), and touches no local file: every byte under the library stays as it was, and the
// only new things are the two links.
func TestPickOntoMissingEpisodes(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	c1, c2 := bigMedia(1, 50), bigMedia(2, 50)
	r.localEp(t, s.ID, 1, 1, c1)
	r.localEp(t, s.ID, 1, 2, c2)
	put(t, filepath.Join(r.tv, "Lights (2019)", "notes.txt"), []byte("mine"))
	var files []packFile
	for e := 1; e <= 4; e++ {
		cp := bigMedia(100+e, 50)
		files = append(files, packFile{sn: 1, e: e, copy: &cp})
	}
	r.cachePack(t, lightsPack, "701", files...)
	r.tb.ids = []string{"701"}
	_, _, _, st1 := r.epRecord(t, s.ID, 1, 1)
	before := libraryHashes(t, r.tv, r.movies)
	plan, err := r.c.PickPlanFor(r.ctx, seriesRel(s.ID, 1, lightsPack), nil)
	if err != nil || len(plan.Fill) != 2 || len(plan.Swap) != 2 || !plan.Usable {
		t.Fatalf("plan %+v %v", plan, err)
	}
	sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), []debrid.RowRef{epRow(t, r, s.ID, 1, 3), epRow(t, r, s.ID, 1, 4)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Linked != 2 || sum.Replaced != 0 || sum.Stayed != 0 {
		t.Fatalf("summary %+v", sum)
	}
	r.d.WaitCleanup()
	for e := 3; e <= 4; e++ {
		has, path, source, _ := r.epRecord(t, s.ID, 1, e)
		if has != 1 || source != "debrid" || !debridpath.IsLink(path) {
			t.Errorf("E%02d: %d %q %s", e, has, path, source)
		}
	}
	for e, c := range map[int]big{1: c1, 2: c2} {
		has, path, source, _ := r.epRecord(t, s.ID, 1, e)
		if has != 1 || source != "local" || !c.at(path) || debridpath.IsLink(path) {
			t.Errorf("E%02d's local file was touched: %q %s", e, path, source)
		}
	}
	if _, _, _, st := r.epRecord(t, s.ID, 1, 1); st != st1 {
		t.Errorf("E01's record changed: %q", st)
	}
	assertLayout(t, before, nil, r.tv, r.movies)
	if got := links(t, r.tv, r.movies); len(got) != 2 {
		t.Errorf("links %v", got)
	}
	if r.binHoldsBig(t, c1)+r.binHoldsBig(t, c2) != 0 {
		t.Error("something went to the bin")
	}
	var hist int
	_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM series_events WHERE series_id = ? AND detail LIKE ?`, s.ID, FromTorBox+": "+lightsPack+"%").Scan(&hist)
	if hist != 1 {
		t.Errorf("%d From TorBox lines", hist)
	}
	var owned int
	_ = r.c.db.QueryRow(`SELECT owned FROM debrid_items WHERE remote_id = '701'`).Scan(&owned)
	if owned != 1 || r.tb.count("add") != 1 {
		t.Errorf("owned %d, adds %d", owned, r.tb.count("add"))
	}
}

// Picking over local files: only the confirmed files TorBox's copy maps to and passes the
// gates for are swapped (the local file to the bin, the link at the release's name); a copy
// that runs 2½ minutes longer, one that never shows up in the mount and one ffprobe can't
// read all stay local, byte for byte, with the reason; an episode the admin didn't confirm
// is never tried. Nothing else under the library changes.
func TestPickOverLocalFiles(t *testing.T) {
	r := newEquivRig(t)
	s := r.lightsShow(t, 1, 6)
	contents := map[int]big{}
	paths := map[int]string{}
	for e := 1; e <= 5; e++ {
		contents[e] = bigMedia(e, 50)
		paths[e] = r.localEp(t, s.ID, 1, e, contents[e])
	}
	srt := strings.TrimSuffix(paths[1], ".mkv") + ".en.srt"
	put(t, srt, []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"))
	put(t, filepath.Join(r.tv, "Lights (2019)", "notes.txt"), []byte("mine"))
	heat := filepath.Join(r.movies, "Heat (1995)", "Heat (1995).mkv")
	put(t, heat, media(4000, 100))
	good, long, notMedia := bigMedia(101, 50), bigMedia(102, 200), big{head: make([]byte, 4096), size: bigMedia(104, 50).size}
	fill := bigMedia(106, 50)
	five := bigMedia(105, 50)
	r.cachePack(t, lightsPack, "701",
		packFile{sn: 1, e: 1, copy: &good}, packFile{sn: 1, e: 2, copy: &long}, packFile{sn: 1, e: 3},
		packFile{sn: 1, e: 4, copy: &notMedia}, packFile{sn: 1, e: 5, copy: &five}, packFile{sn: 1, e: 6, copy: &fill})
	r.tb.ids = []string{"701"}
	before := libraryHashes(t, r.tv, r.movies)
	rows := []debrid.RowRef{epRow(t, r, s.ID, 1, 1), epRow(t, r, s.ID, 1, 2), epRow(t, r, s.ID, 1, 3), epRow(t, r, s.ID, 1, 4), epRow(t, r, s.ID, 1, 6)}
	probes := 0
	r.d.Probe = func(ctx context.Context, p string) (debrid.Layout, error) {
		probes++
		if strings.Contains(p, "S01E05") {
			t.Errorf("an episode the admin didn't confirm was probed: %s", p)
		}
		return wideProbe(ctx, p)
	}
	// The job hears it file by file: the fill (E06, linked first), then each swap.
	var heard []string
	ctx := WithFileProgress(r.ctx, func(done, total int) { heard = append(heard, fmt.Sprintf("%d/%d", done, total)) })
	sum, err := r.c.PickFromTorBox(ctx, seriesRel(s.ID, 1, lightsPack), rows)
	if err != nil {
		t.Fatal(err)
	}
	if want := "0/5 1/5 1/5 2/5 3/5 4/5 5/5"; strings.Join(heard, " ") != want {
		t.Errorf("progress heard %v, want %s", heard, want)
	}
	r.d.WaitCleanup()
	if sum.Replaced != 1 || sum.Linked != 1 || sum.Stayed != 3 || sum.FreedBytes != contents[1].size {
		t.Fatalf("summary %+v", sum)
	}
	reasons := map[string]string{}
	for _, res := range sum.Results {
		reasons[res.Label] = res.Reason
	}
	for label, want := range map[string]string{"S01E02": "long here", "S01E03": "didn't show up", "S01E04": "play"} {
		if !strings.Contains(reasons[label], want) {
			t.Errorf("%s: %q, want %q", label, reasons[label], want)
		}
	}
	// E01: swapped, its local file in the bin, its subtitle left as it was.
	has, path, source, _ := r.epRecord(t, s.ID, 1, 1)
	if has != 1 || source != "debrid" || !debridpath.IsLink(path) || path == paths[1] || !good.at(path) {
		t.Errorf("E01 %d %q %s", has, path, source)
	}
	if r.binHoldsBig(t, contents[1]) != 1 {
		t.Error("E01's local file isn't in the bin")
	}
	// E02-E05: local, byte for byte, never in the bin.
	for e := 2; e <= 5; e++ {
		has, path, source, _ := r.epRecord(t, s.ID, 1, e)
		if has != 1 || source != "local" || path != paths[e] || !contents[e].at(path) || r.binHoldsBig(t, contents[e]) != 0 {
			t.Errorf("E%02d was touched: %d %q %s", e, has, path, source)
		}
	}
	if _, _, source, _ := r.epRecord(t, s.ID, 1, 6); source != "debrid" {
		t.Errorf("E06 wasn't linked: %s", source)
	}
	assertLayout(t, before, []string{paths[1]}, r.tv, r.movies)
	if got := links(t, r.tv, r.movies); len(got) != 2 {
		t.Errorf("links %v", got)
	}
	var detail string
	_ = r.c.db.QueryRow(`SELECT detail FROM series_events WHERE series_id = ? AND event = 'file.deleted_locally'`, s.ID).Scan(&detail)
	if !strings.Contains(detail, "picked in Choose release") || !strings.Contains(detail, lightsPack) {
		t.Errorf("history %q", detail)
	}
	if j := r.set.m[debrid.KeyOffloadJournal]; j != "" {
		t.Errorf("journal left: %s", j)
	}
}

// The profile's "not worse" rule isn't a gate for a manual pick: a lower-quality release
// replaces the file when the admin picks it.
func TestPickLowerQualityAllowed(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	c := bigMedia(1, 50)
	r.localEp(t, s.ID, 1, 1, c)
	cp := bigMedia(101, 50)
	r.cachePack(t, lightsLower, "701", packFile{sn: 1, e: 1, copy: &cp, name: "Lights.S01E01.480p.DVDRip.x264-LOW.mkv"})
	r.tb.ids = []string{"701"}
	plan, err := r.c.PickPlanFor(r.ctx, seriesRel(s.ID, 1, lightsLower), nil)
	if err != nil || len(plan.Swap) != 1 || plan.Swap[0].Compare != quality.SwapLower {
		t.Fatalf("plan %+v %v", plan, err)
	}
	sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsLower), []debrid.RowRef{epRow(t, r, s.ID, 1, 1)})
	if err != nil || sum.Replaced != 1 {
		t.Fatalf("summary %+v %v", sum, err)
	}
}

// With the recycle bin off, no local file is replaced (the bin must be able to give it
// back): every one stays, byte for byte, with the reason; nothing is added to TorBox.
func TestPickRecycleBinOffRefusesEverySwap(t *testing.T) {
	r := newEquivRig(t)
	r.c.SetBin(library.SingleBin(""))
	s := r.addShow(t)
	var files []packFile
	paths := map[int]string{}
	for e := 1; e <= 3; e++ {
		paths[e] = r.localEp(t, s.ID, 1, e, bigMedia(e, 50))
		cp := bigMedia(100+e, 50)
		files = append(files, packFile{sn: 1, e: e, copy: &cp})
	}
	r.cachePack(t, lightsPack, "701", files...)
	before := libraryHashes(t, r.tv)
	plan, err := r.c.PickPlanFor(r.ctx, seriesRel(s.ID, 1, lightsPack), nil)
	if err != nil || !plan.BinOff || len(plan.Swap) != 0 || len(plan.Stay) != 3 || plan.Usable {
		t.Fatalf("plan %+v %v", plan, err)
	}
	rows := []debrid.RowRef{epRow(t, r, s.ID, 1, 1), epRow(t, r, s.ID, 1, 2), epRow(t, r, s.ID, 1, 3)}
	if _, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), rows); err == nil || !strings.Contains(err.Error(), "recycle bin is off") {
		t.Fatalf("picked with the bin off: %v", err)
	}
	assertLayout(t, before, nil, r.tv)
	if r.tb.count("add") != 0 || len(links(t, r.tv)) != 0 {
		t.Error("something was added or linked")
	}
}

// Anime: a pack is used only when every file names its SxxEyy and each season it holds has
// exactly the show's episodes. Otherwise it's refused and nothing is touched.
func TestPickAnime(t *testing.T) {
	cases := map[string]struct {
		files []packFile
		ok    bool
	}{
		"every file SxxEyy, the whole season": {[]packFile{{sn: 1, e: 1}, {sn: 1, e: 2}, {sn: 1, e: 3}}, true},
		"absolute numbers":                    {[]packFile{{sn: 1, e: 1, name: "[Grp] Lights - 01 [1080p].mkv"}, {sn: 1, e: 2, name: "[Grp] Lights - 02 [1080p].mkv"}, {sn: 1, e: 3, name: "[Grp] Lights - 03 [1080p].mkv"}}, false},
		"a season split another way":          {[]packFile{{sn: 1, e: 1}, {sn: 1, e: 2}}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newEquivRig(t)
			s := r.lightsShow(t, 1, 3)
			if _, err := r.c.db.Exec(`UPDATE series SET series_type = 'anime' WHERE id = ?`, s.ID); err != nil {
				t.Fatal(err)
			}
			var rows []debrid.RowRef
			for e := 1; e <= 3; e++ {
				r.localEp(t, s.ID, 1, e, bigMedia(e, 50))
				rows = append(rows, epRow(t, r, s.ID, 1, e))
			}
			for i := range c.files {
				cp := bigMedia(100+i, 50)
				c.files[i].copy = &cp
			}
			r.cachePack(t, lightsPack, "701", c.files...)
			r.tb.ids = []string{"701"}
			before := libraryHashes(t, r.tv)
			plan, err := r.c.PickPlanFor(r.ctx, seriesRel(s.ID, 1, lightsPack), nil)
			if err != nil || plan.Usable != c.ok {
				t.Fatalf("plan %+v %v", plan, err)
			}
			sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), rows)
			r.d.WaitCleanup()
			if c.ok {
				if err != nil || sum.Replaced != 3 {
					t.Fatalf("summary %+v %v", sum, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "anime") {
				t.Fatalf("an ambiguous anime pack was used: %+v %v", sum, err)
			}
			assertLayout(t, before, nil, r.tv)
			if r.tb.count("add") != 0 {
				t.Error("TorBox got an add")
			}
		})
	}
}

// A complete-series pack picked for two seasons is one TorBox item, added once and
// Arrmada's: both seasons' episodes are served by it. Deleting one season's files keeps it
// for the other; the keeper adds it back as one item when TorBox purges it; turning off by
// dropping removes it from the account once nothing uses it.
func TestPickSharedCompleteSeriesItem(t *testing.T) {
	r := newEquivRig(t)
	t.Cleanup(func() { r.d.WaitKeeper(); r.d.WaitTurnOff() })
	s := r.lightsShow(t, 2, 2)
	var files []packFile
	for sn := 1; sn <= 2; sn++ {
		for e := 1; e <= 2; e++ {
			r.localEp(t, s.ID, sn, e, bigMedia(sn*10+e, 50))
			cp := bigMedia(100+sn*10+e, 50)
			files = append(files, packFile{sn: sn, e: e, copy: &cp})
		}
	}
	r.cachePack(t, lightsComplete, "701", files...)
	r.tb.ids = []string{"701"}
	for sn := 1; sn <= 2; sn++ {
		sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, sn, lightsComplete), []debrid.RowRef{epRow(t, r, s.ID, sn, 1), epRow(t, r, s.ID, sn, 2)})
		if err != nil || sum.Replaced != 2 {
			t.Fatalf("season %d: %+v %v", sn, sum, err)
		}
	}
	r.d.WaitCleanup()
	var items, owned, files4 int
	_ = r.c.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(owned), 0) FROM debrid_items WHERE status = 'ok'`).Scan(&items, &owned)
	_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id WHERE i.remote_id = '701'`).Scan(&files4)
	if items != 1 || owned != 1 || files4 != 4 || r.tb.count("add") != 1 {
		t.Fatalf("items %d owned %d files %d adds %d", items, owned, files4, r.tb.count("add"))
	}
	// Season 1's files deleted: the item stays, season 2 uses it.
	if _, err := r.c.series.DeleteSeasonFiles(r.ctx, s.ID, 1); err != nil {
		t.Fatal(err)
	}
	r.d.WaitCleanup()
	if got := r.deletedIDs(); len(got) != 0 {
		t.Fatalf("the shared item was removed while season 2 uses it: %v", got)
	}
	// TorBox purges it; the keeper adds it back once, as Arrmada's.
	r.purge("701")
	r.tb.ids = []string{"702"}
	if _, err := r.d.Keep(r.ctx); err != nil {
		t.Fatal(err)
	}
	r.d.WaitKeeper()
	var remote string
	_ = r.c.db.QueryRow(`SELECT remote_id, owned FROM debrid_items WHERE status = 'ok'`).Scan(&remote, &owned)
	if remote != "702" || owned != 1 || r.tb.count("add") != 2 {
		t.Fatalf("after the keeper: %s owned %d adds %d", remote, owned, r.tb.count("add"))
	}
	// Turning off by dropping: the links go, and the item, Arrmada's, leaves the account.
	if err := r.d.BeginTurnOff(r.ctx, debrid.TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	r.d.WaitTurnOff()
	for i := 0; i < 3 && r.d.Active(r.ctx); i++ {
		r.d.ContinueTurnOff(r.ctx)
	}
	r.d.WaitCleanup()
	if r.d.Active(r.ctx) {
		t.Fatalf("still %s", r.d.State(r.ctx))
	}
	if got := r.deletedIDs(); len(got) != 1 || got[0] != "702" {
		t.Errorf("removed %v, want the pack's item once", got)
	}
}

// An item the owner already had in the account is used, never claimed: it stays theirs,
// and deleting what uses it forgets it without removing it from the account.
func TestPickOwnersItemStaysTheirs(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	r.localEp(t, s.ID, 1, 1, bigMedia(1, 50))
	cp := bigMedia(101, 50)
	r.cachePack(t, lightsPack, "701", packFile{sn: 1, e: 1, copy: &cp})
	r.tb.ids = []string{"701"}
	if _, err := r.tb.Add(r.ctx, magnetFor(lightsPack)); err != nil { // the owner's own add, on torbox.app
		t.Fatal(err)
	}
	r.tb.mu.Lock()
	r.tb.calls = nil
	r.tb.mu.Unlock()
	sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), []debrid.RowRef{epRow(t, r, s.ID, 1, 1)})
	if err != nil || sum.Replaced != 1 || r.tb.count("add") != 0 {
		t.Fatalf("%+v %v adds %d", sum, err, r.tb.count("add"))
	}
	var owned int
	_ = r.c.db.QueryRow(`SELECT owned FROM debrid_items WHERE remote_id = '701'`).Scan(&owned)
	if owned != 0 {
		t.Fatal("the owner's item was claimed")
	}
	if _, err := r.c.series.DeleteSeasonFiles(r.ctx, s.ID, 1); err != nil {
		t.Fatal(err)
	}
	r.d.WaitCleanup()
	if got := r.deletedIDs(); len(got) != 0 {
		t.Fatalf("the owner's item was removed: %v", got)
	}
}

// A swap that fails part way (a panic after the local file was set aside) puts that file
// back at once, byte for byte with its record; the job goes on with the next file.
func TestPickPanicPartWayPutsTheFileBack(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	c1, c2 := bigMedia(1, 50), bigMedia(2, 50)
	p1 := r.localEp(t, s.ID, 1, 1, c1)
	r.localEp(t, s.ID, 1, 2, c2)
	cp1, cp2 := bigMedia(101, 50), bigMedia(102, 50)
	r.cachePack(t, lightsPack, "701", packFile{sn: 1, e: 1, copy: &cp1}, packFile{sn: 1, e: 2, copy: &cp2})
	r.tb.ids = []string{"701"}
	panicked := false
	defer debrid.SetOffloadStepForTest(func(step string) {
		if step == "aside" && !panicked {
			panicked = true
			panic("Arrmada stopped here")
		}
	})()
	sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), []debrid.RowRef{epRow(t, r, s.ID, 1, 1), epRow(t, r, s.ID, 1, 2)})
	if err != nil || sum.Replaced != 1 || sum.Stayed != 1 || !strings.Contains(sum.Results[0].Reason, "failed part way") {
		t.Fatalf("summary %+v %v", sum, err)
	}
	r.d.WaitCleanup()
	has, path, source, _ := r.epRecord(t, s.ID, 1, 1)
	if has != 1 || path != p1 || source != "local" || !c1.at(p1) || r.binHoldsBig(t, c1) != 0 {
		t.Errorf("E01 %d %q %s", has, path, source)
	}
	if j := r.set.m[debrid.KeyOffloadJournal]; j != "" {
		t.Errorf("journal left: %s", j)
	}
	if r.binHoldsBig(t, c2) != 1 {
		t.Error("E02 wasn't swapped")
	}
	// One item for the run: E01's failure didn't send it away before E02 was tried.
	if r.tb.count("add") != 1 || len(r.deletedIDs()) != 0 {
		t.Errorf("adds %d, removed %v", r.tb.count("add"), r.deletedIDs())
	}
}

// A run whose every file stays local leaves nothing behind: the item it added is removed
// from the account again, once, at the end.
func TestPickNothingSwappedRemovesTheItem(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	r.localEp(t, s.ID, 1, 1, bigMedia(1, 50))
	r.localEp(t, s.ID, 1, 2, bigMedia(2, 50))
	long1, long2 := bigMedia(101, 200), bigMedia(102, 200)
	r.cachePack(t, lightsPack, "701", packFile{sn: 1, e: 1, copy: &long1}, packFile{sn: 1, e: 2, copy: &long2})
	r.tb.ids = []string{"701"}
	before := libraryHashes(t, r.tv)
	sum, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), []debrid.RowRef{epRow(t, r, s.ID, 1, 1), epRow(t, r, s.ID, 1, 2)})
	if err != nil || sum.Stayed != 2 {
		t.Fatalf("%+v %v", sum, err)
	}
	r.d.WaitCleanup()
	assertLayout(t, before, nil, r.tv)
	if r.tb.count("add") != 1 || len(r.deletedIDs()) != 1 {
		t.Errorf("adds %d, removed %v", r.tb.count("add"), r.deletedIDs())
	}
	var rows int
	_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM debrid_files`).Scan(&rows)
	if rows != 0 {
		t.Errorf("%d TorBox files still recorded", rows)
	}
}

// Films: one with no file is linked from TorBox; a local one is replaced by the release
// under its import name, the local file to the bin.
func TestPickFilm(t *testing.T) {
	t.Run("no file", func(t *testing.T) {
		r := newEquivRig(t)
		cp := bigMedia(2, 100)
		name := heatAlt + "/" + heatAlt + ".mkv"
		r.tb.cache(heatAlt, tbFile(name, cp.size))
		r.tb.ids = []string{"601"}
		before := libraryHashes(t, r.movies, r.tv)
		sum, err := r.c.PickFromTorBox(r.ctx, movieRel(r.movieID, heatAlt), []debrid.RowRef{{Kind: debrid.RowMovie, ID: r.movieID}})
		if err != nil || sum.Linked != 1 {
			t.Fatalf("%+v %v", sum, err)
		}
		has, path, source, _ := r.movieRow(t)
		if has != 1 || source != "debrid" || !debridpath.IsLink(path) {
			t.Errorf("row %d %q %s", has, path, source)
		}
		assertLayout(t, before, nil, r.movies, r.tv)
	})
	t.Run("a local file", func(t *testing.T) {
		r := newEquivRig(t)
		content, cp := bigMedia(1, 100), bigMedia(2, 100)
		p := filepath.Join(r.movies, "Heat (1995)", heatOld+".mkv")
		content.put(t, p)
		if _, err := r.c.db.Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ?, source_release = ? WHERE id = ?`,
			p, fmt.Sprintf(`{"size_bytes": %d}`, content.size), heatOld, r.movieID); err != nil {
			t.Fatal(err)
		}
		name := heatAlt + "/" + heatAlt + ".mkv"
		r.tb.cache(heatAlt, tbFile(name, cp.size))
		r.tb.ids = []string{"601"}
		cp.put(t, filepath.Join(r.mnt.Arrmada, "601", filepath.FromSlash(name)))
		before := libraryHashes(t, r.movies, r.tv)
		sum, err := r.c.PickFromTorBox(r.ctx, movieRel(r.movieID, heatAlt), []debrid.RowRef{{Kind: debrid.RowMovie, ID: r.movieID}})
		if err != nil || sum.Replaced != 1 || sum.FreedBytes != content.size {
			t.Fatalf("%+v %v", sum, err)
		}
		has, path, source, _ := r.movieRow(t)
		if has != 1 || source != "debrid" || path == p || !cp.at(path) || r.binHoldsBig(t, content) != 1 {
			t.Errorf("row %d %q %s", has, path, source)
		}
		assertLayout(t, before, []string{p}, r.movies, r.tv)
	})
}

// Paused: the section answers, read only; picking is refused before anything happens.
// Off: nothing answers.
func TestPickerPausedAndOff(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	r.localEp(t, s.ID, 1, 1, bigMedia(1, 50))
	cp := bigMedia(101, 50)
	r.cachePack(t, lightsPack, "701", packFile{sn: 1, e: 1, copy: &cp})
	if _, err := r.d.SetState(r.ctx, debrid.StatePaused); err != nil {
		t.Fatal(err)
	}
	before := libraryHashes(t, r.tv)
	list, err := r.c.PickerList(r.ctx, []PickerRelease{seriesRel(s.ID, 1, lightsPack)}, 0, nil)
	if err != nil || !list.ReadOnly || len(list.Rows) != 1 {
		t.Fatalf("paused list %+v %v", list, err)
	}
	if _, err := r.c.PickFromTorBox(r.ctx, seriesRel(s.ID, 1, lightsPack), []debrid.RowRef{epRow(t, r, s.ID, 1, 1)}); !errors.Is(err, debrid.ErrNotOn) {
		t.Fatalf("picked while paused: %v", err)
	}
	if _, err := r.d.SetState(r.ctx, debrid.StateOff); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.PickerList(r.ctx, []PickerRelease{seriesRel(s.ID, 1, lightsPack)}, 0, nil); !errors.Is(err, debrid.ErrOff) {
		t.Fatalf("listed while off: %v", err)
	}
	assertLayout(t, before, nil, r.tv)
	if r.tb.count("add") != 0 {
		t.Error("TorBox got an add")
	}
}

// The automatic paths are unchanged: a library check, the search for other releases and
// a TorBox-first grab never touch a file the picker would, and the picker's own listing and
// plan add nothing to TorBox.
func TestPickerReadsOnly(t *testing.T) {
	r := newEquivRig(t)
	s := r.addShow(t)
	r.localEp(t, s.ID, 1, 1, bigMedia(1, 50))
	cp := bigMedia(101, 50)
	r.cachePack(t, lightsPack, "701", packFile{sn: 1, e: 1, copy: &cp})
	before := libraryHashes(t, r.tv)
	for i := 0; i < 2; i++ {
		if _, err := r.c.PickerList(r.ctx, []PickerRelease{seriesRel(s.ID, 1, lightsPack)}, 3, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.c.PickPlanFor(r.ctx, seriesRel(s.ID, 1, lightsPack), nil); err != nil {
			t.Fatal(err)
		}
	}
	assertLayout(t, before, nil, r.tv)
	if r.tb.count("add") != 0 || len(links(t, r.tv)) != 0 {
		t.Error("the listing or the plan added or linked something")
	}
}
