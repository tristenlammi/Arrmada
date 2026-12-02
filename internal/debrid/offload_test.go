package debrid

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
)

// Delete (Locally): every failure at every step leaves the local file byte for byte where
// it was; only a finished swap lets the normal delete take it. Synthetic files only.

// offFixture is a film with a local file, its TorBox copy in Arrmada's mount, and a bin.
type offFixture struct {
	serveFixture
	p     *reqProvider
	lib   string
	bytes []byte
	bin   string
	item  Item
	file  File
}

// fakeLayout reads a synthetic "media" file: "VIDEO<n>" at its start is n seconds of video
// and audio; anything else doesn't probe.
func fakeLayout(_ context.Context, p string) (Layout, error) {
	f, err := os.Open(p)
	if err != nil {
		return Layout{}, err
	}
	defer f.Close()
	b := make([]byte, 6)
	if _, err := f.Read(b); err != nil || !bytes.HasPrefix(b, []byte("VIDEO")) {
		return Layout{}, errors.New("not media")
	}
	return Layout{Seconds: float64(b[5]), Streams: []string{"video:h264", "audio:aac"}}, nil
}

func synthetic(n int, secs byte) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	copy(b, append([]byte("VIDEO"), secs))
	return b
}

func newOffFixture(t *testing.T, content []byte) offFixture {
	t.Helper()
	f, p := newReqFixture(t)
	f.s.Probe = fakeLayout
	restore := SetLinkWaitForTest(200*time.Millisecond, 10*time.Millisecond)
	t.Cleanup(restore)
	o := offFixture{serveFixture: f, p: p, bytes: content, bin: filepath.Join(t.TempDir(), "bin")}
	o.lib = filepath.Join(f.lib, "movies", "Sintel (2010)", "Sintel (2010).mkv")
	writeBytes(t, o.lib, content)
	exec(t, f.s.DB, `UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ? WHERE id = 1`, o.lib, fmt.Sprintf(`{"size_bytes": %d}`, len(content)))
	exec(t, f.s.DB, `UPDATE movies SET cache_state = 'exact' WHERE id = 1`) // the badge, as a check left it
	o.item = Item{ID: "501", Hash: sintelHash, Name: "Sintel"}
	o.file = File{ID: "1", Name: "Sintel/Sintel.mkv", Size: int64(len(content))}
	writeBytes(t, filepath.Join(f.roots.Arrmada, "501", "Sintel", "Sintel.mkv"), content)
	return o
}

func writeBytes(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (o offFixture) req() OffloadRequest {
	return OffloadRequest{Rows: []RowRef{{Kind: RowMovie, ID: 1}}, LibraryPath: o.lib, Item: o.item, File: o.file,
		Remove: func(aside, orig string) error {
			_, err := library.RemoveToBinAs(library.SingleBin(o.bin), aside, orig)
			return err
		}}
}

// assertLocalIntact checks the library path holds the original bytes as a regular file,
// nothing is in the bin, no temp leftovers are beside it, and the row is local.
func (o offFixture) assertLocalIntact(t *testing.T) {
	t.Helper()
	fi, err := os.Lstat(o.lib)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the library path isn't the local file any more: %v %v", fi, err)
	}
	if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, o.bytes) {
		t.Fatal("the local file's bytes changed")
	}
	if es, _ := os.ReadDir(o.bin); len(es) != 0 {
		t.Errorf("%d entries in the bin", len(es))
	}
	es, _ := os.ReadDir(filepath.Dir(o.lib))
	for _, e := range es {
		if e.Name() != filepath.Base(o.lib) {
			t.Errorf("left beside the file: %s", e.Name())
		}
	}
	var source string
	var fid int64
	_ = o.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid)
	if source != "local" || fid != 0 {
		t.Errorf("row %s %d, want local", source, fid)
	}
	if j := o.s.journalRead(context.Background()); len(j) != 0 {
		t.Errorf("journal left: %v", j)
	}
}

// assertBinned checks the swap finished: a link at the path, the original bytes in the
// bin recorded as coming from the path, and the row served from TorBox.
func (o offFixture) assertBinned(t *testing.T, res OffloadResult) {
	t.Helper()
	if !debridpath.IsLink(o.lib) {
		t.Fatal("no TorBox link at the library path")
	}
	binned := filepath.Join(o.bin, filepath.Base(filepath.Dir(o.lib)), filepath.Base(o.lib))
	if got, err := os.ReadFile(binned); err != nil || !bytes.Equal(got, o.bytes) {
		t.Fatalf("the bin doesn't hold the local file's bytes: %v", err)
	}
	if m := library.ReadRecycleMeta(binned); m.Orig != o.lib {
		t.Errorf("bin records %q, want %q", m.Orig, o.lib)
	}
	var source string
	var fid int64
	_ = o.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid)
	if source != "debrid" || fid != res.FileID || fid == 0 {
		t.Errorf("row %s %d, want served by %d", source, fid, res.FileID)
	}
	if res.Freed != int64(len(o.bytes)) {
		t.Errorf("freed %d", res.Freed)
	}
}

