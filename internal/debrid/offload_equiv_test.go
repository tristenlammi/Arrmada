package debrid

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
)

// Delete (Locally) onto another release (offload_equiv.go): every failure at every step
// leaves the local file byte for byte where it was, and its record as it was; only a
// finished swap sends it to the bin. Both ways: the new release's name the same as the
// local file's (an exchange at the path) and another name (link placed, then the file set
// aside). Synthetic files only.

const (
	equivOldRelease = "Sintel.2010.1080p.BluRay.x264-OLD"
	equivNewRelease = "Sintel.2010.1080p.WEB-DL.x264-NEW"
)

// equivFixture is offFixture with the film reading equivalent and TorBox's copy a
// different file (another release) of the same length.
type equivFixture struct {
	offFixture
	copy    []byte
	newPath string
}

// wideLayout is fakeLayout with a 1080p picture.
func wideLayout(ctx context.Context, p string) (Layout, error) {
	l, err := fakeLayout(ctx, p)
	if err == nil {
		l.Width, l.Height = 1920, 1080
	}
	return l, err
}

func newEquivFixture(t *testing.T, moved bool) equivFixture {
	t.Helper()
	o := newOffFixture(t, synthetic(4096, 90))
	o.s.Probe = wideLayout
	e := equivFixture{offFixture: o, copy: synthetic(6000, 90), newPath: o.lib}
	if moved {
		e.newPath = filepath.Join(filepath.Dir(o.lib), "Sintel (2010) WEBDL-1080p.mkv")
	}
	exec(t, o.s.DB, `UPDATE movies SET cache_state = 'equivalent', cache_checked_at = 77, source_release = ? WHERE id = 1`, equivOldRelease)
	exec(t, o.s.DB, `INSERT INTO debrid_equivalents (kind, row_id, info_hash, release_title, local_path, local_size) VALUES ('movie', 1, ?, ?, ?, ?)`,
		h('e'), equivNewRelease, o.lib, len(o.bytes))
	e.file = File{ID: "1", Name: "Sintel/Sintel.WEB.mkv", Size: int64(len(e.copy))}
	writeBytes(t, filepath.Join(o.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv"), e.copy)
	return e
}

// check is the caller's probe and record: the same content, then an import's record.
func (e equivFixture) check(ctx context.Context, local, link string) ([]RowValues, error) {
	a, err := e.s.ProbeLayout(ctx, local)
	if err != nil {
		return nil, err
	}
	b, err := e.s.ProbeLayout(ctx, link)
	if err != nil {
		return nil, err
	}
	if err := SameContent(a, b, false); err != nil {
		return nil, err
	}
	return []RowValues{{Row: RowRef{Kind: RowMovie, ID: 1}, Cols: map[string]any{
		"source_release": equivNewRelease, "media_json": `{"size_bytes": 6000}`, "converted_from_release": "",
		"converted_from_size": int64(0), "upgrade_hold": int64(0), "file_missing_since": nil,
	}}}, nil
}

func (e equivFixture) req() OffloadRequest {
	r := e.offFixture.req()
	r.Equivalent = &EquivalentSwap{NewPath: e.newPath, Check: e.check}
	return r
}

// assertIntact is assertLocalIntact plus the old record (path, release, the badge) and
// nothing at the new path.
func (e equivFixture) assertIntact(t *testing.T) {
	t.Helper()
	e.assertLocalIntact(t)
	var path, rel, state string
	var checked int64
	_ = e.s.DB.QueryRow(`SELECT movie_file_path, source_release, cache_state, cache_checked_at FROM movies WHERE id = 1`).Scan(&path, &rel, &state, &checked)
	if path != e.lib || rel != equivOldRelease || state != CacheEquivalent || checked != 77 {
		t.Errorf("record %q %q %q %d, want the old one back", path, rel, state, checked)
	}
	if e.newPath != e.lib {
		if _, err := os.Lstat(e.newPath); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("something is left at the new path: %v", err)
		}
	}
	var files int
	_ = e.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_files`).Scan(&files)
	if files != 0 {
		t.Errorf("%d TorBox files still recorded", files)
	}
}

// assertSwapped checks a finished swap: the link at the new path reads TorBox's copy, the
// original is in the bin as its own path, nothing is at the old path (when it moved), and
// the row is the new release's, served from TorBox.
func (e equivFixture) assertSwapped(t *testing.T, res OffloadResult) {
	t.Helper()
	if !debridpath.IsLink(e.newPath) {
		t.Fatal("no TorBox link at the new path")
	}
	if got, _ := os.ReadFile(e.newPath); !bytes.Equal(got, e.copy) {
		t.Error("the link doesn't read TorBox's copy")
	}
	if e.newPath != e.lib {
		if _, err := os.Lstat(e.lib); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the old path still has something: %v", err)
		}
	}
	binned := filepath.Join(e.bin, filepath.Base(filepath.Dir(e.lib)), filepath.Base(e.lib))
	if got, err := os.ReadFile(binned); err != nil || !bytes.Equal(got, e.bytes) {
		t.Fatalf("the bin doesn't hold the local file: %v", err)
	}
	if m := library.ReadRecycleMeta(binned); m.Orig != e.lib {
		t.Errorf("bin records %q, want %q", m.Orig, e.lib)
	}
	var path, rel, source, media string
	var fid int64
	_ = e.s.DB.QueryRow(`SELECT movie_file_path, source_release, source, debrid_file_id, media_json FROM movies WHERE id = 1`).Scan(&path, &rel, &source, &fid, &media)
	if path != e.newPath || rel != equivNewRelease || source != "debrid" || fid != res.FileID || !strings.Contains(media, "6000") {
		t.Errorf("record %q %q %s %d %s", path, rel, source, fid, media)
	}
	if res.Freed != int64(len(e.bytes)) {
		t.Errorf("freed %d", res.Freed)
	}
	if j := e.s.journalRead(context.Background()); len(j) != 0 {
		t.Errorf("journal left: %v", j)
	}
}

func TestEquivalentSwap(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "same name", true: "new name"}[moved], func(t *testing.T) {
			e := newEquivFixture(t, moved)
			res, err := e.s.Offload(context.Background(), e.req())
			if err != nil {
				t.Fatal(err)
			}
			e.assertSwapped(t, res)
		})
	}
}

// An exact file isn't swapped for another release, and an equivalent never goes the exact
// way (its size isn't TorBox's).
func TestEquivalentNeedsItsState(t *testing.T) {
	e := newEquivFixture(t, true)
	exec(t, e.s.DB, `UPDATE movies SET cache_state = 'exact' WHERE id = 1`)
	if _, err := e.s.Offload(context.Background(), e.req()); !errors.Is(err, ErrNoEquivalent) {
		t.Fatalf("exact row swapped for another release: %v", err)
	}
	exec(t, e.s.DB, `UPDATE movies SET cache_state = 'equivalent', cache_checked_at = 77 WHERE id = 1`)
	r := e.req()
	r.Equivalent = nil
	if _, err := e.s.Offload(context.Background(), r); err == nil {
		t.Fatal("an equivalent went the exact way")
	}
	e.assertIntact(t)
}

func TestEquivalentFailuresLeaveTheFile(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "same name", true: "new name"}[moved], func(t *testing.T) { equivFailures(t, moved) })
	}
}

// The same through the fallbacks (filesystems without renameat2's flags).
func TestEquivalentFailuresLeaveTheFileFallback(t *testing.T) {
	defer debridpath.ForceFallbackForTest()()
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "same name", true: "new name"}[moved], func(t *testing.T) {
			equivFailures(t, moved)
			e := newEquivFixture(t, moved)
			res, err := e.s.Offload(context.Background(), e.req())
			if err != nil {
				t.Fatal(err)
			}
			e.assertSwapped(t, res)
		})
	}
}

func equivFailures(t *testing.T, moved bool) {
	panicAt := func(at string) func(e *equivFixture, r *OffloadRequest) func() {
		return func(e *equivFixture, r *OffloadRequest) func() {
			return SetOffloadStepForTest(func(step string) {
				if step == at {
					panic("boom")
				}
			})
		}
	}
	cases := map[string]func(e *equivFixture, r *OffloadRequest) func(){
		"duration mismatch": func(e *equivFixture, r *OffloadRequest) func() {
			writeBytes(t, filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv"), synthetic(len(e.copy), 30))
			return nil
		},
		"worse picture": func(e *equivFixture, r *OffloadRequest) func() {
			e.s.Probe = func(ctx context.Context, p string) (Layout, error) {
				l, err := wideLayout(ctx, p)
				if strings.Contains(p, "arrmada-offload") || strings.Contains(p, "WEBDL") || debridpath.IsLink(p) {
					l.Width, l.Height = 1280, 720
				}
				return l, err
			}
			return nil
		},
		"not media on TorBox": func(e *equivFixture, r *OffloadRequest) func() {
			writeBytes(t, filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv"), make([]byte, len(e.copy)))
			return nil
		},
		"link never shows": func(e *equivFixture, r *OffloadRequest) func() {
			_ = os.Remove(filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv"))
			return nil
		},
		"the check refuses": func(e *equivFixture, r *OffloadRequest) func() {
			r.Equivalent.Check = func(context.Context, string, string) ([]RowValues, error) {
				return nil, errors.New("adds audio the profile avoids")
			}
			return nil
		},
		"a column it may not set": func(e *equivFixture, r *OffloadRequest) func() {
			r.Equivalent.Check = func(ctx context.Context, l, k string) ([]RowValues, error) {
				v, err := e.check(ctx, l, k)
				if err == nil {
					v[0].Cols["quality_profile"] = "x"
				}
				return v, err
			}
			return nil
		},
		"record fails": func(e *equivFixture, r *OffloadRequest) func() {
			return SetOffloadStepForTest(func(step string) {
				if step == "swapped" || step == "placed" {
					exec(t, e.s.DB, `UPDATE movies SET media_json = '{"size_bytes": 1}' WHERE id = 1`)
				}
			})
		},
		"panic after the swap":      panicAt("swapped"),
		"panic after placing":       panicAt("placed"),
		"panic after the record":    panicAt("recorded"),
		"panic after setting aside": panicAt("aside"),
		"recycle bin refuses": func(e *equivFixture, r *OffloadRequest) func() {
			r.Remove = func(aside, orig string) error {
				_, err := library.RemoveToBinAs(refusingBin{}, aside, orig)
				return err
			}
			return nil
		},
		"delete leaves the file": func(e *equivFixture, r *OffloadRequest) func() {
			r.Remove = func(string, string) error { return nil }
			return nil
		},
	}
	if moved {
		delete(cases, "panic after the swap")
	} else {
		delete(cases, "panic after placing")
		delete(cases, "panic after setting aside")
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEquivFixture(t, moved)
			r := e.req()
			if undo := setup(&e, &r); undo != nil {
				defer undo()
			}
			if _, err := e.s.Offload(context.Background(), r); err == nil {
				t.Fatal("Offload succeeded")
			}
			e.s.WaitCleanup()
			if name == "record fails" {
				// The test changed the recorded size itself; put it back to compare the rest.
				exec(t, e.s.DB, `UPDATE movies SET media_json = '{"size_bytes": 4096}', cache_state = 'equivalent', cache_checked_at = 77 WHERE id = 1`)
			}
			e.assertIntact(t)
		})
	}
}

// The new release's name taken by another file: refused, and that file and the local file
// are left exactly as they are.
func TestEquivalentNewPathTaken(t *testing.T) {
	e := newEquivFixture(t, true)
	other := synthetic(100, 5)
	writeBytes(t, e.newPath, other)
	_, err := e.s.Offload(context.Background(), e.req())
	if !errors.Is(err, ErrPathTaken) {
		t.Fatalf("err %v, want ErrPathTaken", err)
	}
	if got, _ := os.ReadFile(e.newPath); !bytes.Equal(got, other) {
		t.Fatal("the file at the new path changed")
	}
	_ = os.Remove(e.newPath)
	e.assertIntact(t)

	// Taken in the instant between the checks and placing the link.
	restore := SetOffloadStepForTest(func(step string) {
		if step == "probed" {
			writeBytes(t, e.newPath, other)
		}
	})
	defer restore()
	_, err = e.s.Offload(context.Background(), e.req())
	if !errors.Is(err, ErrPathTaken) {
		t.Fatalf("err %v, want ErrPathTaken", err)
	}
	if got, _ := os.ReadFile(e.newPath); !bytes.Equal(got, other) {
		t.Fatal("the file at the new path changed")
	}
	_ = os.Remove(e.newPath)
	e.assertIntact(t)
}

// A crash at each point of a swap to a new name: the next sweep (or start) puts the local
// file back and the record as it was. A crash after the delete keeps the finished swap.
func TestEquivalentMovedCrashRecovery(t *testing.T) {
	for _, upto := range []string{"journal", "placed", "recorded", "aside", "deleted"} {
		t.Run(upto, func(t *testing.T) {
			e := newEquivFixture(t, true)
			ctx := context.Background()
			req := e.req()
			target := filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv")
			unlock := lockPair(e.lib, e.newPath)
			want, _ := os.Lstat(e.lib)
			fileRow, err := e.s.recordPending(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			tmp, err := debridpath.MakeOffloadLink(e.newPath, target)
			if err != nil {
				t.Fatal(err)
			}
			vals, err := e.check(ctx, e.lib, tmp)
			if err != nil {
				t.Fatal(err)
			}
			snap, err := e.s.snapshotRows(ctx, req.Rows, vals)
			if err != nil {
				t.Fatal(err)
			}
			entry := journalEntry{Path: e.lib, Aside: tmp, NewPath: e.newPath, OldAside: debridpath.AsideName(e.lib), Target: target,
				Size: want.Size(), FileID: fileRow, Rows: req.Rows, Restore: snap}
			if err := e.s.journal(ctx, &entry); err != nil {
				t.Fatal(err)
			}
			for _, st := range []string{"placed", "recorded", "aside", "deleted"} {
				if upto == "journal" {
					break
				}
				switch st {
				case "placed":
					if err := debridpath.PlaceLink(e.newPath, tmp, target); err != nil {
						t.Fatal(err)
					}
				case "recorded":
					if err := e.s.recordEquivRows(ctx, req.Rows, e.lib, e.newPath, fileRow, want.Size(), vals, CacheEquivalent); err != nil {
						t.Fatal(err)
					}
				case "aside":
					if err := debridpath.SetAside(e.lib, entry.OldAside, want); err != nil {
						t.Fatal(err)
					}
				case "deleted":
					if err := req.Remove(entry.OldAside, e.lib); err != nil {
						t.Fatal(err)
					}
				}
				if st == upto {
					break
				}
			}
			unlock()
			e.s.markPending(fileRow, false) // the process that held it is gone
			e.s.RecoverOffloads(ctx)
			e.s.WaitCleanup()
			if j := e.s.journalRead(ctx); len(j) != 0 {
				t.Fatalf("journal left: %v", j)
			}
			if upto == "deleted" {
				e.assertSwapped(t, OffloadResult{FileID: fileRow, Freed: want.Size()})
				return
			}
			e.assertIntact(t)
		})
	}
}

// Recovery never takes another file at the old path for the original: with the original
// beside it, both stay and the entry waits; with the original gone, nothing is touched.
func TestEquivalentMovedRecoveryWithAnIntruder(t *testing.T) {
	e := newEquivFixture(t, true)
	ctx := context.Background()
	req := e.req()
	target := filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv")
	want, _ := os.Lstat(e.lib)
	fileRow, _ := e.s.recordPending(ctx, req)
	tmp, _ := debridpath.MakeOffloadLink(e.newPath, target)
	vals, _ := e.check(ctx, e.lib, tmp)
	snap, _ := e.s.snapshotRows(ctx, req.Rows, vals)
	entry := journalEntry{Path: e.lib, Aside: tmp, NewPath: e.newPath, OldAside: debridpath.AsideName(e.lib), Target: target,
		Size: want.Size(), FileID: fileRow, Rows: req.Rows, Restore: snap}
	_ = e.s.journal(ctx, &entry)
	if err := debridpath.PlaceLink(e.newPath, tmp, target); err != nil {
		t.Fatal(err)
	}
	if err := e.s.recordEquivRows(ctx, req.Rows, e.lib, e.newPath, fileRow, want.Size(), vals, CacheEquivalent); err != nil {
		t.Fatal(err)
	}
	if err := debridpath.SetAside(e.lib, entry.OldAside, want); err != nil {
		t.Fatal(err)
	}
	intruder := synthetic(50, 1)
	writeBytes(t, e.lib, intruder)
	e.s.markPending(fileRow, false)
	e.s.RecoverOffloads(ctx)
	if got, _ := os.ReadFile(e.lib); !bytes.Equal(got, intruder) {
		t.Fatal("the other file at the path was touched")
	}
	if got, _ := os.ReadFile(entry.OldAside); !bytes.Equal(got, e.bytes) {
		t.Fatal("the original set aside was touched")
	}
	if len(e.s.journalRead(ctx)) != 1 {
		t.Fatal("the entry was settled on a guess")
	}
	// The intruder goes: the original is put back and everything undone.
	_ = os.Remove(e.lib)
	e.s.RecoverOffloads(ctx)
	e.s.WaitCleanup()
	e.assertIntact(t)
}

// Two Delete (Locally)s of one file onto another release at once: one swap, one copy in
// the bin, and the file is never lost.
func TestEquivalentTwiceAtOnce(t *testing.T) {
	e := newEquivFixture(t, true)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.s.Offload(context.Background(), e.req())
		}(i)
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("errs %v", errs)
	}
	var fid int64
	_ = e.s.DB.QueryRow(`SELECT debrid_file_id FROM movies WHERE id = 1`).Scan(&fid)
	e.assertSwapped(t, OffloadResult{FileID: fid, Freed: int64(len(e.bytes))})
}

func TestSameContent(t *testing.T) {
	hd := Layout{Seconds: 6000, Streams: []string{"video:h264"}, Width: 1920, Height: 1080}
	cases := []struct {
		copy Layout
		ok   bool
	}{
		{Layout{Seconds: 6025, Streams: []string{"video:hevc"}, Width: 1920, Height: 800}, true}, // 25 s off (0.5% is 30 s), scope crop
		{Layout{Seconds: 6040, Streams: []string{"video:hevc"}, Width: 1920, Height: 1080}, false},
		{Layout{Seconds: 6120, Streams: []string{"video:hevc"}, Width: 1920, Height: 1080}, false}, // 2 minutes: another cut
		{Layout{Seconds: 6000, Streams: []string{"video:hevc"}, Width: 3840, Height: 2160}, true},
		{Layout{Seconds: 6000, Streams: []string{"video:hevc"}, Width: 1280, Height: 720}, false},
		{Layout{Seconds: 6000, Streams: []string{"audio:aac"}}, false},
		{Layout{Seconds: 0, Streams: []string{"video:h264"}, Width: 1920, Height: 1080}, false},
	}
	for i, c := range cases {
		if err := SameContent(hd, c.copy, false); (err == nil) != c.ok {
			t.Errorf("case %d: %v", i, err)
		}
	}
	// A short film: the 10 s floor.
	short := Layout{Seconds: 600, Streams: []string{"video:h264"}, Width: 1920, Height: 1080}
	if SameContent(short, Layout{Seconds: 609, Streams: []string{"video:h264"}, Width: 1920, Height: 1080}, false) != nil {
		t.Error("9 s off a 10-minute film failed")
	}
	// An episode: 0.5% of 22 minutes is under the 5 s floor.
	ep := Layout{Seconds: 1320, Streams: []string{"video:h264"}, Width: 1920, Height: 1080}
	if SameContent(ep, Layout{Seconds: 1330, Streams: []string{"video:h264"}, Width: 1920, Height: 1080}, true) == nil {
		t.Error("10 s off a 22-minute episode passed (a neighbouring episode, another order)")
	}
	if SameContent(ep, Layout{Seconds: 1324, Streams: []string{"video:h264"}, Width: 1920, Height: 1080}, true) != nil {
		t.Error("4 s off a 22-minute episode failed")
	}
	// Chapters: compared only when both have more than one.
	ch := func(n int) Layout {
		return Layout{Seconds: 6000, Streams: []string{"video:h264"}, Width: 1920, Height: 1080, Chapters: n}
	}
	if SameContent(ch(12), ch(14), false) == nil {
		t.Error("12 chapters against 14 passed")
	}
	if SameContent(ch(12), ch(12), false) != nil || SameContent(ch(12), ch(1), false) != nil || SameContent(ch(0), ch(14), false) != nil {
		t.Error("chapters compared where one side has none")
	}
}

func TestParseLayoutLanguages(t *testing.T) {
	l, err := ParseLayout([]byte(`{"streams":[
		{"codec_type":"video","codec_name":"hevc","width":3840,"height":1600},
		{"codec_type":"audio","codec_name":"eac3","tags":{"language":"eng"}},
		{"codec_type":"audio","codec_name":"aac","tags":{"language":"eng"},"disposition":{"comment":1}},
		{"codec_type":"audio","codec_name":"ac3","tags":{"language":"und"}},
		{"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":1}}],
		"format":{"duration":"7200.5"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if l.Width != 3840 || l.Height != 1600 || l.ResolutionRank() != 4 || len(l.AudioLangs) != 2 || l.AudioLangs[0] != "eng" || l.AudioLangs[1] != "" {
		t.Errorf("%+v", l)
	}
	if len(l.Streams) != 4 {
		t.Errorf("streams %v (the cover is left out, the commentary kept)", l.Streams)
	}
}

// ---- the paced library search ----

func TestEquivalentSearchPacing(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	librarySetup(t, db)
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	s.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	var asked []EquivalentQuery
	s.SetEquivalentFinder(func(_ context.Context, q EquivalentQuery) (EquivalentResult, error) {
		asked = append(asked, q)
		res := EquivalentResult{Queries: 1}
		if q.Media == MediaSeries {
			res.Seasons = []int{q.Season}
		}
		if q.Media == MediaMovie && q.ID == 3 {
			res.Rows = []EquivalentRow{{Kind: RowMovie, ID: 3, Release: EquivalentRelease{Hash: h('c'), Title: "Usenet.2001.1080p.WEB-DL-X", Quality: "1080p WEB-DL"}}}
		}
		return res, nil
	})
	// Off: nothing.
	if err := s.SearchEquivalentsIfDue(ctx); err != nil || len(asked) != 0 {
		t.Fatalf("Off searched: %v %v", asked, err)
	}
	if s.EquivProgress(ctx) != nil {
		t.Fatal("progress while Off")
	}
	turnOn(t, s)
	if s.EquivRate(ctx) != 10 {
		t.Fatalf("default rate %d, want 10", s.EquivRate(ctx))
	}
	if err := s.SetEquivRate(ctx, 30); err != nil {
		t.Fatal(err)
	}
	// The biggest first: Heat 4K (4000), Usenet (3000), Alien (2000)…
	if err := s.SearchEquivalentsIfDue(ctx); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 {
		t.Fatalf("searches %v", asked)
	}
	// At 30 an hour the next waits two minutes.
	_ = s.SearchEquivalentsIfDue(ctx)
	advance(time.Minute)
	_ = s.SearchEquivalentsIfDue(ctx)
	if len(asked) != 1 {
		t.Fatalf("searched before its turn: %v", asked)
	}
	advance(time.Minute)
	_ = s.SearchEquivalentsIfDue(ctx)
	if len(asked) != 2 || asked[1].ID != 3 {
		t.Fatalf("searches %v, want Usenet second", asked)
	}
	var st string
	_ = db.QueryRow(`SELECT cache_state FROM movies WHERE id = 3`).Scan(&st)
	if st != CacheEquivalent {
		t.Fatalf("Usenet reads %q", st)
	}
	rec, err := s.EquivalentFor(ctx, RowRef{Kind: RowMovie, ID: 3})
	if err != nil || rec.Title != "Usenet.2001.1080p.WEB-DL-X" || rec.LocalSize != 3000 {
		t.Fatalf("record %+v %v", rec, err)
	}
	// The rate is adjustable, within limits.
	if err := s.SetEquivRate(ctx, 0); !errors.Is(err, ErrBadRate) {
		t.Fatalf("rate 0: %v", err)
	}
	if err := s.SetEquivRate(ctx, 60); err != nil {
		t.Fatal(err)
	}
	advance(time.Minute)
	_ = s.SearchEquivalentsIfDue(ctx)
	if len(asked) != 3 {
		t.Fatalf("at 60 an hour, a minute later: %v", asked)
	}
	// Everything searched where nothing was found isn't searched again for 30 days; Usenet,
	// where something was found, isn't searched again at all while TorBox has it.
	for i := 0; i < 20; i++ {
		advance(time.Minute)
		_ = s.SearchEquivalentsIfDue(ctx)
	}
	n := len(asked)
	p := s.EquivProgress(ctx)
	if p == nil || p.Searched != p.Total || p.Total != n || p.Found != 1 || p.FoundBytes != 3000 || p.PerHour != 60 {
		t.Fatalf("progress %+v after %d searches", p, n)
	}
	advance(29 * 24 * time.Hour)
	_ = s.SearchEquivalentsIfDue(ctx)
	if len(asked) != n {
		t.Fatal("searched again within 30 days")
	}
	advance(2 * 24 * time.Hour)
	for i := 0; i < 20; i++ {
		advance(time.Minute)
		_ = s.SearchEquivalentsIfDue(ctx)
	}
	if len(asked) != 2*n-1 {
		t.Fatalf("%d searches after 31 days, want %d (all but the one found)", len(asked)-n, n-1)
	}
	for _, q := range asked[n:] {
		if q.Media == MediaMovie && q.ID == 3 {
			t.Fatal("the film whose other release was found was searched again")
		}
	}
	// Found no more: the equivalent goes.
	if _, _, _, err := s.recordEquivalents(ctx, EquivalentQuery{Media: MediaMovie, ID: 3}, EquivalentResult{}); err != nil {
		t.Fatal(err)
	}
	_ = db.QueryRow(`SELECT cache_state FROM movies WHERE id = 3`).Scan(&st)
	if st != "" {
		t.Fatalf("Usenet still reads %q", st)
	}
	if _, err := s.EquivalentFor(ctx, RowRef{Kind: RowMovie, ID: 3}); !errors.Is(err, ErrNoEquivalent) {
		t.Fatalf("record kept: %v", err)
	}
}

// A failed search (indexers down) is tried again in a day, not in 14, and changes nothing.
func TestEquivalentSearchFailure(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	librarySetup(t, db)
	now := time.Unix(1_800_000_000, 0)
	s.Now = func() time.Time { return now }
	calls := 0
	s.SetEquivalentFinder(func(context.Context, EquivalentQuery) (EquivalentResult, error) {
		calls++
		return EquivalentResult{}, errors.New("every indexer failed")
	})
	turnOn(t, s)
	for i := 0; i < 20; i++ {
		now = now.Add(time.Minute)
		_ = s.SearchEquivalentsIfDue(ctx)
	}
	p := s.EquivProgress(ctx)
	if p.Failed != calls || p.Searched != 0 {
		t.Fatalf("progress %+v after %d failed searches", p, calls)
	}
	now = now.Add(25 * time.Hour)
	before := calls
	_ = s.SearchEquivalentsIfDue(ctx)
	if calls != before+1 {
		t.Fatal("a failed search wasn't tried again after a day")
	}
}

// The task exists only while On or Paused, beside the keeper.
func TestEquivalentTaskFollowsTheSwitch(t *testing.T) {
	ctx := context.Background()
	s, fp, _, _ := newService(t)
	s.Provider = &serveProvider{fakeProvider: fp}
	t.Cleanup(func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil); debridpath.SetMissingHook(nil) })
	fsch := &fakeSched{}
	s.AttachServing(ctx, fsch)
	if _, ok := fsch.live[EquivTask]; ok {
		t.Fatal("Off: the search task is registered")
	}
	turnOn(t, s)
	if _, ok := fsch.live[EquivTask]; !ok {
		t.Fatal("On: no search task")
	}
	if _, err := s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	if _, ok := fsch.live[EquivTask]; ok {
		t.Fatal("Off: the search task stayed")
	}
}
