package automation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/download"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/series"
)

// TorBox for requests (debrid.go), against a fake TorBox account and the real movie,
// series, quality and import bookkeeping over a temp store and temp folders. Nothing here
// touches real media; "files" in the TorBox account are names and sizes only.

// tbSettings is the debrid service's settings and key store in memory.
type tbSettings struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *tbSettings) Get(_ context.Context, k, def string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[k]; ok && v != "" {
		return v
	}
	return def
}

func (s *tbSettings) Set(_ context.Context, k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
	return nil
}

type tbKeys struct{ s *tbSettings }

func (k tbKeys) Value(ctx context.Context, id string) string { return k.s.Get(ctx, "apikey:"+id, "") }
func (k tbKeys) Set(ctx context.Context, id, v string) error { return k.s.Set(ctx, "apikey:"+id, v) }
func (k tbKeys) Clear(ctx context.Context, id string) error  { return k.s.Set(ctx, "apikey:"+id, "") }

// tbAccount is a fake TorBox account: what's cached (by hash, with files), what's in the
// account, and every call made.
type tbAccount struct {
	mu       sync.Mutex
	account  debrid.Account
	cached   map[string]debrid.Cached
	items    map[string]debrid.Item
	nextID   int
	ids      []string // ids Add hands out first, in order (then nextID counts up)
	calls    []string
	checkErr error
	addErr   error
	listErr  error // List fails (the keeper, Phase 5)
	noFiles  bool  // items never list their files
	deleted  []string
	panics   bool // Account panics (a bug on the TorBox path)
}

func newTBAccount() *tbAccount {
	return &tbAccount{account: debrid.Account{Plan: 2, PlanName: "Pro", Paid: true, Slots: 10, MaxDownloadBytes: 1 << 40},
		cached: map[string]debrid.Cached{}, items: map[string]debrid.Item{}, nextID: 500}
}

func (a *tbAccount) note(c string) {
	a.mu.Lock()
	a.calls = append(a.calls, c)
	a.mu.Unlock()
}

func (a *tbAccount) count(prefix string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, c := range a.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (a *tbAccount) cache(title string, files ...debrid.CachedFile) string {
	h := hashFor(title)
	var size int64
	for _, f := range files {
		size += f.Size
	}
	a.mu.Lock()
	a.cached[h] = debrid.Cached{Hash: h, Name: title, Size: size, Files: files}
	a.mu.Unlock()
	return h
}

func (a *tbAccount) Account(context.Context) (debrid.Account, error) {
	a.note("account")
	if a.panics {
		panic("boom")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.account, nil
}

func (a *tbAccount) CheckCached(_ context.Context, hashes []string) (map[string]debrid.Cached, error) {
	a.note("check")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.checkErr != nil {
		return nil, a.checkErr
	}
	out := map[string]debrid.Cached{}
	for _, h := range hashes {
		if c, ok := a.cached[h]; ok {
			out[h] = c
		}
	}
	return out, nil
}

func (a *tbAccount) Add(_ context.Context, magnet string) (debrid.Added, error) {
	a.note("add")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.addErr != nil {
		return debrid.Added{}, a.addErr
	}
	h := strings.ToLower(strings.TrimPrefix(magnet, "magnet:?xt=urn:btih:"))
	cd, ok := a.cached[h]
	if !ok {
		return debrid.Added{}, errors.New("not cached")
	}
	var id string
	if len(a.ids) > 0 {
		id, a.ids = a.ids[0], a.ids[1:]
	} else {
		a.nextID++
		id = fmt.Sprint(a.nextID)
	}
	it := debrid.Item{ID: id, Hash: h, Name: cd.Name, Size: cd.Size, State: "cached"}
	for i, f := range cd.Files {
		it.Files = append(it.Files, debrid.File{ID: fmt.Sprint(i), Name: f.Name, Size: f.Size})
	}
	a.items[id] = it
	return debrid.Added{ID: id, Hash: h, Cached: true}, nil
}

func (a *tbAccount) List(context.Context) ([]debrid.Item, error) {
	a.note("list")
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.listErr != nil {
		return nil, a.listErr
	}
	var out []debrid.Item
	for _, it := range a.items {
		out = append(out, it)
	}
	return out, nil
}

func (a *tbAccount) Item(_ context.Context, id string) (debrid.Item, error) {
	a.note("item")
	a.mu.Lock()
	defer a.mu.Unlock()
	it, ok := a.items[id]
	if !ok {
		return debrid.Item{}, errors.New("no such item")
	}
	if a.noFiles {
		it.Files = nil
	}
	return it, nil
}

func (a *tbAccount) Files(ctx context.Context, id string) ([]debrid.File, error) {
	it, err := a.Item(ctx, id)
	return it.Files, err
}

func (a *tbAccount) Link(context.Context, string, string) (debrid.SecretURL, error) {
	a.note("link")
	return debrid.NewSecretURL("https://cdn.example/dl?token=SECRET-TOKEN"), nil
}

func (a *tbAccount) Delete(_ context.Context, id string) error {
	a.note("delete")
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.items, id)
	a.deleted = append(a.deleted, id)
	return nil
}

func (a *tbAccount) torboxCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

// tbRig is a coordinator with movies and series over temp folders, the fake qBittorrent and
// indexer of the stall harness, and a debrid service over the fake account.
type tbRig struct {
	*stallHarness
	tb      *tbAccount
	d       *debrid.Service
	set     *tbSettings
	movies  string
	tv      string
	mnt     debridpath.Roots
	logs    *bytes.Buffer
	movieID int64
}

func newTBRig(t *testing.T, state debrid.State) *tbRig {
	t.Helper()
	h := newStallHarness(t)
	base := t.TempDir()
	r := &tbRig{stallHarness: h, tb: newTBAccount(), set: &tbSettings{m: map[string]string{}},
		movies: filepath.Join(base, "media", "movies"), tv: filepath.Join(base, "media", "tv"),
		mnt: debridpath.Roots{Arrmada: filepath.Join(base, "mnt", "arrmada"), TorBox: filepath.Join(base, "mnt", "torbox")}, logs: &bytes.Buffer{}}
	for _, d := range []string{r.movies, r.tv, r.mnt.Arrmada, r.mnt.TorBox} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(&syncWriter{w: r.logs}, nil))
	h.c.log = log
	// Local grabs here are tens or hundreds of GB on paper; the disk check must not depend
	// on what the test machine has free. A test that wants a full disk overrides this.
	h.c.freeGBFn = func(string) (float64, bool) { return 10000, true }
	h.c.movies = movies.NewService(h.c.db, nil, nil, r.movies, "", nil, log)
	h.c.series = series.NewService(h.c.db, nil, r.tv, log)
	h.c.imp = library.NewImporter(r.tv, log)
	h.c.imp.SetRootFuncs(library.RootFuncs{TV: func() string { return r.tv }})
	r.set.m[debrid.KeyMountArrmada], r.set.m[debrid.KeyMountTorBox] = r.mnt.Arrmada, r.mnt.TorBox
	r.d = &debrid.Service{DB: h.c.db, Settings: r.set, Keys: tbKeys{r.set}, Provider: r.tb, Log: log, CallTimeout: 5 * time.Second}
	t.Cleanup(func() {
		r.d.WaitCleanup()
		debridpath.Clear()
		debridpath.SetUnlinkHook(nil)
	})
	if state != debrid.StateOff {
		r.set.m["apikey:"+debrid.KeyID] = "TB-SECRET-KEY"
		if _, err := r.d.SetState(context.Background(), state); err != nil {
			t.Fatal(err)
		}
	}
	h.c.SetDebrid(r.d)
	r.movieID = h.addMovie(t, 949, "Heat", 1995)
	r.tb.mu.Lock()
	r.tb.calls = nil // the switch's own connection check
	r.tb.mu.Unlock()
	return r
}