func TestOffloadSwapsAndBins(t *testing.T) {
	o := newOffFixture(t, synthetic(4096, 90))
	res, err := o.s.Offload(context.Background(), o.req())
	if err != nil {
		t.Fatal(err)
	}
	o.assertBinned(t, res)
	if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, o.bytes) {
		t.Error("reading through the link doesn't give the same bytes")
	}
	if j := o.s.journalRead(context.Background()); len(j) != 0 {
		t.Errorf("journal left: %v", j)
	}
}

// Each failure before or after the swap leaves the local file exactly as it was.
func TestOffloadFailuresLeaveTheFile(t *testing.T) { offloadFailures(t) }

// The same through the fallbacks (a filesystem that refuses renameat2's flags: NFS, CIFS,
// Unraid's FUSE /mnt/user).
func TestOffloadFailuresLeaveTheFileFallback(t *testing.T) {
	defer debridpath.ForceFallbackForTest()()
	offloadFailures(t)
	t.Run("success", func(t *testing.T) {
		o := newOffFixture(t, synthetic(4096, 90))
		res, err := o.s.Offload(context.Background(), o.req())
		if err != nil {
			t.Fatal(err)
		}
		o.assertBinned(t, res)
	})
}

func offloadFailures(t *testing.T) {
	cases := map[string]func(o *offFixture, r *OffloadRequest) func(){
		"size mismatch": func(o *offFixture, r *OffloadRequest) func() { r.File.Size++; return nil },
		"probe mismatch": func(o *offFixture, r *OffloadRequest) func() {
			writeBytes(t, filepath.Join(o.roots.Arrmada, "501", "Sintel", "Sintel.mkv"), synthetic(len(o.bytes), 30))
			return nil
		},
		"not media on TorBox": func(o *offFixture, r *OffloadRequest) func() {
			garbage := make([]byte, len(o.bytes))
			writeBytes(t, filepath.Join(o.roots.Arrmada, "501", "Sintel", "Sintel.mkv"), garbage)
			return nil
		},
		"link never shows": func(o *offFixture, r *OffloadRequest) func() {
			_ = os.Remove(filepath.Join(o.roots.Arrmada, "501", "Sintel", "Sintel.mkv"))
			return nil
		},
		"swap fails": func(o *offFixture, r *OffloadRequest) func() {
			// Something replaces the file in the instant before the exchange: the swap
			// sees another file come out and puts everything back.
			return debridpath.SetSwapInHookForTest(func(p string) {
				_ = os.Rename(p, p+".moved")
				writeBytes(t, p, o.bytes) // same bytes, another file
			})
		},
		"record fails": func(o *offFixture, r *OffloadRequest) func() {
			return SetOffloadStepForTest(func(step string) {
				if step == "swapped" {
					exec(t, o.s.DB, `UPDATE movies SET source = 'local', has_file = 1, movie_file_path = '/elsewhere.mkv' WHERE id = 1`)
				}
			})
		},
		"panic after the swap": func(o *offFixture, r *OffloadRequest) func() {
			return SetOffloadStepForTest(func(step string) {
				if step == "swapped" {
					panic("boom")
				}
			})
		},
		"panic after the record": func(o *offFixture, r *OffloadRequest) func() {
			return SetOffloadStepForTest(func(step string) {
				if step == "recorded" {
					panic("boom")
				}
			})
		},
		"recycle bin refuses": func(o *offFixture, r *OffloadRequest) func() {
			r.Remove = func(aside, orig string) error {
				_, err := library.RemoveToBinAs(refusingBin{}, aside, orig)
				return err
			}
			return nil
		},
		"delete leaves the file": func(o *offFixture, r *OffloadRequest) func() {
			r.Remove = func(string, string) error { return nil }
			return nil
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			o := newOffFixture(t, synthetic(4096, 90))
			r := o.req()
			if undo := setup(&o, &r); undo != nil {
				defer undo()
			}
			_, err := o.s.Offload(context.Background(), r)
			if err == nil {
				t.Fatal("Offload succeeded")
			}
			o.s.WaitCleanup()
			if name == "swap fails" {
				// The other file is at the path; the original is where the test moved it,
				// untouched. Nothing was deleted.
				if got, _ := os.ReadFile(o.lib + ".moved"); !bytes.Equal(got, o.bytes) {
					t.Fatal("the original file's bytes changed")
				}
				if fi, err := os.Lstat(o.lib); err != nil || !fi.Mode().IsRegular() {
					t.Fatal("the file at the path was replaced by a link")
				}
				if es, _ := os.ReadDir(o.bin); len(es) != 0 {
					t.Errorf("%d entries in the bin", len(es))
				}
				return
			}
			if name == "record fails" {
				exec(t, o.s.DB, `UPDATE movies SET movie_file_path = ? WHERE id = 1`, o.lib)
			}
			o.assertLocalIntact(t)
			var files int
			_ = o.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_files`).Scan(&files)
			if files != 0 {
				t.Errorf("%d TorBox files still recorded", files)
			}
		})
	}
}

type refusingBin struct{}

func (refusingBin) For(string) (string, error) { return "", errors.New("bin full") }

// Paused (and Off) never offload.
func TestOffloadOnlyWhileOn(t *testing.T) {
	o := newOffFixture(t, synthetic(4096, 90))
	ctx := context.Background()
	_ = o.s.Settings.Set(ctx, KeyState, string(StatePaused))
	if _, err := o.s.Offload(context.Background(), o.req()); !errors.Is(err, ErrNotOn) {
		t.Fatalf("paused: %v", err)
	}
	if _, err := o.s.ExactSource(context.Background(), RowRef{Kind: RowMovie, ID: 1}); !errors.Is(err, ErrNotOn) {
		t.Fatalf("paused re-check: %v", err)
	}
	_ = o.s.Settings.Set(ctx, KeyState, string(StateOn))
	o.assertLocalIntact(t)
}

// A crash between the swap and the delete: the next sweep (or start) puts the local file
// back and the row back to local. Also a crash in the middle of a fallback exchange (the
// file at its third name), and one before the swap (only the temp link is removed).
func TestOffloadCrashRecovery(t *testing.T) {
	for _, how := range []string{"after the swap", "mid fallback exchange", "before the swap"} {
		t.Run(how, func(t *testing.T) {
			o := newOffFixture(t, synthetic(4096, 90))
			ctx := context.Background()
			target := filepath.Join(o.roots.Arrmada, "501", "Sintel", "Sintel.mkv")
			unlock := debridpath.Lock(o.lib)
			want, _ := os.Lstat(o.lib)
			fileRow, err := o.s.recordPending(ctx, o.req())
			if err != nil {
				t.Fatal(err)
			}
			tmp, err := debridpath.MakeOffloadLink(o.lib, target)
			if err != nil {
				t.Fatal(err)
			}
			e := journalEntry{Path: o.lib, Aside: tmp, Target: target, Size: int64(len(o.bytes)), FileID: fileRow, Rows: []RowRef{{Kind: RowMovie, ID: 1}}}
			if err := o.s.journal(ctx, &e); err != nil {
				t.Fatal(err)
			}
			switch how {
			case "after the swap":
				if err := debridpath.SwapInLink(o.lib, tmp, target, want); err != nil {
					t.Fatal(err)
				}
				if err := o.s.recordRows(ctx, e.Rows, o.lib, fileRow, int64(len(o.bytes))); err != nil {
					t.Fatal(err)
				}
			case "mid fallback exchange":
				// The local file renamed to the exchange's third name, the link not moved yet.
				xchg := filepath.Join(filepath.Dir(o.lib), fmt.Sprintf(".arrmada-xchg-%d-%s", time.Now().UnixNano(), filepath.Base(o.lib)))
				if err := os.Rename(o.lib, xchg); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmp, o.lib); err != nil {
					t.Fatal(err)
				}
			}
			unlock()
			o.s.markPending(fileRow, false) // the process that held it is gone
			o.s.RecoverOffloads(ctx)
			o.s.WaitCleanup()
			o.assertLocalIntact(t)
		})
	}
}

// A file that changed size since it was recorded, or a cached torrent with no file of its
// size, is never offloaded.
func TestExactSourceRechecks(t *testing.T) {
	o := newOffFixture(t, synthetic(4096, 90))
	ctx := context.Background()
	exec(t, o.s.DB, `UPDATE movies SET media_json = '{"size_bytes": 4096}' WHERE id = 1`)
	exec(t, o.s.DB, `INSERT INTO imports (download_hash, source_path, target_path, title) VALUES (?, 'x', ?, 'Sintel')`, sintelHash, o.lib)
	o.p.cached = map[string]Cached{sintelHash: {Hash: sintelHash, Files: []CachedFile{{Name: "Sintel/Sintel.mkv", Size: 4096}}}}
	pick, err := o.s.ExactSource(ctx, RowRef{Kind: RowMovie, ID: 1})
	if err != nil || pick.Hash != sintelHash || pick.Size != 4096 || pick.Name != "Sintel/Sintel.mkv" {
		t.Fatalf("pick %+v %v", pick, err)
	}
	o.p.cached = map[string]Cached{sintelHash: {Hash: sintelHash, Files: []CachedFile{{Name: "Sintel/Sintel.mkv", Size: 4097}}}}
	if _, err := o.s.ExactSource(ctx, RowRef{Kind: RowMovie, ID: 1}); !errors.Is(err, ErrNotExact) {
		t.Fatalf("a different size: %v", err)
	}
	o.p.cached = map[string]Cached{}
	if _, err := o.s.ExactSource(ctx, RowRef{Kind: RowMovie, ID: 1}); !errors.Is(err, ErrNotExact) {
		t.Fatalf("not cached: %v", err)
	}
	writeBytes(t, o.lib, synthetic(5000, 90)) // the file changed since it was recorded
	o.p.cached = map[string]Cached{sintelHash: {Hash: sintelHash, Files: []CachedFile{{Name: "Sintel/Sintel.mkv", Size: 4096}}}}
	if _, err := o.s.ExactSource(ctx, RowRef{Kind: RowMovie, ID: 1}); !errors.Is(err, ErrNotExact) {
		t.Fatalf("changed file: %v", err)
	}
}

// Two Delete (Locally)s of one file at once: one swaps, the other finds no local file;
// the bytes are in the bin exactly once.
func TestOffloadTwiceAtOnce(t *testing.T) {
	o := newOffFixture(t, synthetic(4096, 90))
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = o.s.Offload(context.Background(), o.req())
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("results %v; want exactly one swap", errs)
	}
	n := 0
	_ = filepath.WalkDir(o.bin, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasSuffix(p, library.RecycleMetaExt) {
			if b, _ := os.ReadFile(p); bytes.Equal(b, o.bytes) {
				n++
			}
		}
		return nil
	})
	if n != 1 || !debridpath.IsLink(o.lib) {
		t.Fatalf("%d copies in the bin, link %v", n, debridpath.IsLink(o.lib))
	}
}

// A Delete (Locally) racing an import that replaces the file the normal way (the old file
// to the bin, then the new one placed): whatever the order, the original bytes are in the
// bin or at the path, and the import's file ends up at the path.
func TestOffloadRacingAnImport(t *testing.T) {
	for i := 0; i < 40; i++ {
		o := newOffFixture(t, synthetic(4096, 90))
		fresh := synthetic(4096, 91)
		src := filepath.Join(t.TempDir(), "dl.mkv")
		writeBytes(t, src, fresh)
		req := o.req()
		req.Checked, _ = os.Lstat(o.lib) // as the re-check saw it
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = o.s.Offload(context.Background(), req)
		}()
		go func() {
			defer wg.Done()
			// The import: recycle what's at the path (a link only unlinks), place the file.
			if _, err := library.RemoveToBin(library.SingleBin(o.bin), o.lib); err != nil {
				t.Error(err)
				return
			}
			if err := os.Rename(src, o.lib); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		o.s.WaitCleanup()
		if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, fresh) {
			t.Fatalf("round %d: the import's file isn't at the path", i)
		}
		found := false
		_ = filepath.WalkDir(o.bin, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if b, _ := os.ReadFile(p); bytes.Equal(b, o.bytes) {
					found = true
				}
			}
			return nil
		})
		if !found {
			t.Fatalf("round %d: the original file's bytes are gone", i)
		}
	}
}

// Real ffprobe on synthetic media (the test image has ffmpeg): a probe of the same file
// through a link matches, a different encode of the same size doesn't.
func TestOffloadRealProbe(t *testing.T) {
	if _, err := osexec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg isn't installed")
	}
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.mkv"), filepath.Join(dir, "b.mkv")
	makeMedia(t, a, 4)
	makeMedia(t, b, 2)
	content, _ := os.ReadFile(a)
	o := newOffFixture(t, content)
	o.s.Probe = nil // ffprobe
	res, err := o.s.Offload(context.Background(), o.req())
	if err != nil {
		t.Fatal(err)
	}
	o.assertBinned(t, res)

	// A different (shorter) encode padded to the same size: the probe tells them apart.
	o2 := newOffFixture(t, content)
	o2.s.Probe = nil
	other, _ := os.ReadFile(b)
	if len(other) > len(content) {
		t.Skip("the shorter encode came out bigger")
	}
	other = append(other, make([]byte, len(content)-len(other))...)
	writeBytes(t, filepath.Join(o2.roots.Arrmada, "501", "Sintel", "Sintel.mkv"), other)
	if _, err := o2.s.Offload(context.Background(), o2.req()); !errors.Is(err, ErrProbe) {
		t.Fatalf("a different encode: %v", err)
	}
	o2.assertLocalIntact(t)
}

func makeMedia(t *testing.T, out string, secs int) {
	t.Helper()
	cmd := osexec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", fmt.Sprintf("testsrc=duration=%d:size=96x64:rate=10", secs),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", secs), "-c:v", "mpeg4", "-c:a", "aac", "-shortest", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, b)
	}
}
