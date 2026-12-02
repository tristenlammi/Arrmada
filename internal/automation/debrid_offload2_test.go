package automation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
)

// Phase 4 review fixes, against the real movie, series and import code.

// A bring-back grab replaces the TorBox link still at the track: the stall check must not
// take that link for the download having landed (the reviewers' probe).
func TestBringBackGrabIsntLandedEarly(t *testing.T) {
	r := newOffloadRig(t)
	r.localHeat(t, media(8192, 100))
	if sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil); err != nil || sum.Moved != 1 {
		t.Fatalf("offload: %+v %v", sum, err)
	}
	if n, err := r.c.BringBackMovie(r.ctx, r.movieID, nil); err != nil || n != 1 {
		t.Fatalf("bring back: %d %v", n, err)
	}
	if got := r.grabHeat(t); got != 1 {
		t.Fatalf("grabbed %d", got)
	}
	gs, err := r.c.grabsWhere(r.ctx, stallWatchWhere+` AND media_type = 'movie'`)
	if err != nil || len(gs) != 1 {
		t.Fatalf("grabs %v %v", gs, err)
	}
	if gs[0].ReplacesPath == "" || r.c.movieHasFileFor(r.ctx, gs[0]) {
		t.Fatalf("the bring-back grab reads as landed while it downloads (replaces %q)", gs[0].ReplacesPath)
	}
}

// Bringing back a film served from TorBox in 2160p takes a 1080p local copy: the local
// file is what was asked for, whatever its quality next to TorBox's.
func TestBringBackTakesALowerLocalCopy(t *testing.T) {
	r := newOffloadRig(t)
	r.tb.cache(heatUHD, tbFile(heatUHD+"/"+heatUHD+".mkv", 60<<30))
	if n := r.grabHeat(t); n != 1 || r.qbitAdds() != 0 {
		t.Fatalf("grabbed %d, qbit %d; want the 2160p served from TorBox", n, r.qbitAdds())
	}
	if n, err := r.c.BringBackMovie(r.ctx, r.movieID, nil); err != nil || n != 1 {
		t.Fatalf("bring back: %d %v", n, err)
	}
	dl := filepath.Join(t.TempDir(), heatHD+".mkv")
	put(t, dl, media(9000, 100))
	imp := library.NewImporter(r.movies, r.c.log)
	imp.SetRoots(r.movies, r.tv, "", "")
	imp.SetBin(library.SingleBin(r.bin))
	res, err := imp.Import(heatHD, dl)
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.c.AttachMovieImport(r.ctx, library.ImportRecord{Hash: hashFor(heatHD), TargetPath: res.TargetPath, Title: "Heat", Year: 1995,
		SizeBytes: 9000, ReleaseName: heatHD, MovieID: r.movieID, VersionID: 0})
	if err != nil || out != library.Attached {
		t.Fatalf("attach: %v %v; want the 1080p local copy taken", out, err)
	}
	if _, path, src, _ := r.movieRow(t); src != "local" || debridpath.IsLink(path) || path != res.TargetPath {
		t.Fatalf("row %s at %s", src, path)
	}
}

// Bring back refuses a file that isn't searched for (it would never come back).
func TestBringBackNeedsMonitoring(t *testing.T) {
	r := newOffloadRig(t)
	r.localHeat(t, media(8192, 100))
	if sum, err := r.c.DeleteMovieLocally(r.ctx, r.movieID, nil); err != nil || sum.Moved != 1 {
		t.Fatalf("offload: %+v %v", sum, err)
	}
	if _, err := r.c.db.Exec(`UPDATE movies SET monitored = 0 WHERE id = ?`, r.movieID); err != nil {
		t.Fatal(err)
	}
	if n, err := r.c.BringBackMovie(r.ctx, r.movieID, nil); !errors.Is(err, ErrNotMonitored) || n != 0 {
		t.Fatalf("unmonitored: %d %v", n, err)
	}
}

// A double episode (two episodes, one file): Delete (Locally) of one of them takes both,
// and a season run whose sibling isn't cached exactly leaves the file local, saying why.
func TestDeleteLocallyDoubleEpisode(t *testing.T) {
	for _, sibling := range []string{"exact", "none"} {
		t.Run("sibling "+sibling, func(t *testing.T) {
			r := newOffloadRig(t)
			s := r.addShow(t)
			c := media(8192, 50)
			p := filepath.Join(r.tv, "Lights (2019)", "Season 01", "Lights - S01E01-E02.mkv")
			put(t, p, c)
			if _, err := r.c.db.Exec(`UPDATE episodes SET has_file = 1, file_path = ?, size_bytes = ? WHERE series_id = ? AND season_number = 1 AND episode_number IN (1, 2)`, p, len(c), s.ID); err != nil {
				t.Fatal(err)
			}
			name := lightsPack + "/Lights.S01E01-E02.mkv"
			put(t, filepath.Join(r.mnt.TorBox, filepath.FromSlash(name)), c)
			if _, err := r.c.db.Exec(`INSERT INTO grabs (movie_id, title, indexer, media_type, info_hash, grabbed_at) VALUES (?, ?, 'Fake', 'series', ?, datetime('now'))`, s.ID, lightsPack, hashFor(lightsPack)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.c.db.Exec(`INSERT INTO imports (download_hash, source_path, target_path, title) VALUES (?, 'dl', 'x', ?)`, hashFor(lightsPack), lightsPack); err != nil {
				t.Fatal(err)
			}
			r.tb.cache(lightsPack, debrid.CachedFile{Name: name, Size: int64(len(c))})
			if _, err := r.d.CheckSeries(r.ctx, s.ID); err != nil {
				t.Fatal(err)
			}
			if sibling != "exact" {
				if _, err := r.c.db.Exec(`UPDATE episodes SET cache_state = 'none' WHERE series_id = ? AND episode_number = 2`, s.ID); err != nil {
					t.Fatal(err)
				}
			}
			sum, err := r.c.DeleteSeriesLocally(r.ctx, s.ID, 1, 1) // E01 only
			if err != nil || len(sum.Results) != 1 {
				t.Fatalf("summary %+v %v", sum, err)
			}
			eps := r.episodes(t, s.ID)
			if sibling == "exact" {
				if !sum.Results[0].Done || eps[1][2] != "debrid" || eps[2][2] != "debrid" || !debridpath.IsLink(p) {
					t.Fatalf("%+v; E01 %v E02 %v; want both served by one link", sum.Results[0], eps[1], eps[2])
				}
				if !strings.Contains(sum.Results[0].Label, "E02") {
					t.Errorf("label %q, want both episodes", sum.Results[0].Label)
				}
				return
			}
			if sum.Results[0].Done || !strings.Contains(sum.Results[0].Reason, "another episode") {
				t.Fatalf("%+v; want it local with a reason", sum.Results[0])
			}
			if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() || eps[1][2] != "local" || eps[2][2] != "local" {
				t.Fatalf("the file or its rows changed: %v %v", eps[1], eps[2])
			}
		})
	}
}
