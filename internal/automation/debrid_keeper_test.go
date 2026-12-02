package automation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/metadata"
	"github.com/tristenlammi/arrmada/internal/movies"
)

// The keeper and turning TorBox off (Phase 5), with the real movie, series and import
// services over synthetic files.

const (
	sintelRel = "Sintel.2010.1080p.BluRay.x264-AAA"
	tearsRel  = "Tears.of.Steel.2012.1080p.BluRay.x264-BBB"
)

// servedFilm adds a film served from TorBox: its torrent cached and in the account (added
// by Arrmada through Acquire, or already there, the owner's, when reused), linked at its
// library path. It answers the film id, the path and the torrent id.
func (r *offloadRig) servedFilm(t *testing.T, tmdb int, title string, year int, rel string, reused bool) (int64, string, string) {
	t.Helper()
	ctx := r.ctx
	id := r.addMovie(t, tmdb, title, year)
	name := rel + "/" + rel + ".mkv"
	r.tb.cache(rel, tbFile(name, int64(4000+tmdb)))
	var item debrid.Item
	if reused {
		h := hashFor(rel)
		item = debrid.Item{ID: fmt.Sprint(9000 + tmdb), Hash: h, Name: rel, State: "cached", Files: []debrid.File{{ID: "1", Name: name, Size: int64(4000 + tmdb)}}}
		r.tb.mu.Lock()
		r.tb.items[item.ID] = item
		r.tb.mu.Unlock()
	} else {
		acq, err := r.d.Acquire(ctx, hashFor(rel))
		if err != nil {
			t.Fatal(err)
		}
		item = acq.Item
	}
	lib := filepath.Join(r.movies, fmt.Sprintf("%s (%d)", title, year), fmt.Sprintf("%s (%d).mkv", title, year))
	if _, err := r.d.LinkFile(ctx, debrid.LinkRequest{Kind: debrid.RowMovie, ID: id, LibraryPath: lib, Item: item, File: item.Files[0], Reused: reused}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.db.Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ? WHERE id = ?`, lib, fmt.Sprintf(`{"size_bytes": %d}`, 4000+tmdb), id); err != nil {
		t.Fatal(err)
	}
	return id, lib, item.ID
}

func (r *offloadRig) purge(id string) {
	r.tb.mu.Lock()
	defer r.tb.mu.Unlock()
	delete(r.tb.items, id)
}

func (r *offloadRig) deletedIDs() []string {
	r.tb.mu.Lock()
	defer r.tb.mu.Unlock()
	return append([]string(nil), r.tb.deleted...)
}

func (r *offloadRig) filmItem(t *testing.T, id int64) (remote, status string) {
	t.Helper()
	if err := r.c.db.QueryRow(`SELECT i.remote_id, i.status FROM movies m JOIN debrid_files f ON f.id = m.debrid_file_id
		JOIN debrid_items i ON i.id = f.item_id WHERE m.id = ?`, id).Scan(&remote, &status); err != nil {
		t.Fatal(err)
	}
	return
}

// The keeper, both ways of turning off, and every failure and crash point inside them, run
// against a library of synthetic local files: every local file stays at its path with
// every byte as it was, nothing goes to the recycle bin, and the owner's TorBox item is
// never removed. Off afterwards behaves as on main.
func TestNoKeeperOrTurnOffPathRemovesLocalFiles(t *testing.T) {
	r := newOffloadRig(t)
	ctx := r.ctx
	t.Cleanup(func() { r.d.WaitKeeper(); r.d.WaitTurnOff() })
	heat := r.localHeat(t, media(8192, 100))
	s := r.addShow(t)
	folder := filepath.Join(r.tv, "Lights (2019)", "Season 01")
	for e := 1; e <= 4; e++ {
		ep := filepath.Join(folder, fmt.Sprintf("Lights - S01E%02d.mkv", e))
		c := media(9000+e, 50)
		put(t, ep, c)
		if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number = ?`, ep, len(c), s.ID, e); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(r.movies, "Heat (1995)", "Heat (1995).en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"))
	put(t, filepath.Join(r.movies, "Stray (2001)", "Stray (2001).mkv"), media(3000, 9))
	sintel, sintelLib, _ := r.servedFilm(t, 45745, "Sintel", 2010, sintelRel, false)
	tears, tearsLib, theirs := r.servedFilm(t, 133701, "Tears of Steel", 2012, tearsRel, true)
	before := libraryHashes(t, r.movies, r.tv)
	check := func(what string) {
		t.Helper()
		r.d.WaitCleanup()
		r.d.WaitKeeper()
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
		for _, id := range r.deletedIDs() {
			if id == theirs {
				t.Fatalf("%s removed the owner's TorBox item", what)
			}
		}
	}

	steps := []struct {
		name string
		run  func()
	}{
		{"the keeper, nothing missing", func() { _, _ = r.d.Keep(ctx) }},
		{"the keeper re-adding a purged item", func() {
			old, _ := r.filmItem(t, sintel)
			r.purge(old)
			rep, err := r.d.Keep(ctx)
			if err != nil || rep.Readded != 1 {
				t.Fatalf("re-add: %+v %v", rep, err)
			}
			now, status := r.filmItem(t, sintel)
			if now == old || status != "ok" {
				t.Fatalf("after the re-add: %s %s", now, status)
			}
			if got, _ := os.Readlink(sintelLib); got != filepath.Join(r.mnt.Arrmada, now, sintelRel, sintelRel+".mkv") {
				t.Fatalf("link -> %s", got)
			}
		}},
		{"the keeper with TorBox failing every call", func() {
			old, _ := r.filmItem(t, sintel)
			r.purge(old)
			r.tb.mu.Lock()
			r.tb.listErr = errors.New("TorBox answered 502")
			r.tb.mu.Unlock()
			_, _ = r.d.Keep(ctx)
			if _, status := r.filmItem(t, sintel); status != "ok" {
				t.Fatalf("a failed listing changed the status: %s", status)
			}
			r.tb.mu.Lock()
			r.tb.listErr, r.tb.checkErr = nil, errors.New("TorBox answered 503")
			r.tb.mu.Unlock()
			_, _ = r.d.Keep(ctx)
			r.tb.mu.Lock()
			r.tb.checkErr, r.tb.addErr = nil, errors.New("TorBox answered 500")
			r.tb.mu.Unlock()
			for i := 0; i < 3; i++ {
				_, _ = r.d.Keep(ctx)
			}
			r.tb.mu.Lock()
			r.tb.addErr = nil
			r.tb.mu.Unlock()
			if _, status := r.filmItem(t, sintel); status != "lost" {
				t.Fatalf("after failed adds: %s, want lost", status)
			}
		}},
		{"a lost film: wanted, its dangling link kept, rescans", func() {
			if !debridpath.Missing(sintelLib) {
				t.Fatal("the lost film's link should dangle")
			}
			want := r.c.missingVersions(ctx, sintel)
			if len(want) != 1 {
				t.Fatalf("a lost film should be wanted: %+v", want)
			}
			if _, err := r.c.movies.CheckMissingFiles(ctx); err != nil {
				t.Fatal(err)
			}
			_ = r.c.RescanSeries(ctx, s.ID)
			var hasFile int
			var path string
			_ = r.c.db.QueryRow(`SELECT has_file, movie_file_path FROM movies WHERE id = ?`, sintel).Scan(&hasFile, &path)
			if hasFile != 1 || path != sintelLib {
				t.Fatalf("a dangling TorBox link was read as a deletion: has_file %d path %q", hasFile, path)
			}
			if !debridpath.IsLink(sintelLib) {
				t.Fatal("the dangling link was removed")
			}
			// The owner's item is kept, whatever the keeper does.
			_, _ = r.d.Keep(ctx)
		}},
		{"Delete (Locally) refused while turning off", func() {
			if err := r.d.BeginTurnOff(ctx, debrid.TurnOffBringBack); err != nil {
				t.Fatal(err)
			}
			r.d.WaitTurnOff()
			_, _ = r.c.DeleteMovieLocally(ctx, r.movieID, nil)
			_, _ = r.d.Repoint(ctx)
			_, _ = r.d.Keep(ctx)
			if !r.d.TurningOff(ctx) || !r.d.BringingBack(ctx, debrid.RowMovie, tears) {
				t.Fatal("bring back didn't mark the served films")
			}
			if _, err := r.d.SetState(ctx, debrid.StateOn); !errors.Is(err, debrid.ErrTurningOff) {
				t.Fatalf("On while turning off: %v", err)
			}
		}},
		{"dropping, the record failing (a crash after the link went)", func() {
			r.d.SetDropRecorder(func(context.Context, debrid.DropRow) error { return errors.New("stopped") })
			if err := r.d.BeginTurnOff(ctx, debrid.TurnOffDrop); err != nil {
				t.Fatal(err)
			}
			r.d.WaitTurnOff()
			_, _ = r.d.Repoint(ctx)
		}},
		{"dropping, the record panicking", func() {
			r.d.SetDropRecorder(func(context.Context, debrid.DropRow) error { panic("boom") })
			r.d.ContinueTurnOff(ctx)
		}},
		{"dropping with the real records, TorBox's listing failing", func() {
			r.d.SetDropRecorder(r.c.debridDropped)
			r.tb.mu.Lock()
			r.tb.listErr = errors.New("TorBox answered 502")
			r.tb.mu.Unlock()
			r.d.ContinueTurnOff(ctx)
			r.tb.mu.Lock()
			r.tb.listErr = nil
			r.tb.mu.Unlock()
		}},
		{"dropping to the end", func() {
			for i := 0; i < 3 && r.d.Active(ctx); i++ {
				r.d.ContinueTurnOff(ctx)
			}
			if r.d.Active(ctx) {
				t.Fatalf("still %s after dropping", r.d.State(ctx))
			}
		}},
		{"Off: the sweeps and rescans as on main", func() {
			if _, err := r.c.movies.CheckMissingFiles(ctx); err != nil {
				t.Fatal(err)
			}
			_ = r.c.RescanSeries(ctx, s.ID)
		}},
	}
	for _, st := range steps {
		st.run()
		check(st.name)
	}

	// Off after dropping is Off as on main: nothing served or linked, the dropped films
	// missing and wanted, the local ones as they were, the owner's item still in the
	// account, and no TorBox call.
	if debridpath.Active() || r.d.Active(ctx) {
		t.Fatal("debrid still active")
	}
	for _, p := range []string{sintelLib, tearsLib} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: a TorBox link was left (%v)", p, err)
		}
	}
	for _, id := range []int64{sintel, tears} {
		var hasFile int
		var source string
		_ = r.c.db.QueryRow(`SELECT has_file, source FROM movies WHERE id = ?`, id).Scan(&hasFile, &source)
		if hasFile != 0 || source != "local" {
			t.Fatalf("film %d after dropping: has_file %d source %s", id, hasFile, source)
		}
		if want := r.c.missingVersions(ctx, id); len(want) != 1 {
			t.Fatalf("film %d isn't wanted after dropping: %+v", id, want)
		}
	}
	var hasFile int
	_ = r.c.db.QueryRow(`SELECT has_file FROM movies WHERE id = ?`, r.movieID).Scan(&hasFile)
	if hasFile != 1 {
		t.Fatal("the local film lost its record")
	}
	if want := r.c.missingVersions(ctx, r.movieID); len(want) != 0 {
		t.Fatalf("the local film is wanted: %+v", want)
	}
	r.tb.mu.Lock()
	_, kept := r.tb.items[theirs]
	r.tb.mu.Unlock()
	if !kept {
		t.Fatal("the owner's item was removed from the account")
	}
	var n int
	_ = r.c.db.QueryRow(`SELECT (SELECT COUNT(*) FROM debrid_files) + (SELECT COUNT(*) FROM debrid_bring_back) +
		(SELECT COUNT(*) FROM debrid_items WHERE status <> 'forgotten')`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d debrid rows left", n)
	}
	calls := r.tb.torboxCalls()
	r.c.SearchMissing(ctx)
	_, _ = r.d.Keep(ctx)
	if r.tb.torboxCalls() != calls {
		t.Fatal("TorBox was called after Off")
	}
	_ = heat
}