// syncWriter makes a log buffer safe for the cleanup goroutines.
type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

const (
	heatUHD = "Heat.1995.2160p.UHD.BluRay.x265-AAA"
	heatHD  = "Heat.1995.1080p.BluRay.x264-BBB"
)

// grabHeat runs the missing-film grab over the two Heat releases (the 2160p one ranks
// first) and answers how many it took.
func (r *tbRig) grabHeat(t *testing.T, extra ...indexer.Release) int {
	t.Helper()
	m, err := r.c.movies.Get(r.ctx, r.movieID)
	if err != nil {
		t.Fatal(err)
	}
	want, err := r.c.movies.VersionRows(r.ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	rels := append([]indexer.Release{
		{Title: heatUHD, Indexer: "Fake", DownloadURL: magnetFor(heatUHD), SizeBytes: 60 << 30},
		{Title: heatHD, Indexer: "Fake", DownloadURL: magnetFor(heatHD), SizeBytes: 12 << 30},
	}, extra...)
	byName := map[string]indexer.Release{}
	var cands []quality.Candidate
	for _, rel := range rels {
		byName[rel.Title] = rel
		cands = append(cands, releaseCandidate(rel))
	}
	return r.c.grabMissing(r.ctx, m, want, byName, cands)
}

func (r *tbRig) qbitAdds() int {
	r.qbit.mu.Lock()
	defer r.qbit.mu.Unlock()
	n := 0
	for _, c := range r.qbit.calls {
		if strings.HasPrefix(c, "add ") {
			n++
		}
	}
	return n
}

func (r *tbRig) movieRow(t *testing.T) (hasFile int, path, source string, fileID int64) {
	t.Helper()
	if err := r.c.db.QueryRow(`SELECT has_file, movie_file_path, source, debrid_file_id FROM movies WHERE id = ?`, r.movieID).
		Scan(&hasFile, &path, &source, &fileID); err != nil {
		t.Fatal(err)
	}
	return
}

func tbFile(name string, size int64) debrid.CachedFile {
	return debrid.CachedFile{Name: name, Size: size}
}

// Prefer cached: the top release isn't cached, the next one that meets the profile is, so
// it's linked at the film's library path and recorded as the film's import at once, with
// no download.
func TestDebridMoviePreferCached(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatHD, tbFile(heatHD+"/"+heatHD+".mkv", 12<<30), tbFile(heatHD+"/sample.mkv", 1<<20), tbFile(heatHD+"/"+heatHD+".nfo", 900))
	if n := r.grabHeat(t); n != 1 {
		t.Fatalf("grabbed %d, want 1", n)
	}
	if r.qbitAdds() != 0 {
		t.Errorf("the download client got %d adds; a cached pick downloads nothing", r.qbitAdds())
	}
	has, path, source, fid := r.movieRow(t)
	if has != 1 || source != "debrid" || fid == 0 || !strings.HasPrefix(path, r.movies) {
		t.Fatalf("film row: has_file=%d path=%q source=%q file=%d", has, path, source, fid)
	}
	target, err := os.Readlink(path)
	if err != nil || target != filepath.Join(r.mnt.Arrmada, r.tb.itemID(heatHD), heatHD, heatHD+".mkv") {
		t.Fatalf("link -> %q (%v)", target, err)
	}
	if strings.Contains(filepath.Base(path), "sample") {
		t.Errorf("linked the sample: %s", path)
	}
	var status string
	var seed int
	if err := r.c.db.QueryRow(`SELECT status, seed_enabled FROM grabs WHERE lower(info_hash) = ?`, hashFor(heatHD)).Scan(&status, &seed); err != nil || status != grabStatusSeeded || seed != 0 {
		t.Errorf("grab row: status=%q seed=%d err=%v; want closed at once", status, seed, err)
	}
	var detail string
	_ = r.c.db.QueryRow(`SELECT detail FROM movie_events WHERE movie_id = ? AND event = 'grabbed'`, r.movieID).Scan(&detail)
	if !strings.HasPrefix(detail, FromTorBox) {
		t.Errorf("history line = %q, want it to start %q", detail, FromTorBox)
	}
	var imp int
	_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM imports WHERE download_hash = ? AND target_path = ?`, hashFor(heatHD), path).Scan(&imp)
	if imp != 1 {
		t.Errorf("imports rows for the pick: %d, want 1", imp)
	}
	if strings.Contains(r.logs.String(), "TB-SECRET-KEY") || strings.Contains(r.logs.String(), "SECRET-TOKEN") {
		t.Errorf("a secret reached the log:\n%s", r.logs.String())
	}
}

func (a *tbAccount) itemID(title string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, it := range a.items {
		if it.Hash == hashFor(title) {
			return id
		}
	}
	return ""
}

// Best only: TorBox only when the release Arrmada would pick anyway is cached. The second
// one being cached doesn't count: the film downloads as before.
func TestDebridMovieBestOnly(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	if err := r.d.SetPolicy(r.ctx, r.c.effectiveProfile(r.ctx, "", quality.MediaMovie), "best"); err != nil {
		t.Fatal(err)
	}
	r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
	r.grabHeat(t)
	if r.qbitAdds() != 1 || r.tb.count("add") != 0 {
		t.Fatalf("qbit adds %d, TorBox adds %d; want the usual download", r.qbitAdds(), r.tb.count("add"))
	}
	// The winner cached: TorBox.
	r2 := newTBRig(t, debrid.StateOn)
	if err := r2.d.SetPolicy(r2.ctx, r2.c.effectiveProfile(r2.ctx, "", quality.MediaMovie), "best"); err != nil {
		t.Fatal(err)
	}
	r2.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
	r2.grabHeat(t)
	if r2.qbitAdds() != 0 || r2.tb.count("add") != 1 {
		t.Fatalf("qbit adds %d, TorBox adds %d; want TorBox", r2.qbitAdds(), r2.tb.count("add"))
	}
}

// Never, keep_local, Paused and Off all grab exactly as before, without asking TorBox
// anything.
func TestDebridMovieNotAsked(t *testing.T) {
	cases := map[string]func(t *testing.T) *tbRig{
		"never": func(t *testing.T) *tbRig {
			r := newTBRig(t, debrid.StateOn)
			if err := r.d.SetPolicy(r.ctx, r.c.effectiveProfile(r.ctx, "", quality.MediaMovie), "never"); err != nil {
				t.Fatal(err)
			}
			return r
		},
		"keep local": func(t *testing.T) *tbRig {
			r := newTBRig(t, debrid.StateOn)
			if err := r.d.SetKeepLocal(r.ctx, debrid.MediaMovie, r.movieID, true); err != nil {
				t.Fatal(err)
			}
			return r
		},
		"paused": func(t *testing.T) *tbRig { return newTBRig(t, debrid.StatePaused) },
		"off":    func(t *testing.T) *tbRig { return newTBRig(t, debrid.StateOff) },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			r := mk(t)
			r.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
			r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
			if n := r.grabHeat(t); n != 1 {
				t.Fatalf("grabbed %d, want 1", n)
			}
			if r.qbitAdds() != 1 {
				t.Errorf("qbit adds %d, want the usual 1", r.qbitAdds())
			}
			if n := r.tb.torboxCalls(); n != 0 {
				t.Errorf("%d TorBox calls, want none: %v", n, r.tb.calls)
			}
			var n int
			_ = r.c.db.QueryRow(`SELECT (SELECT COUNT(*) FROM debrid_items) + (SELECT COUNT(*) FROM movies WHERE source = 'debrid')`).Scan(&n)
			if n != 0 {
				t.Errorf("%d debrid rows written", n)
			}
		})
	}
}

// Any TorBox failure, at any step, ends in the usual download with nothing half done: no
// link without a record, no record without a link, and an item added but never linked
// removed from the account.
func TestDebridMovieFailuresFallBack(t *testing.T) {
	cases := map[string]func(r *tbRig){
		"cache check fails": func(r *tbRig) { r.tb.checkErr = errors.New("TorBox answered 502") },
		"add fails":         func(r *tbRig) { r.tb.addErr = errors.New("TorBox answered 500") },
		"files never listed": func(r *tbRig) {
			r.tb.noFiles = true
		},
		"over the plan's limit": func(r *tbRig) { r.tb.account.MaxDownloadBytes = 200 << 30; r.tb.account.Plan = 3 },
		"cooling down": func(r *tbRig) {
			r.tb.account.CooldownUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		},
		"no video in it": func(r *tbRig) {
			r.tb.cache(heatUHD, tbFile(heatUHD+".nfo", 900))
		},
	}
	restore := debrid.SetFilesWaitForTest(50*time.Millisecond, 10*time.Millisecond)
	defer restore()
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTBRig(t, debrid.StateOn)
			r.tb.cache(heatUHD, tbFile(heatUHD+"/"+heatUHD+".mkv", 250<<30))
			setup(r)
			if n := r.grabHeat(t); n != 1 {
				t.Fatalf("grabbed %d, want 1 (the usual download)", n)
			}
			if r.qbitAdds() != 1 {
				t.Errorf("qbit adds %d, want 1", r.qbitAdds())
			}
			r.d.WaitCleanup()
			has, path, source, fid := r.movieRow(t)
			if has != 0 || path != "" || source != "local" || fid != 0 {
				t.Errorf("film row after a failed pick: has_file=%d path=%q source=%q file=%d", has, path, source, fid)
			}
			assertNoLinks(t, r.movies)
			var files, live int
			_ = r.c.db.QueryRow(`SELECT (SELECT COUNT(*) FROM debrid_files), (SELECT COUNT(*) FROM debrid_items WHERE status NOT IN ('deleting', 'deleted'))`).Scan(&files, &live)
			if files != 0 || live != 0 {
				t.Errorf("debrid_files %d, live items %d after a failed pick", files, live)
			}
			r.tb.mu.Lock()
			left := len(r.tb.items)
			r.tb.mu.Unlock()
			if left != 0 {
				t.Errorf("%d items left in the account; an added, unlinked item must be removed", left)
			}
		})
	}
}

// assertNoLinks fails on any symlink under root.
func assertNoLinks(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink != 0 {
			t.Errorf("a link was left at %s", p)
		}
		return nil
	})
}

// A local file already at the film's path (one no record knows) is never replaced: the
// pick isn't used, the file is left byte for byte, and the film downloads as before.
func TestDebridMovieNeverOverLocalFile(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
	_, target, err := r.c.movies.ImportTarget(r.ctx, r.movieID, 0, heatUHD+".mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("local film"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.grabHeat(t)
	if b, err := os.ReadFile(target); err != nil || string(b) != "local film" {
		t.Fatalf("the local file changed: %q %v", b, err)
	}
	if r.qbitAdds() != 1 || r.tb.count("add") != 0 {
		t.Errorf("qbit adds %d, TorBox adds %d; want the usual download and nothing added", r.qbitAdds(), r.tb.count("add"))
	}
}

// A hash comes from the .torrent when the link isn't a magnet and the indexer gave none.
func TestDebridHashFromTorrentFile(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	torrent := []byte("d4:infod6:lengthi1e4:name4:heat12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee")
	h, err := hashOfTorrent(torrent)
	if err != nil {
		t.Fatal(err)
	}
	fetched := 0
	r.c.fetchRelease = func(_ context.Context, _, url string) (indexer.FetchResult, error) {
		fetched++
		return indexer.FetchResult{File: torrent}, nil
	}
	fetches := 3
	got := r.c.debridHash(r.ctx, indexer.Release{Title: "x", Indexer: "Fake", DownloadURL: "http://tracker/dl/1"}, &fetches)
	if got != h || fetched != 1 || fetches != 2 {
		t.Errorf("hash %q (want %q), fetched %d, budget left %d", got, h, fetched, fetches)
	}
	// The indexer's own field is used without a fetch; a usenet release never has one.
	if got := r.c.debridHash(r.ctx, indexer.Release{InfoHash: strings.ToUpper(h), DownloadURL: "http://x"}, &fetches); got != h || fetched != 1 {
		t.Errorf("infohash field: %q, fetched %d", got, fetched)
	}
	if got := r.c.debridHash(r.ctx, indexer.Release{Transport: indexer.TransportUsenet, InfoHash: h}, &fetches); got != "" {
		t.Errorf("usenet release got hash %q", got)
	}
	none := 0
	if got := r.c.debridHash(r.ctx, indexer.Release{DownloadURL: "http://tracker/dl/2"}, &none); got != "" || fetched != 1 {
		t.Errorf("past the fetch budget: %q, fetched %d", got, fetched)
	}
}

func hashOfTorrent(b []byte) (string, error) {
	return download.InfoHashFromFile(b)
}

// LinkFile refusing a TorBox item Arrmada is removing (ErrItemRemoved) adds the torrent
// again and links the new item.
func TestDebridMovieReaddsARemovedItem(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
	// TorBox hands out id 777, which Arrmada is in the middle of removing, then 778.
	if _, err := r.c.db.Exec(`INSERT INTO debrid_items (provider, remote_id, info_hash, status) VALUES ('torbox', '777', 'x', 'deleting')`); err != nil {
		t.Fatal(err)
	}
	r.tb.ids = []string{"777", "778"}
	if n := r.grabHeat(t); n != 1 || r.qbitAdds() != 0 {
		t.Fatalf("grabbed %d, qbit adds %d", n, r.qbitAdds())
	}
	_, path, source, _ := r.movieRow(t)
	target, _ := os.Readlink(path)
	if source != "debrid" || !strings.Contains(target, string(filepath.Separator)+"778"+string(filepath.Separator)) {
		t.Errorf("linked %q (source %s), want the re-added item 778", target, source)
	}
}

// An upgrade: a film served from TorBox takes a cached upgrade from TorBox (the old link
// goes, nothing local is touched); a film whose file is local never does, whatever is
// cached.
func TestDebridMovieUpgrade(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
	r.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
	// Served from TorBox now: the 1080p.
	if err := r.d.SetPolicy(r.ctx, r.c.effectiveProfile(r.ctx, "", quality.MediaMovie), "best"); err != nil {
		t.Fatal(err)
	}
	m, _ := r.c.movies.Get(r.ctx, r.movieID)
	vs, _ := r.c.movies.VersionRows(r.ctx, r.movieID)
	profile := r.c.effectiveProfile(r.ctx, vs[0].QualityProfile, quality.MediaMovie)
	if _, ok := r.c.debridMovieFrom(r.ctx, m, vs[0], profile, debrid.PolicyBest, []indexer.Release{{Title: heatHD, Indexer: "Fake", DownloadURL: magnetFor(heatHD)}}, nil); !ok {
		t.Fatal("the first TorBox import failed")
	}
	_, oldPath, _, oldFile := r.movieRow(t)
	vs, _ = r.c.movies.VersionRows(r.ctx, r.movieID)
	if !r.c.debridMovieUpgrade(r.ctx, m, vs[0], profile, indexer.Release{Title: heatUHD, Indexer: "Fake", DownloadURL: magnetFor(heatUHD)}) {
		t.Fatal("a TorBox-served film's cached upgrade wasn't taken from TorBox")
	}
	r.d.WaitCleanup()
	has, newPath, source, newFile := r.movieRow(t)
	if has != 1 || source != "debrid" || newFile == oldFile || newPath == oldPath {
		t.Fatalf("after the upgrade: has=%d path=%q source=%q file=%d (was %d)", has, newPath, source, newFile, oldFile)
	}
	if _, err := os.Lstat(oldPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the old link is still there: %v", err)
	}
	if !debridpath.IsLink(newPath) {
		t.Errorf("the new file isn't a TorBox link")
	}

	// A local file: never.
	r2 := newTBRig(t, debrid.StateOn)
	r2.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
	local := filepath.Join(r2.movies, "Heat (1995)", "Heat (1995) 1080p.mkv")
	sparse(t, local, 1<<20)
	if _, err := r2.c.db.Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, source_release = ? WHERE id = ?`, local, heatHD, r2.movieID); err != nil {
		t.Fatal(err)
	}
	m2, _ := r2.c.movies.Get(r2.ctx, r2.movieID)
	vs2, _ := r2.c.movies.VersionRows(r2.ctx, r2.movieID)
	profile = r2.c.effectiveProfile(r2.ctx, vs2[0].QualityProfile, quality.MediaMovie)
	if r2.c.debridMovieUpgrade(r2.ctx, m2, vs2[0], profile, indexer.Release{Title: heatUHD, Indexer: "Fake", DownloadURL: magnetFor(heatUHD)}) {
		t.Fatal("a local file's upgrade went to TorBox")
	}
	if r2.tb.torboxCalls() != 0 {
		t.Errorf("TorBox was asked about a local file's upgrade: %v", r2.tb.calls)
	}
	if fi, err := os.Stat(local); err != nil || fi.Size() != 1<<20 {
		t.Errorf("the local file changed: %v", err)
	}
	// And the missing-film path doesn't either, even asked directly.
	if _, ok := r2.c.debridMovieFrom(r2.ctx, m2, vs2[0], profile, debrid.PolicyPrefer, []indexer.Release{{Title: heatUHD, Indexer: "Fake", DownloadURL: magnetFor(heatUHD)}}, nil); ok {
		t.Fatal("a track with a local file was linked over")
	}
}

