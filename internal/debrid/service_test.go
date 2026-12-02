package debrid

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/scheduler"
	"github.com/tristenlammi/arrmada/internal/store"
)

// memSettings is the settings table in memory.
type memSettings struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *memSettings) Get(_ context.Context, k, def string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[k]; ok && v != "" {
		return v
	}
	return def
}

func (s *memSettings) Set(_ context.Context, k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
	return nil
}

func (s *memSettings) Value(ctx context.Context, id string) string {
	return s.Get(ctx, "apikey:"+id, "")
}
func (s *memSettings) Clear(ctx context.Context, id string) error {
	return s.Set(ctx, "apikey:"+id, "")
}

type memKeys struct{ *memSettings }

func (k memKeys) Set(ctx context.Context, id, v string) error {
	return k.memSettings.Set(ctx, "apikey:"+id, v)
}

// fakeProvider answers from fixed data and counts calls.
type fakeProvider struct {
	mu       sync.Mutex
	account  Account
	accErr   error
	cached   map[string]Cached
	cacheErr error
	calls    int
	asked    [][]string
}

func (p *fakeProvider) Account(context.Context) (Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.account, p.accErr
}

func (p *fakeProvider) CheckCached(_ context.Context, hashes []string) (map[string]Cached, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.asked = append(p.asked, hashes)
	if p.cacheErr != nil {
		return nil, p.cacheErr
	}
	out := map[string]Cached{}
	for _, h := range hashes {
		if c, ok := p.cached[h]; ok {
			out[h] = c
		}
	}
	return out, nil
}

func (p *fakeProvider) Add(context.Context, string) (Added, error)    { panic("not used in Phase 1") }
func (p *fakeProvider) List(context.Context) ([]Item, error)          { panic("not used in Phase 1") }
func (p *fakeProvider) Files(context.Context, string) ([]File, error) { panic("not used in Phase 1") }
func (p *fakeProvider) Link(context.Context, string, string) (SecretURL, error) {
	panic("not used in Phase 1")
}
func (p *fakeProvider) Delete(context.Context, string) error { panic("not used in Phase 1") }