// Bringing everything back: the film is wanted, its local file replaces the link (the
// importer's own replacement is tested in Phase 4), and once nothing is served from TorBox
// the switch is Off by itself.
func TestTurnOffBringBackReachesOff(t *testing.T) {
	r := newOffloadRig(t)
	ctx := r.ctx
	t.Cleanup(func() { r.d.WaitKeeper(); r.d.WaitTurnOff() })
	sintel, lib, own := r.servedFilm(t, 45745, "Sintel", 2010, sintelRel, false)
	if err := r.d.BeginTurnOff(ctx, debrid.TurnOffBringBack); err != nil {
		t.Fatal(err)
	}
	r.d.WaitTurnOff()
	if want := r.c.missingVersions(ctx, sintel); len(want) != 1 {
		t.Fatalf("the film isn't wanted: %+v", want)
	}
	// The local file arrives over the link (the import replaces it; here as it lands).
	content := media(4000+45745, 90)
	tmp := lib + ".partial"
	put(t, tmp, content)
	if err := os.Rename(tmp, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	r.d.WaitCleanup()
	r.d.ContinueTurnOff(ctx)
	if r.d.Active(ctx) {
		t.Fatalf("still %s with nothing on TorBox", r.d.State(ctx))
	}
	if got := readAll(t, lib); string(got) != string(content) {
		t.Fatal("the local file changed")
	}
	found := false
	for _, id := range r.deletedIDs() {
		found = found || id == own
	}
	if !found {
		t.Fatal("Arrmada's own item wasn't removed once unused")
	}
	var hasFile int
	var source string
	_ = r.c.db.QueryRow(`SELECT has_file, source FROM movies WHERE id = ?`, sintel).Scan(&hasFile, &source)
	if hasFile != 1 || source != "local" {
		t.Fatalf("after coming back: has_file %d source %s", hasFile, source)
	}
	if want := r.c.missingVersions(ctx, sintel); len(want) != 0 {
		t.Fatalf("the film is still wanted after Off: %+v", want)
	}
}

// noMovieMeta is a movie metadata provider that isn't set up (a refresh only rescans).
type noMovieMeta struct{}

func (noMovieMeta) Available() bool { return false }
func (noMovieMeta) SearchMovie(context.Context, string) ([]metadata.MovieResult, error) {
	return nil, nil
}
func (noMovieMeta) GetMovie(context.Context, int) (*metadata.MovieDetails, error) {
	return nil, errors.New("not set up")
}
func (noMovieMeta) GetCollection(context.Context, int) (*metadata.Collection, error) {
	return nil, errors.New("not set up")
}

// The real services under turning off: a film whose TorBox item is lost survives a real
// movie-folder rescan (its dangling link isn't a deletion); then dropping records the film
// (movies.ForgetDroppedFile) and a served episode (series.ForgetEpisodeFileAt, through the
// coordinator's recorder) as missing, with one history line each.
func TestDropThroughTheRealServices(t *testing.T) {
	r := newOffloadRig(t)
	ctx := r.ctx
	t.Cleanup(func() { r.d.WaitKeeper(); r.d.WaitTurnOff() })
	sintel, sintelLib, old := r.servedFilm(t, 45745, "Sintel", 2010, sintelRel, false)

	// A served episode (the owner's item).
	s := r.addShow(t)
	epName := lightsPack + "/Lights.S01E01.mkv"
	item := debrid.Item{ID: "9100", Hash: hashFor(lightsPack), Name: lightsPack, State: "cached", Files: []debrid.File{{ID: "1", Name: epName, Size: 7000}}}
	r.tb.mu.Lock()
	r.tb.items[item.ID] = item
	r.tb.mu.Unlock()
	epID, err := r.c.episodeRowID(ctx, s.ID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	epLib := filepath.Join(r.tv, "Lights (2019)", "Season 01", "Lights - S01E01.mkv")
	if _, err := r.d.LinkFile(ctx, debrid.LinkRequest{Kind: debrid.RowEpisode, ID: epID, LibraryPath: epLib, Item: item, File: item.Files[0], Reused: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = 7000 WHERE id = ?`, epLib, epID); err != nil {
		t.Fatal(err)
	}

	// Film's item purged and no longer cached: lost. A real rescan of its folder keeps it.
	r.purge(old)
	r.tb.mu.Lock()
	delete(r.tb.cached, hashFor(sintelRel))
	r.tb.mu.Unlock()
	if rep, err := r.d.Keep(ctx); err != nil || rep.Lost != 1 {
		t.Fatalf("keep: %+v %v", rep, err)
	}
	ms := movies.NewService(r.c.db, noMovieMeta{}, nil, r.movies, "", nil, r.c.log)
	if _, err := ms.Refresh(ctx, sintel); err != nil {
		t.Fatal(err)
	}
	var hasFile int
	var path string
	_ = r.c.db.QueryRow(`SELECT has_file, movie_file_path FROM movies WHERE id = ?`, sintel).Scan(&hasFile, &path)
	if hasFile != 1 || path != sintelLib || !debridpath.IsLink(sintelLib) {
		t.Fatalf("a rescan read the dangling TorBox link as a deletion: has_file %d path %q", hasFile, path)
	}

	if err := r.d.BeginTurnOff(ctx, debrid.TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	r.d.WaitTurnOff()
	r.d.WaitCleanup()
	if r.d.Active(ctx) {
		t.Fatalf("still %s after dropping", r.d.State(ctx))
	}
	var epHas int
	var epPath, epSource string
	_ = r.c.db.QueryRow(`SELECT has_file, file_path, source FROM episodes WHERE id = ?`, epID).Scan(&epHas, &epPath, &epSource)
	if epHas != 0 || epPath != "" || epSource != "local" {
		t.Fatalf("the dropped episode: has_file %d path %q source %s", epHas, epPath, epSource)
	}
	count := func(q string, args ...any) int {
		var n int
		_ = r.c.db.QueryRow(q, args...).Scan(&n)
		return n
	}
	if n := count(`SELECT COUNT(*) FROM series_events WHERE series_id = ? AND detail LIKE '%dropped from TorBox%'`, s.ID); n != 1 {
		t.Errorf("the show has %d 'dropped' history lines, want 1", n)
	}
	if n := count(`SELECT COUNT(*) FROM movie_events WHERE movie_id = ? AND event = 'debrid_dropped'`, sintel); n != 1 {
		t.Errorf("the film has %d debrid_dropped lines, want 1", n)
	}
	if n := count(`SELECT COUNT(*) FROM movie_events WHERE movie_id = ? AND event = 'missing_cleared'`, sintel); n != 0 {
		t.Errorf("the film also got %d missing_cleared lines", n)
	}
	r.tb.mu.Lock()
	_, kept := r.tb.items[item.ID]
	r.tb.mu.Unlock()
	if !kept {
		t.Fatal("the owner's item was removed")
	}
}