// ---- Series ----

// addShow adds a show with one finished season of four episodes.
func (r *tbRig) addShow(t *testing.T) series.Series {
	t.Helper()
	repo := series.NewRepo(r.c.db)
	s, err := repo.Create(r.ctx, series.Series{TMDBID: 1399, Title: "Lights", Year: 2019, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	season := series.Season{SeasonNumber: 1, Monitored: true}
	for e := 1; e <= 4; e++ {
		season.Episodes = append(season.Episodes, series.Episode{SeasonNumber: 1, EpisodeNumber: e,
			AirDate: time.Date(2019, 1, 7*e, 0, 0, 0, 0, time.UTC).Format("2006-01-02"), Monitored: true})
	}
	if err := repo.InsertSeasons(r.ctx, s.ID, []series.Season{season}); err != nil {
		t.Fatal(err)
	}
	got, err := r.c.series.Get(r.ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const lightsPack = "Lights.S01.1080p.WEB-DL.x264-GRP"

func lightsFiles() []debrid.CachedFile {
	var out []debrid.CachedFile
	for e := 1; e <= 4; e++ {
		out = append(out, debrid.CachedFile{Name: fmt.Sprintf("%s/Lights.S01E%02d.1080p.WEB-DL.x264-GRP.mkv", lightsPack, e), Size: 2 << 30})
	}
	return append(out, debrid.CachedFile{Name: lightsPack + "/Lights.S01E01.1080p.WEB-DL.x264-GRP.srt", Size: 50 << 10})
}

func (r *tbRig) episodes(t *testing.T, seriesID int64) map[int][3]string {
	t.Helper()
	rows, err := r.c.db.Query(`SELECT episode_number, has_file, file_path, source FROM episodes WHERE series_id = ? ORDER BY episode_number`, seriesID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int][3]string{}
	for rows.Next() {
		var e, has int
		var p, src string
		if err := rows.Scan(&e, &has, &p, &src); err != nil {
			t.Fatal(err)
		}
		out[e] = [3]string{fmt.Sprint(has), p, src}
	}
	return out
}

// A cached season pack: each episode linked at its own library path and recorded, no
// download. Subtitles aren't linked (a link is recorded per episode only).
func TestDebridSeasonPack(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	s := r.addShow(t)
	r.tb.cache(lightsPack, lightsFiles()...)
	n, _ := r.c.grabSeriesFrom(r.ctx, s, []indexer.Release{{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack), SizeBytes: 8 << 30}})
	if n != 1 || r.qbitAdds() != 0 {
		t.Fatalf("grabbed %d, qbit adds %d", n, r.qbitAdds())
	}
	eps := r.episodes(t, s.ID)
	for e := 1; e <= 4; e++ {
		got := eps[e]
		if got[0] != "1" || got[2] != "debrid" || !strings.HasPrefix(got[1], r.tv) || !debridpath.IsLink(got[1]) {
			t.Errorf("E%02d: %v", e, got)
		}
		if !strings.Contains(filepath.Base(got[1]), fmt.Sprintf("S01E%02d", e)) {
			t.Errorf("E%02d named %q", e, filepath.Base(got[1]))
		}
	}
	_ = filepath.WalkDir(r.tv, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".srt") {
			t.Errorf("a subtitle was linked: %s", p)
		}
		return nil
	})
	var status string
	_ = r.c.db.QueryRow(`SELECT status FROM grabs WHERE lower(info_hash) = ?`, hashFor(lightsPack)).Scan(&status)
	if status != grabStatusSeeded {
		t.Errorf("grab status %q", status)
	}
}

// Shows take only whole seasons from TorBox: a single episode's release is never offered,
// even cached, and downloads as before.
func TestDebridEpisodeReleaseNeverTorBox(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	s := r.addShow(t)
	ep := "Lights.S01E02.1080p.WEB-DL.x264-GRP"
	r.tb.cache(ep, debrid.CachedFile{Name: ep + ".mkv", Size: 2 << 30})
	r.c.grabSeriesLimited(r.ctx, s, []indexer.Release{{Title: ep, Indexer: "Fake", DownloadURL: magnetFor(ep), SizeBytes: 2 << 30}},
		[]epKey{{season: 1, episode: 2}})
	if r.tb.torboxCalls() != 0 {
		t.Errorf("TorBox was asked about an episode release: %v", r.tb.calls)
	}
	if r.qbitAdds() != 1 {
		t.Errorf("qbit adds %d, want 1", r.qbitAdds())
	}
}

// A season where an episode the pack would upgrade has a local file: the whole pack
// downloads locally (today's flow), and the local file is left exactly as it was.
func TestDebridSeasonWithLocalUpgradeGoesLocal(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	s := r.addShow(t)
	local := filepath.Join(r.tv, "Lights (2019)", "Season 01", "Lights - S01E01 - 480p.mkv")
	sparse(t, local, 1<<20)
	if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ?, source_release = ? WHERE series_id = ? AND episode_number = 1`,
		local, 1<<20, "Lights.S01E01.480p.HDTV.x264-OLD", s.ID); err != nil {
		t.Fatal(err)
	}
	s, _ = r.c.series.Get(r.ctx, s.ID)
	r.tb.cache(lightsPack, lightsFiles()...)
	plan, err := r.c.planSeason(r.ctx, s, lightsPack, cachedFiles(r.tb.cached[hashFor(lightsPack)]))
	if !errors.Is(err, errNotForTorBox) || !strings.Contains(err.Error(), "local file") {
		t.Fatalf("plan = %+v, %v; want it refused (a local file's upgrade downloads locally)", plan, err)
	}
	if fi, err := os.Lstat(local); err != nil || fi.Size() != 1<<20 || fi.Mode()&fs.ModeSymlink != 0 {
		t.Errorf("the local file changed: %v", err)
	}
	if _, ok := r.c.debridSeason(r.ctx, s, r.c.effectiveProfile(r.ctx, s.QualityProfile, quality.MediaSeries),
		indexer.Release{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack)}, nil, true); ok {
		t.Fatal("the upgrade went to TorBox over a local file")
	}
	if r.tb.count("add") != 0 {
		t.Errorf("TorBox adds %d, want 0", r.tb.count("add"))
	}
}

// A season pack over the plan's per-download limit downloads locally.
func TestDebridSeasonOverLimit(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.account = debrid.Account{Plan: 3, PlanName: "Standard", Paid: true, MaxDownloadBytes: 200 << 30}
	s := r.addShow(t)
	r.tb.cache(lightsPack, lightsFiles()...)
	n, _ := r.c.grabSeriesFrom(r.ctx, s, []indexer.Release{{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack), SizeBytes: 250 << 30}})
	if n != 1 || r.qbitAdds() != 1 || r.tb.count("add") != 0 {
		t.Fatalf("grabbed %d, qbit adds %d, TorBox adds %d", n, r.qbitAdds(), r.tb.count("add"))
	}
}

// A local episode the pack doesn't beat stays as it is, and the pack still serves the
// season's missing episodes from TorBox.
func TestDebridSeasonKeepsABetterLocalEpisode(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	s := r.addShow(t)
	local := filepath.Join(r.tv, "Lights (2019)", "Season 01", "Lights - S01E01 - 2160p.mkv")
	sparse(t, local, 1<<20)
	if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ?, source_release = ? WHERE series_id = ? AND episode_number = 1`,
		local, 1<<20, "Lights.S01E01.2160p.UHD.BluRay.x265-BEST", s.ID); err != nil {
		t.Fatal(err)
	}
	s, _ = r.c.series.Get(r.ctx, s.ID)
	r.tb.cache(lightsPack, lightsFiles()...)
	n, _ := r.c.grabSeriesFrom(r.ctx, s, []indexer.Release{{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack), SizeBytes: 8 << 30}})
	if n != 1 || r.qbitAdds() != 0 {
		t.Fatalf("grabbed %d, qbit adds %d", n, r.qbitAdds())
	}
	eps := r.episodes(t, s.ID)
	if eps[1] != [3]string{"1", local, "local"} {
		t.Errorf("E01 changed: %v", eps[1])
	}
	if fi, err := os.Lstat(local); err != nil || !fi.Mode().IsRegular() || fi.Size() != 1<<20 {
		t.Errorf("the local file changed: %v", err)
	}
	for e := 2; e <= 4; e++ {
		if eps[e][2] != "debrid" {
			t.Errorf("E%02d: %v", e, eps[e])
		}
	}
}

