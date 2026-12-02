package automation

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Bulk Delete (Locally) from the Movies and TV lists runs each title's own Delete
// (Locally): only files TorBox has cached exactly or has another release recorded for go;
// a title only partly cached keeps the rest on disk, and one with nothing cached is skipped
// without a file touched.

// allowTitleCheck lets the next title's Check TorBox search for other releases at once (a
// title check searches at most once a gap, whatever title).
func (r *offloadRig) allowTitleCheck() {
	r.set.mu.Lock()
	r.set.m["debrid.equiv_title_at"] = ""
	r.set.mu.Unlock()
}

// snapshot is every regular file under dir with its bytes (links left out).
func snapshot(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			out[p] = b
		}
		return nil
	})
	return out
}

func TestBulkDeleteLocallyFilms(t *testing.T) {
	r := newEquivRig(t)
	content := media(8192, 100)
	heat := r.localHeat(t, content) // cached exactly
	// A second film with nothing on TorBox.
	other := r.addMovie(t, 950, "Ronin", 1998)
	op := filepath.Join(r.movies, "Ronin (1998)", "Ronin (1998).mkv")
	put(t, op, media(4096, 90))
	if _, err := r.c.db.Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = '{"size_bytes": 4096}' WHERE id = ?`, op, other); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, r.movies)
	var seen []string
	sum, err := r.c.DeleteLocallyBulk(r.ctx, debrid.MediaMovie, []int64{r.movieID, other, r.movieID}, func(done, total int, title string) {
		seen = append(seen, fmt.Sprintf("%d/%d %s", done, total, title))
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Titles) != 2 || sum.Moved != 1 || sum.Stayed != 0 || sum.Skipped != 1 || sum.FreedBytes != int64(len(content)) {
		t.Fatalf("summary %+v", sum)
	}
	if sum.Titles[1].ID != other || sum.Titles[1].Skipped != "nothing cached on TorBox" || sum.Titles[1].Kept != 1 {
		t.Errorf("Ronin: %+v", sum.Titles[1])
	}
	if strings.Join(seen, ";") != "0/2 Heat;1/2 Ronin;2/2 " {
		t.Errorf("progress %q", seen)
	}
	// Only Heat's file went (into the bin); everything else under the library is as it was.
	if !debridpath.IsLink(heat) || r.binHolds(t, content) != 1 {
		t.Fatal("Heat wasn't swapped for TorBox's copy")
	}
	after := snapshot(t, r.movies)
	for p, b := range before {
		if p == heat {
			continue
		}
		if !bytes.Equal(after[p], b) {
			t.Errorf("%s changed", p)
		}
	}
	if len(after) != len(before)-1 {
		t.Errorf("%d files now, want %d", len(after), len(before)-1)
	}
}

// A show only partly cached: its cached episodes go, the uncached one stays untouched (it's
// never tried), and the summary says so.
func TestBulkDeleteLocallyPartlyCachedShow(t *testing.T) {
	r := newEquivRig(t)
	id, contents := lightsSeason(t, r, "Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv", "Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv")
	if _, err := r.d.CheckSeries(r.ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := r.episodeStates(t, id); strings.Join(got, ",") != "equivalent,equivalent," {
		t.Fatalf("states %v", got)
	}
	var e3 string
	_ = r.c.db.QueryRow(`SELECT file_path FROM episodes WHERE series_id = ? AND episode_number = 3`, id).Scan(&e3)
	tb := r.tb.count("add")
	sum, err := r.c.DeleteLocallyBulk(r.ctx, debrid.MediaSeries, []int64{id}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Titles) != 1 || sum.Moved != 2 || sum.Stayed != 0 || sum.Titles[0].Kept != 1 || sum.Titles[0].Summary == nil {
		t.Fatalf("summary %+v", sum)
	}
	for _, res := range sum.Titles[0].Summary.Results {
		if res.Episode == 3 {
			t.Errorf("E03 was tried: %+v", res)
		}
	}
	if !contents[3].at(e3) || debridpath.IsLink(e3) {
		t.Fatal("E03's local file changed")
	}
	for e := 1; e <= 2; e++ {
		if r.binHoldsBig(t, contents[e]) != 1 {
			t.Errorf("E%02d isn't in the bin", e)
		}
	}
	if r.tb.count("add")-tb != 1 {
		t.Errorf("%d TorBox adds, want the one pack", r.tb.count("add")-tb)
	}
}

// Paused (or Off): refused before anything; paused part way: the rest isn't touched.
func TestBulkDeleteLocallyRefusedWhilePaused(t *testing.T) {
	r := newEquivRig(t)
	content := media(8192, 100)
	heat := r.localHeat(t, content)
	if _, err := r.d.SetState(r.ctx, debrid.StatePaused); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.DeleteLocallyBulk(r.ctx, debrid.MediaMovie, []int64{r.movieID}, nil); !errors.Is(err, debrid.ErrNotOn) {
		t.Fatalf("paused: %v", err)
	}
	if b, _ := os.ReadFile(heat); !bytes.Equal(b, content) || debridpath.IsLink(heat) {
		t.Fatal("Heat's file was touched while paused")
	}
	if _, err := r.d.SetState(r.ctx, debrid.StateOn); err != nil {
		t.Fatal(err)
	}
	// Paused while the first title runs: the second isn't reached.
	other := r.addMovie(t, 950, "Ronin", 1998)
	sum, err := r.c.DeleteLocallyBulk(r.ctx, debrid.MediaMovie, []int64{other, r.movieID}, func(done, _ int, _ string) {
		if done == 1 {
			_, _ = r.d.SetState(r.ctx, debrid.StatePaused)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Moved != 0 || sum.Stopped == "" || !strings.HasPrefix(sum.Titles[1].Skipped, "not reached") {
		t.Fatalf("summary %+v", sum)
	}
	if b, _ := os.ReadFile(heat); !bytes.Equal(b, content) || debridpath.IsLink(heat) {
		t.Fatal("Heat's file was touched after the pause")
	}
}