func (p *fakeProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func newService(t *testing.T) (*Service, *fakeProvider, *sql.DB, *memSettings) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	set := &memSettings{m: map[string]string{}}
	p := &fakeProvider{account: Account{Plan: 3, PlanName: "Standard", Paid: true, Slots: 5}, cached: map[string]Cached{}}
	s := &Service{
		DB: st.DB(), Settings: set, Keys: memKeys{set}, Provider: p,
		ForKey: func(key string) Provider {
			if key == "good" {
				return p
			}
			return &fakeProvider{accErr: errors.New("TorBox didn't accept the API key")}
		},
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
	}
	return s, p, st.DB(), set
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func h(c byte) string { return strings.Repeat(string(c), 40) }

func TestOffDoesNothing(t *testing.T) {
	ctx := context.Background()
	s, p, db, set := newService(t)
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path) VALUES (1, 1, 'A', 1, '/m/A.mkv')`)
	exec(t, db, `INSERT INTO imports (download_hash, source_path, target_path) VALUES (?, '/dl/A', '/m/A.mkv')`, h('a'))
	if s.State(ctx) != StateOff || s.Active(ctx) {
		t.Fatalf("default state = %s", s.State(ctx))
	}
	if _, err := s.Sweep(ctx, Scope{}); !errors.Is(err, ErrOff) {
		t.Errorf("Sweep while off: %v", err)
	}
	if err := s.SweepIfDue(ctx); err != nil {
		t.Errorf("SweepIfDue while off: %v", err)
	}
	for name, fn := range map[string]func() error{
		"MovieLibrary":  func() error { _, err := s.MovieLibrary(ctx); return err },
		"SeriesLibrary": func() error { _, err := s.SeriesLibrary(ctx); return err },
		"MovieFiles":    func() error { _, err := s.MovieFiles(ctx, 1); return err },
		"SeriesFiles":   func() error { _, err := s.SeriesFiles(ctx, 1); return err },
		"CheckMovie":    func() error { _, err := s.CheckMovie(ctx, 1); return err },
		"CheckSeries":   func() error { _, err := s.CheckSeries(ctx, 1); return err },
	} {
		if err := fn(); !errors.Is(err, ErrOff) {
			t.Errorf("%s while off: %v, want ErrOff", name, err)
		}
	}
	if p.callCount() != 0 {
		t.Errorf("TorBox was called %d times while off", p.callCount())
	}
	var state string
	var at int64
	if err := db.QueryRow(`SELECT cache_state, cache_checked_at FROM movies WHERE id = 1`).Scan(&state, &at); err != nil {
		t.Fatal(err)
	}
	if state != "" || at != 0 {
		t.Errorf("a column was written while off: %q %d", state, at)
	}
	if len(set.m) != 0 {
		t.Errorf("settings written while off: %v", set.m)
	}
}

func TestSwitch(t *testing.T) {
	ctx := context.Background()
	s, p, db, _ := newService(t)
	fs := &fakeSched{}
	s.AttachScheduler(ctx, fs)

	if _, err := s.SetState(ctx, StateOn); !errors.Is(err, ErrNoKey) {
		t.Fatalf("on with no key: %v", err)
	}
	// A key TorBox refuses isn't saved.
	res, err := s.SetKey(ctx, "bad")
	if err != nil || res.OK || s.KeySet(ctx) {
		t.Fatalf("bad key: %+v %v, saved=%v", res, err, s.KeySet(ctx))
	}
	// A free plan isn't saved either.
	p.account = Account{Plan: 0, PlanName: "Free"}
	res, err = s.SetKey(ctx, "good")
	if err != nil || res.OK || res.Error != ErrFreePlan.Error() || s.KeySet(ctx) {
		t.Fatalf("free plan: %+v %v, saved=%v", res, err, s.KeySet(ctx))
	}
	p.account = Account{Plan: 3, PlanName: "Standard", Paid: true, Slots: 5, PermanentBytes: 500 << 30}
	if res, err = s.SetKey(ctx, "good"); err != nil || !res.OK || !s.KeySet(ctx) {
		t.Fatalf("good key: %+v %v", res, err)
	}
	if st := s.Status(ctx); st.State != StateOff || !st.KeySet || st.Check == nil || st.Check.Account.PlanName != "Standard" {
		t.Errorf("status after saving the key: %+v", st)
	}

	// The account drops to free: turning on is refused and the switch stays off.
	p.account = Account{Plan: 0}
	if _, err := s.SetState(ctx, StateOn); err == nil || s.State(ctx) != StateOff {
		t.Fatalf("on with a free plan: %v, state %s", err, s.State(ctx))
	}
	p.account = Account{Plan: 3, PlanName: "Standard", Paid: true}
	if _, err := s.SetState(ctx, StateOn); err != nil || s.State(ctx) != StateOn {
		t.Fatalf("on: %v, state %s", err, s.State(ctx))
	}
	if _, err := s.SetState(ctx, StatePaused); err != nil || s.State(ctx) != StatePaused {
		t.Fatalf("paused: %v", err)
	}
	if fs.registers != 1 || fs.unregisters != 0 {
		t.Errorf("sweep task registered %d, unregistered %d; want 1, 0 (On and Paused keep one)", fs.registers, fs.unregisters)
	}
	if err := s.ClearKey(ctx); !errors.Is(err, ErrKeyInUse) {
		t.Errorf("clearing the key while paused: %v", err)
	}
	if _, err := s.SetState(ctx, "sideways"); !errors.Is(err, ErrBadState) {
		t.Errorf("unknown state: %v", err)
	}

	// Off is refused while anything is served from TorBox (nothing makes that yet; a row
	// set by hand stands in for Phase 2).
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, source) VALUES (9, 9, 'Served', 'debrid')`)
	if _, err := s.SetState(ctx, StateOff); !errors.Is(err, ErrHasServing) {
		t.Errorf("off with a served film: %v", err)
	}
	exec(t, db, `UPDATE movies SET source = 'local' WHERE id = 9`)
	if _, err := s.SetState(ctx, StateOff); err != nil || s.State(ctx) != StateOff {
		t.Fatalf("off: %v", err)
	}
	if err := s.ClearKey(ctx); err != nil || s.KeySet(ctx) {
		t.Errorf("clear the key while off: %v", err)
	}
}