// failRecords makes the film's import record fail (MarkImported writes the path).
func (r *tbRig) failRecords(t *testing.T) {
	t.Helper()
	if _, err := r.c.db.Exec(`CREATE TRIGGER tb_fail BEFORE UPDATE OF movie_file_path ON movies BEGIN SELECT RAISE(ABORT, 'record failed'); END`); err != nil {
		t.Fatal(err)
	}
}

// The record fails after the link was made: everything is put back. An item Arrmada
// added is removed from the account; one that was already there stays.
func TestDebridRecordFailsUndoes(t *testing.T) {
	for _, reused := range []bool{false, true} {
		t.Run(fmt.Sprintf("reused=%v", reused), func(t *testing.T) {
			r := newTBRig(t, debrid.StateOn)
			h := r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
			if reused {
				r.tb.items["300"] = debrid.Item{ID: "300", Hash: h, Name: heatHD, State: "cached",
					Files: []debrid.File{{ID: "0", Name: heatHD + ".mkv", Size: 12 << 30}}}
			}
			r.failRecords(t)
			if n := r.grabHeat(t); n != 1 || r.qbitAdds() != 1 {
				t.Fatalf("grabbed %d, qbit adds %d; want the usual download", n, r.qbitAdds())
			}
			r.d.WaitCleanup()
			has, path, source, fid := r.movieRow(t)
			if has != 0 || path != "" || source != "local" || fid != 0 {
				t.Errorf("film row: %d %q %s %d", has, path, source, fid)
			}
			assertNoLinks(t, r.movies)
			r.tb.mu.Lock()
			_, still := r.tb.items["300"]
			deleted := append([]string(nil), r.tb.deleted...)
			left := len(r.tb.items)
			r.tb.mu.Unlock()
			if reused {
				if !still || len(deleted) != 0 {
					t.Errorf("an item Arrmada didn't add was removed: still=%v deleted=%v", still, deleted)
				}
			} else if left != 0 || len(deleted) != 1 {
				t.Errorf("the added item stayed: %d left, deleted %v", left, deleted)
			}
		})
	}
}

// A relink over the film's TorBox link whose record then fails points the link back at
// the file it served, and the film keeps that record.
func TestDebridRelinkRecordFailsRestores(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
	other := "Heat.1995.1080p.BluRay.x264-CCC"
	r.tb.cache(other, tbFile(heatHD+".mkv", 12<<30)) // the same file name: the same library path
	m, _ := r.c.movies.Get(r.ctx, r.movieID)
	vs, _ := r.c.movies.VersionRows(r.ctx, r.movieID)
	profile := r.c.effectiveProfile(r.ctx, vs[0].QualityProfile, quality.MediaMovie)
	if _, ok := r.c.debridMovieFrom(r.ctx, m, vs[0], profile, debrid.PolicyBest, []indexer.Release{{Title: heatHD, Indexer: "Fake", DownloadURL: magnetFor(heatHD)}}, nil); !ok {
		t.Fatal("first import")
	}
	_, path, _, oldFile := r.movieRow(t)
	oldTarget, _ := os.Readlink(path)
	r.failRecords(t)
	vs, _ = r.c.movies.VersionRows(r.ctx, r.movieID)
	if _, ok := r.c.debridMovieFrom(r.ctx, m, vs[0], profile, debrid.PolicyBest, []indexer.Release{{Title: other, Indexer: "Fake", DownloadURL: magnetFor(other)}}, nil); ok {
		t.Fatal("a failed record was taken")
	}
	r.d.WaitCleanup()
	if got, _ := os.Readlink(path); got != oldTarget {
		t.Errorf("link -> %q, want it back at %q", got, oldTarget)
	}
	has, p2, source, fid := r.movieRow(t)
	if has != 1 || p2 != path || source != "debrid" || fid != oldFile {
		t.Errorf("film row: %d %q %s %d, want the old file %d", has, p2, source, fid, oldFile)
	}
}