func TestParseState(t *testing.T) {
	for in, want := range map[string]State{"": StateOff, "off": StateOff, "ON": StateOn, " paused ": StatePaused, "true": StateOff, "1": StateOff} {
		if got := ParseState(in); got != want {
			t.Errorf("ParseState(%q) = %s, want %s", in, got, want)
		}
	}
}

// librarySetup is a small library: films, a second track, a series with a season pack, a
// Usenet import and a scan-adopted file. Real files back each path so the test can show
// the sweep never touches one.
func librarySetup(t *testing.T, db *sql.DB) (dir string) {
	t.Helper()
	dir = t.TempDir()
	write := func(name string, n int) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	heat, heat4k, alien, usenet := write("Heat.mkv", 1000), write("Heat 4K.mkv", 4000), write("Alien.mkv", 2000), write("Usenet.mkv", 3000)
	e1, e2, e3, s2e1 := write("S01E01.mkv", 500), write("S01E02.mkv", 501), write("S01E03.mkv", 502), write("S02E01.mkv", 600)

	// Heat: imported at its path from torrent a (cached, holds a 1000-byte file) → exact.
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json) VALUES (1, 1, 'Heat', 1, ?, '{"size_bytes":1000}')`, heat)
	exec(t, db, `INSERT INTO imports (download_hash, source_path, target_path, movie_id, version_id) VALUES (?, '/dl/Heat', ?, 1, 0)`, strings.ToUpper(h('a')), heat)
	// Heat's 4K track: its grab b is cached but has no 4000-byte file (Convert re-encoded
	// it, say) → none.
	exec(t, db, `INSERT INTO movie_versions (id, movie_id, label, has_file, file_path, size_bytes) VALUES (5, 1, '4K', 1, ?, 4000)`, heat4k)
	exec(t, db, `INSERT INTO grabs (movie_id, version_id, title, media_type, info_hash) VALUES (1, 5, 'Heat.1995.2160p', 'movie', ?)`, h('b'))
	exec(t, db, `INSERT INTO imports (download_hash, source_path, target_path) VALUES (?, '/dl/Heat4k', '')`, h('b'))
	// Alien: a scan adopted it: no import, no grab → unchecked.
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json, cache_state, cache_checked_at) VALUES (2, 2, 'Alien', 1, ?, '{"size_bytes":2000}', 'exact', 5)`, alien)
	// A Usenet import's id isn't a hash: never sent, unchecked.
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json) VALUES (3, 3, 'Usenet', 1, ?, '{"size_bytes":3000}')`, usenet)
	exec(t, db, `INSERT INTO imports (download_hash, source_path, target_path, movie_id, version_id) VALUES ('SABnzbd_nzo_abc', '/dl/U', ?, 3, 0)`, usenet)
	// A film with no file that once had a state: reset.
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title, has_file, cache_state, cache_checked_at) VALUES (4, 4, 'Gone', 0, 'exact', 7)`)

	// A series: season 1 pack c (cached, files 500 and 501 but not 502); season 2 single d
	// grabbed but never imported (so not a candidate).
	exec(t, db, `INSERT INTO series (id, tmdb_id, title) VALUES (10, 100, 'Show')`)
	for _, e := range []struct {
		season, ep int
		path       string
		size       int
	}{{1, 1, e1, 500}, {1, 2, e2, 501}, {1, 3, e3, 502}, {2, 1, s2e1, 600}} {
		exec(t, db, `INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, size_bytes) VALUES (10, ?, ?, 1, ?, ?)`, e.season, e.ep, e.path, e.size)
	}
	exec(t, db, `INSERT INTO grabs (movie_id, title, media_type, info_hash) VALUES (10, 'Show.S01.1080p.WEB-DL-GRP', 'series', ?)`, h('c'))
	exec(t, db, `INSERT INTO imports (download_hash, source_path, target_path, title) VALUES (?, '', '', 'Show.S01.1080p.WEB-DL-GRP')`, h('c'))
	exec(t, db, `INSERT INTO grabs (movie_id, title, media_type, info_hash) VALUES (10, 'Show.S02E01.1080p-GRP', 'series', ?)`, h('d'))
	// Long ago, whatever today's date: none of it reads as newly imported to the search for
	// other releases (equivsearch.go), whose tests run on a fixed clock.
	exec(t, db, `UPDATE imports SET imported_at = '2020-01-01 00:00:00'`)
	return dir
}