// Two tracks of one film never take the same cached release in one pass.
func TestDebridTwoTracksDontShareARelease(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	if _, err := r.c.db.Exec(`INSERT INTO movie_versions (id, movie_id, label, monitored) VALUES (5, ?, 'Second', 1)`, r.movieID); err != nil {
		t.Fatal(err)
	}
	r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
	r.grabHeat(t)
	if r.tb.count("add") != 1 {
		t.Errorf("TorBox adds %d, want 1", r.tb.count("add"))
	}
	var n int
	_ = r.c.db.QueryRow(`SELECT (SELECT COUNT(*) FROM movies WHERE source = 'debrid') + (SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid')`).Scan(&n)
	if n != 1 {
		t.Errorf("%d tracks served by the one release", n)
	}
}

// A track that's gone by the time the pick is recorded is refused, never routed to
// another track by resolution.
func TestDebridVanishedTrackRefused(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
	m, _ := r.c.movies.Get(r.ctx, r.movieID)
	gone := movies.Version{ID: 999, Label: "Gone", Monitored: true}
	profile := r.c.effectiveProfile(r.ctx, "", quality.MediaMovie)
	if _, ok := r.c.debridMovieFrom(r.ctx, m, gone, profile, debrid.PolicyBest, []indexer.Release{{Title: heatHD, Indexer: "Fake", DownloadURL: magnetFor(heatHD)}}, nil); ok {
		t.Fatal("a pick for a track that's gone was recorded")
	}
	r.d.WaitCleanup()
	has, _, source, _ := r.movieRow(t)
	if has != 0 || source != "local" {
		t.Errorf("the default track took it: %d %s", has, source)
	}
	assertNoLinks(t, r.movies)
}