type fileStamp struct {
	size int64
	mod  time.Time
}

func stampDir(t *testing.T, dir string) map[string]fileStamp {
	t.Helper()
	out := map[string]fileStamp{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = fileStamp{fi.Size(), fi.ModTime()}
	}
	return out
}

func stateOf(t *testing.T, db *sql.DB, q string, args ...any) (string, int64) {
	t.Helper()
	var st string
	var at int64
	if err := db.QueryRow(q, args...).Scan(&st, &at); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return st, at
}

func turnOn(t *testing.T, s *Service) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.SetKey(ctx, "good"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetState(ctx, StateOn); err != nil {
		t.Fatal(err)
	}
}

func TestSweep(t *testing.T) {
	ctx := context.Background()
	s, p, db, _ := newService(t)
	dir := librarySetup(t, db)
	before := stampDir(t, dir)
	p.cached[h('a')] = Cached{Hash: h('a'), Files: []CachedFile{{Name: "Heat/Heat.mkv", Size: 1000}, {Name: "Heat/sample.mkv", Size: 10}}}
	p.cached[h('b')] = Cached{Hash: h('b'), Files: []CachedFile{{Name: "Heat.2160p.mkv", Size: 9999}}}
	p.cached[h('c')] = Cached{Hash: h('c'), Files: []CachedFile{{Name: "S01E01.mkv", Size: 500}, {Name: "S01E02.mkv", Size: 501}}}
	turnOn(t, s)

	rep, err := s.Sweep(ctx, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	// Hashes asked: a, b, c (lower-cased, each once); the Usenet id and d never.
	if len(p.asked) != 1 || len(p.asked[0]) != 3 {
		t.Fatalf("asked %v", p.asked)
	}
	for _, hh := range p.asked[0] {
		if hh != h('a') && hh != h('b') && hh != h('c') {
			t.Errorf("asked about %q", hh)
		}
	}
	want := SweepReport{At: 1_800_000_000, Files: 8, Exact: 3, None: 2, NoHash: 3, Hashes: 3, Cached: 3, ExactBytes: 1000 + 500 + 501}
	if rep != want {
		t.Errorf("report = %+v\n want %+v", rep, want)
	}
	for _, c := range []struct {
		q     string
		state string
		at    int64
	}{
		{`SELECT cache_state, cache_checked_at FROM movies WHERE id = 1`, "exact", 1_800_000_000},
		{`SELECT cache_state, cache_checked_at FROM movie_versions WHERE id = 5`, "none", 1_800_000_000},
		{`SELECT cache_state, cache_checked_at FROM movies WHERE id = 2`, "", 0},
		{`SELECT cache_state, cache_checked_at FROM movies WHERE id = 3`, "", 0},
		{`SELECT cache_state, cache_checked_at FROM movies WHERE id = 4`, "", 0},
		{`SELECT cache_state, cache_checked_at FROM episodes WHERE series_id = 10 AND season_number = 1 AND episode_number = 1`, "exact", 1_800_000_000},
		{`SELECT cache_state, cache_checked_at FROM episodes WHERE series_id = 10 AND season_number = 1 AND episode_number = 2`, "exact", 1_800_000_000},
		{`SELECT cache_state, cache_checked_at FROM episodes WHERE series_id = 10 AND season_number = 1 AND episode_number = 3`, "none", 1_800_000_000},
		{`SELECT cache_state, cache_checked_at FROM episodes WHERE series_id = 10 AND season_number = 2 AND episode_number = 1`, "", 0},
	} {
		st, at := stateOf(t, db, c.q)
		if st != c.state || at != c.at {
			t.Errorf("%s: %q %d, want %q %d", c.q, st, at, c.state, c.at)
		}
	}

	// The list views.
	ml, err := s.MovieLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := ml.Titles[1]; got != (TitleCache{Files: 2, Exact: 1, None: 1, ExactBytes: 1000, Cached: 1, Offload: 1, OffloadBytes: 1000}) || ml.ExactBytes != 1000 || ml.LastSweep == nil {
		t.Errorf("movie library = %+v", ml)
	}
	sl, err := s.SeriesLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := sl.Titles[10]; got != (TitleCache{Files: 4, Exact: 2, None: 1, ExactBytes: 1001, Cached: 2, Offload: 2, OffloadBytes: 1001}) {
		t.Errorf("series library = %+v", sl.Titles)
	}
	mf, err := s.MovieFiles(ctx, 1)
	if err != nil || len(mf.Files) != 2 || mf.Files[0].State != "exact" || mf.Files[1].Label != "4K" || mf.Files[1].State != "none" {
		t.Errorf("movie files = %+v, %v", mf, err)
	}
	if _, err := s.MovieFiles(ctx, 404); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown film: %v", err)
	}
	sf, err := s.SeriesFiles(ctx, 10)
	if err != nil || len(sf.Files) != 4 || sf.Files[0].Season != 1 || sf.Files[0].State != "exact" {
		t.Errorf("series files = %+v, %v", sf, err)
	}

	// Rule 2: no file was touched.
	if after := stampDir(t, dir); len(after) != len(before) {
		t.Errorf("files changed: %v → %v", before, after)
	} else {
		for k, v := range before {
			if after[k] != v {
				t.Errorf("%s changed: %+v → %+v", k, v, after[k])
			}
		}
	}

	// A day-old sweep isn't repeated within the day.
	n := p.callCount()
	if err := s.SweepIfDue(ctx); err != nil || p.callCount() != n {
		t.Errorf("SweepIfDue re-ran within the day: %v (%d → %d calls)", err, n, p.callCount())
	}
	s.Now = func() time.Time { return time.Unix(1_800_000_000+24*3600, 0) }
	if err := s.SweepIfDue(ctx); err != nil || p.callCount() != n+1 {
		t.Errorf("SweepIfDue didn't run a day later: %v", err)
	}
}