// A panic on the TorBox path is the usual download, not a crash.
func TestDebridPanicFallsBack(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
	r.tb.panics = true
	if n := r.grabHeat(t); n != 1 || r.qbitAdds() != 1 {
		t.Fatalf("grabbed %d, qbit adds %d", n, r.qbitAdds())
	}
}

// A season-pack upgrade of episodes served from TorBox is taken from TorBox before the
// free-space check: a full disk doesn't stop a link swap.
func TestDebridSeriesUpgradeBeforeDiskCheck(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	createDefault(t, r.c.quality, quality.StoredProfile{MediaType: quality.MediaSeries, Name: "Upgrading TV", UpgradesEnabled: true})
	s := r.addShow(t)
	old := "Lights.S01.720p.HDTV.x264-OLD"
	var files []debrid.CachedFile
	for e := 1; e <= 4; e++ {
		files = append(files, debrid.CachedFile{Name: fmt.Sprintf("%s/Lights.S01E%02d.720p.HDTV.x264-OLD.mkv", old, e), Size: 1 << 30})
	}
	r.tb.cache(old, files...)
	if n, _ := r.c.grabSeriesFrom(r.ctx, s, []indexer.Release{{Title: old, Indexer: "Fake", DownloadURL: magnetFor(old), SizeBytes: 4 << 30}}); n != 1 {
		t.Fatalf("first season: %d", n)
	}
	r.tb.cache(lightsPack, lightsFiles()...)
	r.ix.offer(lightsPack)
	r.c.freeGBFn = func(string) (float64, bool) { return 0, true } // a full disk
	if err := r.c.upgradeSeries(r.ctx, s.ID, nil); err != nil {
		t.Fatal(err)
	}
	if r.qbitAdds() != 0 || r.tb.count("add") != 2 {
		t.Fatalf("qbit adds %d, TorBox adds %d; want the upgrade from TorBox", r.qbitAdds(), r.tb.count("add"))
	}
	for e, ep := range r.episodes(t, s.ID) {
		if ep[2] != "debrid" || !strings.Contains(ep[1], "1080p") {
			t.Errorf("E%02d after the upgrade: %v", e, ep)
		}
	}
}

// A panic part way through a film's pick: before the record, the link is taken back and
// the added item removed, and the film downloads as usual; after it, the film counts as
// served from TorBox and isn't grabbed a second time.
func TestDebridPanicPartWay(t *testing.T) {
	for _, step := range []string{"acquired", "film-linked", "film-recorded"} {
		t.Run(step, func(t *testing.T) {
			r := newTBRig(t, debrid.StateOn)
			r.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
			debridStepHook = func(s string) {
				if s == step {
					panic("boom at " + s)
				}
			}
			t.Cleanup(func() { debridStepHook = nil })
			if n := r.grabHeat(t); n != 1 {
				t.Fatalf("grabbed %d, want 1", n)
			}
			r.d.WaitCleanup()
			has, _, source, _ := r.movieRow(t)
			r.tb.mu.Lock()
			left := len(r.tb.items)
			r.tb.mu.Unlock()
			if step == "film-recorded" {
				if r.qbitAdds() != 0 || has != 1 || source != "debrid" || left != 1 {
					t.Errorf("after the record: qbit %d, has %d, source %s, items %d; want served from TorBox once", r.qbitAdds(), has, source, left)
				}
				return
			}
			if r.qbitAdds() != 1 || has != 0 || source != "local" || left != 0 {
				t.Errorf("before the record: qbit %d, has %d, source %s, items %d; want the usual download and nothing left", r.qbitAdds(), has, source, left)
			}
			assertNoLinks(t, r.movies)
		})
	}
}

// Two tracks never take the same torrent, even listed under two links.
func TestDebridTwoTracksDedupeByHash(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	if _, err := r.c.db.Exec(`INSERT INTO movie_versions (id, movie_id, label, monitored) VALUES (5, ?, 'Second', 1)`, r.movieID); err != nil {
		t.Fatal(err)
	}
	r.tb.cache(heatHD, tbFile(heatHD+".mkv", 12<<30))
	dup := "Heat.1995.1080p.BluRay.x264-BBB.PROPER"
	r.grabHeat(t, indexer.Release{Title: dup, Indexer: "Fake", DownloadURL: magnetFor(heatHD) + "&dn=dup", SizeBytes: 12 << 30})
	var n int
	_ = r.c.db.QueryRow(`SELECT (SELECT COUNT(*) FROM movies WHERE source = 'debrid') + (SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid')`).Scan(&n)
	if n != 1 {
		t.Errorf("%d tracks served by one torrent", n)
	}
}

// Episodes linked at one path where one record failed: with the link staying on the new
// file, a row whose recorded file is at that path keeps the new record (it matches the
// link); a row recorded elsewhere gets its old record back.
func TestDebridSeasonFailedRowsMatchTheLink(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	s := r.addShow(t)
	ctx := r.ctx
	ids := map[int]int64{}
	for e := 1; e <= 3; e++ {
		id, err := r.c.episodeRowID(ctx, s.ID, 1, e)
		if err != nil {
			t.Fatal(err)
		}
		ids[e] = id
	}
	target := filepath.Join(r.tv, "Lights (2019)", "Season 01", "Lights - S01E01-E03.mkv")
	oldItem := debrid.Item{ID: "41", Hash: hashFor("old"), Name: "old"}
	oldFile := debrid.File{ID: "1", Name: "old/e.mkv", Size: 10}
	newItem := debrid.Item{ID: "42", Hash: hashFor("new"), Name: "new"}
	newFile := debrid.File{ID: "1", Name: "new/e.mkv", Size: 20}
	// E01 and E02 were served by the old file at this path; E03 was missing.
	for _, e := range []int{1, 2} {
		res, err := r.d.LinkFile(ctx, debrid.LinkRequest{Kind: debrid.RowEpisode, ID: ids[e], LibraryPath: target, Item: oldItem, File: oldFile})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ? WHERE id = ?`, target, ids[e]); err != nil {
			t.Fatal(err)
		}
		_ = res
	}
	var done []linkedEpisode
	for _, e := range []int{1, 2, 3} {
		res, err := r.d.LinkFile(ctx, debrid.LinkRequest{Kind: debrid.RowEpisode, ID: ids[e], LibraryPath: target, Item: newItem, File: newFile})
		if err != nil {
			t.Fatal(err)
		}
		done = append(done, linkedEpisode{ref: series.EpisodeRef{Season: 1, Episode: e}, id: ids[e], link: res})
	}
	// E01 was recorded; E02 and E03 failed.
	r.c.undoSeasonRows(ctx, target, done[1:], done, true)
	r.d.WaitCleanup()
	var newFID int64
	_ = r.c.db.QueryRow(`SELECT debrid_file_id FROM episodes WHERE id = ?`, ids[1]).Scan(&newFID)
	var src2, src3 string
	var f2, f3 int64
	_ = r.c.db.QueryRow(`SELECT source, debrid_file_id FROM episodes WHERE id = ?`, ids[2]).Scan(&src2, &f2)
	_ = r.c.db.QueryRow(`SELECT source, debrid_file_id FROM episodes WHERE id = ?`, ids[3]).Scan(&src3, &f3)
	if src2 != "debrid" || f2 != newFID {
		t.Errorf("E02 (recorded at the path): %s %d, want the new file %d, as the link is", src2, f2, newFID)
	}
	if src3 != "local" || f3 != 0 {
		t.Errorf("E03 (recorded nowhere): %s %d, want local", src3, f3)
	}
	if got, _ := os.Readlink(target); !strings.Contains(got, string(filepath.Separator)+"42"+string(filepath.Separator)) {
		t.Errorf("link -> %q, want the new item", got)
	}
}

// A panic while a season's files are being linked. On the first file (nothing recorded
// yet): its link is taken back, the episodes stay as they were, the added item is removed,
// and the season downloads as usual. On the second (the first episode recorded): that one
// stays served from TorBox, the second's link is taken back and its row left as it was,
// and the pack isn't grabbed a second time.
func TestDebridSeasonPanicPartWay(t *testing.T) {
	for _, at := range []int{1, 2} {
		t.Run(fmt.Sprint("file ", at), func(t *testing.T) {
			r := newTBRig(t, debrid.StateOn)
			s := r.addShow(t)
			r.tb.cache(lightsPack, lightsFiles()...)
			calls := 0
			debridStepHook = func(step string) {
				if step == "season-linked" {
					if calls++; calls == at {
						panic("boom while linking the season")
					}
				}
			}
			t.Cleanup(func() { debridStepHook = nil })
			n, _ := r.c.grabSeriesFrom(r.ctx, s, []indexer.Release{{Title: lightsPack, Indexer: "Fake", DownloadURL: magnetFor(lightsPack), SizeBytes: 8 << 30}})
			r.d.WaitCleanup()
			r.tb.mu.Lock()
			left := len(r.tb.items)
			r.tb.mu.Unlock()
			eps := r.episodes(t, s.ID)
			if at == 1 {
				if n != 1 || r.qbitAdds() != 1 || left != 0 {
					t.Fatalf("grabbed %d, qbit adds %d, items %d; want the usual download and nothing left", n, r.qbitAdds(), left)
				}
				for e, got := range eps {
					if got[0] != "0" || got[2] != "local" {
						t.Errorf("E%02d: %v, want as it was", e, got)
					}
				}
				assertNoLinks(t, r.tv)
				var files int
				_ = r.c.db.QueryRow(`SELECT COUNT(*) FROM debrid_files`).Scan(&files)
				if files != 0 {
					t.Errorf("%d TorBox files still recorded", files)
				}
				return
			}
			if n != 1 || r.qbitAdds() != 0 || left != 1 {
				t.Fatalf("grabbed %d, qbit adds %d, items %d; want served from TorBox once", n, r.qbitAdds(), left)
			}
			if got := eps[1]; got[0] != "1" || got[2] != "debrid" || !debridpath.IsLink(got[1]) {
				t.Errorf("E01: %v, want served from TorBox", got)
			}
			for e := 2; e <= 4; e++ {
				if got := eps[e]; got[0] != "0" || got[2] != "local" {
					t.Errorf("E%02d: %v, want as it was", e, got)
				}
			}
			links := 0
			_ = filepath.WalkDir(r.tv, func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.Type()&fs.ModeSymlink != 0 {
					links++
				}
				return nil
			})
			if links != 1 {
				t.Errorf("%d links in the library, want E01's only", links)
			}
		})
	}
}

// A panic right after linking re-added a torrent (ErrItemRemoved): the pick knows of the
// new item already, so it's removed, and the film downloads as usual.
func TestDebridPanicAfterReadd(t *testing.T) {
	r := newTBRig(t, debrid.StateOn)
	r.tb.cache(heatUHD, tbFile(heatUHD+".mkv", 60<<30))
	if _, err := r.c.db.Exec(`INSERT INTO debrid_items (provider, remote_id, info_hash, status) VALUES ('torbox', '777', 'x', 'deleting')`); err != nil {
		t.Fatal(err)
	}
	r.tb.ids = []string{"777", "778"}
	debridStepHook = func(step string) {
		if step == "readded" {
			panic("boom after the re-add")
		}
	}
	t.Cleanup(func() { debridStepHook = nil })
	if n := r.grabHeat(t); n != 1 || r.qbitAdds() != 1 {
		t.Fatalf("grabbed %d, qbit adds %d; want the usual download", n, r.qbitAdds())
	}
	r.d.WaitCleanup()
	r.tb.mu.Lock()
	deleted := append([]string(nil), r.tb.deleted...)
	r.tb.mu.Unlock()
	found := false
	for _, id := range deleted {
		found = found || id == "778"
	}
	if !found {
		t.Errorf("the re-added item 778 stayed in the account (deleted %v)", deleted)
	}
}