// With no file list from TorBox nothing can be exact, not even the import recorded at
// the file's own path: a file replaced in place keeps that import row.
func TestSweepWithoutFileLists(t *testing.T) {
	ctx := context.Background()
	s, p, db, _ := newService(t)
	librarySetup(t, db)
	for _, c := range "abc" {
		p.cached[h(byte(c))] = Cached{Hash: h(byte(c))}
	}
	turnOn(t, s)
	if _, err := s.Sweep(ctx, Scope{}); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		`SELECT cache_state, cache_checked_at FROM movies WHERE id = 1`:                                                        "none",
		`SELECT cache_state, cache_checked_at FROM movie_versions WHERE id = 5`:                                                "none",
		`SELECT cache_state, cache_checked_at FROM episodes WHERE series_id = 10 AND season_number = 1 AND episode_number = 1`: "none",
	} {
		if st, _ := stateOf(t, db, q); st != want {
			t.Errorf("%s: %q, want %q", q, st, want)
		}
	}
}

func TestSweepFailureWritesNothing(t *testing.T) {
	ctx := context.Background()
	s, p, db, set := newService(t)
	librarySetup(t, db)
	turnOn(t, s)
	p.cacheErr = errors.New("TorBox is down")
	if _, err := s.Sweep(ctx, Scope{}); err == nil {
		t.Fatal("no error")
	}
	if st, at := stateOf(t, db, `SELECT cache_state, cache_checked_at FROM movies WHERE id = 2`); st != "exact" || at != 5 {
		t.Errorf("a failed sweep wrote: %q %d", st, at)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM episodes WHERE cache_state != ''`).Scan(&n); err != nil || n != 0 {
		t.Errorf("a failed sweep wrote %d episodes (%v)", n, err)
	}
	if set.m[keyLastSweep] != "" {
		t.Errorf("a failed sweep was recorded")
	}
}

func TestCheckOneTitle(t *testing.T) {
	ctx := context.Background()
	s, p, db, _ := newService(t)
	librarySetup(t, db)
	p.cached[h('c')] = Cached{Hash: h('c'), Files: []CachedFile{{Name: "S01E03.mkv", Size: 502}}}
	turnOn(t, s)
	got, err := s.CheckSeries(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.asked) != 1 || len(p.asked[0]) != 1 || p.asked[0][0] != h('c') {
		t.Errorf("a series check asked %v", p.asked)
	}
	if got.Files[2].Episode != 3 || got.Files[2].State != "exact" || got.Files[0].State != "none" {
		t.Errorf("series check = %+v", got.Files)
	}
	// The films weren't part of it.
	if st, _ := stateOf(t, db, `SELECT cache_state, cache_checked_at FROM movies WHERE id = 2`); st != "exact" {
		t.Errorf("a series check touched a film's state")
	}
	if _, err := s.CheckSeries(ctx, 404); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown series: %v", err)
	}
	if _, err := s.CheckMovie(ctx, 1); err != nil {
		t.Fatal(err)
	}
}

// fakeSched counts registrations; Unregister must name a registered task.
type fakeSched struct {
	registers, unregisters int
	live                   map[string]scheduler.TaskFunc
}

func (f *fakeSched) Register(name string, _ time.Duration, _ bool, fn scheduler.TaskFunc, _ ...scheduler.Option) {
	if f.live == nil {
		f.live = map[string]scheduler.TaskFunc{}
	}
	if _, dup := f.live[name]; dup {
		panic("registered twice: " + name)
	}
	f.live[name] = fn
	f.registers++
}

func (f *fakeSched) Unregister(name string) bool {
	if _, ok := f.live[name]; !ok {
		return false
	}
	delete(f.live, name)
	f.unregisters++
	return true
}

// The sweep task exists exactly while the switch is On or Paused.
func TestSweepTaskFollowsTheSwitch(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := newService(t)
	fs := &fakeSched{}
	s.AttachScheduler(ctx, fs)
	if fs.registers != 0 || len(fs.live) != 0 {
		t.Fatalf("Off at boot registered a task: %+v", fs)
	}
	turnOn(t, s)
	for _, to := range []State{StateOff, StateOn, StatePaused, StateOff, StateOn} {
		if _, err := s.SetState(ctx, to); err != nil {
			t.Fatal(err)
		}
		want := 0
		if to.Active() {
			want = 1
		}
		if len(fs.live) != want {
			t.Errorf("after %s: %d tasks, want %d", to, len(fs.live), want)
		}
	}
	if fs.registers != 3 || fs.unregisters != 2 {
		t.Errorf("registers %d, unregisters %d; want 3, 2", fs.registers, fs.unregisters)
	}

	// On at boot registers at once.
	s2, _, _, set := newService(t)
	set.m[KeyState] = "paused"
	fs2 := &fakeSched{}
	s2.AttachScheduler(ctx, fs2)
	if len(fs2.live) != 1 {
		t.Errorf("Paused at boot: %d tasks, want 1", len(fs2.live))
	}
}

// With the real scheduler: Off -> On -> Off -> On leaves one task on the list, Off leaves
// none, and Run now sweeps even when the last sweep is recent.
func TestSweepTaskOnTheRealScheduler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sch := scheduler.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	sch.Start(ctx)
	defer func() { cancel(); sch.Wait() }()
	s, p, db, _ := newService(t)
	librarySetup(t, db)
	s.AttachScheduler(ctx, sch)
	count := func() int {
		n := 0
		for _, st := range sch.Snapshot() {
			if st.Name == SweepTask {
				n++
			}
		}
		return n
	}
	if count() != 0 {
		t.Fatal("Off at boot listed the task")
	}
	turnOn(t, s) // Off -> On; the task's first run sweeps
	waitFor(t, func() bool { return s.lastSweep(ctx) != nil })
	for _, to := range []State{StateOff, StateOn} {
		if _, err := s.SetState(ctx, to); err != nil {
			t.Fatal(err)
		}
	}
	if count() != 1 {
		t.Fatalf("%d tasks after Off -> On -> Off -> On, want 1", count())
	}
	if _, err := s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatalf("Off still lists the task")
	}
	if _, err := s.SetState(ctx, StateOn); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { st, ok := sch.Status(SweepTask); return ok && !st.Running && st.Runs > 0 })
	before := p.callCount()
	if _, _, err := sch.RunNow(SweepTask, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return p.callCount() > before })
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A title check behind a running library sweep gives up when its request does.
func TestTitleCheckDoesNotWaitForever(t *testing.T) {
	s, _, db, _ := newService(t)
	librarySetup(t, db)
	turnOn(t, s)
	if err := s.lockSweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := s.CheckMovie(ctx, 1); !errors.Is(err, ErrBusy) {
		t.Errorf("err = %v, want ErrBusy", err)
	}
	s.unlockSweep()
	if _, err := s.CheckMovie(context.Background(), 1); err != nil {
		t.Errorf("after the sweep: %v", err)
	}
}
