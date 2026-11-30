package automation

// Live, opt-in: Phase 4's Delete (Locally) against the real TorBox account. It never runs
// in CI.
//
// On a temp database and a temp library (never real media) it:
//  1. adds Sintel (Blender's public film; the WebTorrent demo torrent, cached on TorBox)
//     and downloads its Sintel.mp4 into the temp library, recorded as the film's local
//     import from that torrent;
//  2. runs Delete (Locally) on the film through the coordinator, exactly as the admin's
//     button does: the re-check, the add (reused), the link, ffprobe through the link, the
//     swap, the local file into the temp recycle bin. A small stand-in for the rclone
//     mount fills Arrmada's mount folder from Arrmada's own WebDAV as it lists files;
//  3. reads ranges of the film through Arrmada's WebDAV and compares them with the local
//     file the bin now holds, byte for byte;
//  4. cleans up: deletes the link the way a delete does, and checks the cleanup queue
//     removed the item it added. If Sintel was in the account before, Arrmada didn't add
//     it: it's left there. Big Buck Bunny (torrent 159523006) is never touched.
//
//	ARRMADA_TORBOX_LIVE=1 TORBOX_API_KEY=… go test -count=1 -timeout 60m -run LiveDeleteLocally -v ./internal/automation
//
// It needs ffprobe (the test image has it). The key and TorBox's links are never printed.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/dav"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/debrid/torbox"
	"github.com/tristenlammi/arrmada/internal/eventbus"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/store"
)

func TestLiveDeleteLocally(t *testing.T) {
	if os.Getenv("ARRMADA_TORBOX_LIVE") != "1" {
		t.Skip("live TorBox test: set ARRMADA_TORBOX_LIVE=1 and TORBOX_API_KEY")
	}
	key := strings.TrimSpace(os.Getenv("TORBOX_API_KEY"))
	if key == "" {
		t.Skip("TORBOX_API_KEY is not set")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe isn't installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Minute)
	defer cancel()
	logs := &liveLog{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	scrub := func(s string) string { return strings.ReplaceAll(s, key, "REDACTED") }
	t.Cleanup(func() {
		if out := logs.String(); strings.Contains(out, key) || strings.Contains(strings.ToLower(out), "token=") {
			t.Error("the TorBox key or a link reached the log")
		}
	})

	client := torbox.NewWithKey(key)
	before, err := client.List(ctx)
	if err != nil {
		t.Fatalf("mylist: %s", scrub(err.Error()))
	}
	hadSintel := false
	for _, it := range before {
		if it.Hash == liveSintelHash {
			hadSintel = true
			t.Logf("Sintel is already in the account as %s; it will be used and left there", it.ID)
		}
	}
	// Whatever happens, an item this test added is removed again (never Big Buck Bunny).
	t.Cleanup(func() {
		if hadSintel {
			return
		}
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		items, err := client.List(cctx)
		if err != nil {
			t.Logf("cleanup list: %s", scrub(err.Error()))
			return
		}
		for _, it := range items {
			if it.Hash == liveSintelHash && it.ID != liveKeepItem {
				if err := client.Delete(cctx, it.ID); err != nil {
					t.Errorf("cleanup: couldn't delete %s: %s", it.ID, scrub(err.Error()))
				} else {
					t.Logf("cleanup: deleted %s", it.ID)
				}
			}
		}
	})

	// A temp database, library, bin and mount folders; debrid On.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := t.TempDir()
	moviesDir := filepath.Join(base, "media", "movies")
	bin := filepath.Join(base, "bin")
	roots := debridpath.Roots{Arrmada: filepath.Join(base, "mnt", "arrmada"), TorBox: filepath.Join(base, "mnt", "torbox")}
	for _, d := range []string{moviesDir, roots.Arrmada, roots.TorBox} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	set := &tbSettings{m: map[string]string{debrid.KeyMountArrmada: roots.Arrmada, debrid.KeyMountTorBox: roots.TorBox}}
	svc := &debrid.Service{DB: st.DB(), Settings: set, Keys: tbKeys{set}, Provider: liveGuard{client},
		ForKey: func(k string) debrid.Provider { return liveGuard{client.WithKey(k)} }, Log: log}
	defer func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil) }()
	if res, err := svc.SetKey(ctx, key); err != nil || !res.OK {
		t.Fatalf("connection check: %+v %v", res, err)
	}
	if _, err := svc.SetState(ctx, debrid.StateOn); err != nil {
		t.Fatalf("on: %v", err)
	}
	q := quality.NewService(st.DB())
	createDefault(t, q, quality.StoredProfile{MediaType: quality.MediaMovie, Name: "Any"})
	c := &Coordinator{db: st.DB(), log: log, bus: eventbus.New(log), quality: q,
		movies: movies.NewService(st.DB(), nil, nil, moviesDir, "", nil, log)}
	c.SetDebrid(svc)
	c.SetBin(library.SingleBin(bin))
	m, err := movies.NewRepo(st.DB()).Create(ctx, movies.Movie{TMDBID: 45745, Title: "Sintel", Year: 2010, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Sintel into the account, and its film downloaded into the temp library.
	acq, err := svc.Acquire(ctx, liveSintelHash)
	if err != nil {
		t.Fatalf("add Sintel: %s", scrub(err.Error()))
	}
	video, ok := movieVideo(acq.Item.Files)
	if !ok {
		t.Fatalf("no video in Sintel's files: %v", acq.Item.Files)
	}
	t.Logf("item %s (added by this test: %v), file %q, %d bytes", acq.Item.ID, acq.Added, video.Name, video.Size)
	lib := filepath.Join(moviesDir, "Sintel (2010)", "Sintel (2010)"+filepath.Ext(video.Name))
	link, err := client.Link(ctx, acq.Item.ID, video.ID)
	if err != nil {
		t.Fatalf("requestdl: %s", scrub(err.Error()))
	}
	t0 := time.Now()
	if err := liveDownload(ctx, link, lib); err != nil {
		t.Fatalf("download: %s", scrub(dav.Redact(err)))
	}
	t.Logf("downloaded the local copy in %s", time.Since(t0).Round(time.Second))
	local, err := os.ReadFile(lib)
	if err != nil || int64(len(local)) != video.Size {
		t.Fatalf("local copy: %d bytes, %v", len(local), err)
	}
	if _, err := st.DB().Exec(`UPDATE movies SET has_file = 1, movie_file_path = ?, media_json = ? WHERE id = ?`, lib, fmt.Sprintf(`{"size_bytes": %d}`, video.Size), m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`INSERT INTO imports (download_hash, source_path, target_path, title, movie_id, version_id) VALUES (?, 'live', ?, 'Sintel', ?, 0)`, liveSintelHash, lib, m.ID); err != nil {
		t.Fatal(err)
	}
	files, err := svc.CheckMovie(ctx, m.ID)
	if err != nil || len(files.Files) != 1 || files.Files[0].State != debrid.CacheExact {
		t.Fatalf("cache check: %+v %v", files, err)
	}

	// Arrmada's WebDAV, and a stand-in for the rclone mount of it: each file it lists is
	// fetched through it into the mount folder (what rclone would serve).
	h := &dav.Handler{Source: svc, Prefix: debrid.DAVPath, Log: log}
	srv := httptest.NewServer(h)
	defer srv.Close()
	mi, err := svc.MountInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mountCtx, stopMount := context.WithCancel(ctx)
	defer stopMount()
	go liveMount(mountCtx, t, svc, srv.URL, mi, roots.Arrmada)
	restore := debrid.SetLinkWaitForTest(15*time.Minute, 2*time.Second)
	defer restore()

	// 2. Delete (Locally), as the admin's button runs it.
	t0 = time.Now()
	sum, err := c.DeleteMovieLocally(ctx, m.ID, nil)
	if err != nil || sum.Moved != 1 {
		t.Fatalf("Delete (Locally): %+v %v\nlog:\n%s", sum, err, scrub(logs.String()))
	}
	t.Logf("Delete (Locally) took %s: %+v", time.Since(t0).Round(time.Second), sum.Results[0])
	stopMount()
	if !debridpath.IsLink(lib) {
		t.Fatal("no link at the film's path")
	}
	binned := filepath.Join(bin, "Sintel (2010)", filepath.Base(lib))
	kept, err := os.ReadFile(binned)
	if err != nil || !bytes.Equal(kept, local) {
		t.Fatalf("the bin doesn't hold the local file: %v", err)
	}

	// 3. The film plays through Arrmada's WebDAV: ranges match the local file's bytes.
	var itemID, filePath string
	if err := st.DB().QueryRow(`SELECT i.remote_id, f.path FROM movies mv JOIN debrid_files f ON f.id = mv.debrid_file_id JOIN debrid_items i ON i.id = f.item_id WHERE mv.id = ?`, m.ID).
		Scan(&itemID, &filePath); err != nil {
		t.Fatal(err)
	}
	fileURL := srv.URL + debrid.DAVPath + itemID + "/" + (&url.URL{Path: filePath}).EscapedPath()
	for _, off := range []int64{0, video.Size / 2, video.Size - 65536} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
		req.SetBasicAuth(mi.User, mi.Password)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+65535))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET at %d: %s", off, scrub(dav.Redact(err)))
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(b, local[off:off+65536]) {
			t.Fatalf("GET at %d: HTTP %d, %d bytes, same as the local file: %v", off, resp.StatusCode, len(b), bytes.Equal(b, local[off:min(off+65536, int64(len(local)))]))
		}
	}
	t.Log("ranges through Arrmada's WebDAV match the local file byte for byte")

	// 4. Clean up: the link goes the way a delete takes it; the item this test added is
	// removed by the cleanup queue.
	if gone, err := debridpath.RemoveLink(lib); !gone || err != nil {
		t.Fatalf("remove link: %v %v", gone, err)
	}
	svc.WaitCleanup()
	after, err := client.List(ctx)
	if err != nil {
		t.Fatalf("mylist after: %s", scrub(err.Error()))
	}
	keep, still := false, false
	for _, it := range after {
		still = still || it.ID == itemID
		keep = keep || it.ID == liveKeepItem
	}
	switch {
	case hadSintel && !still:
		t.Errorf("Sintel was in the account before the test and was removed (%s)", itemID)
	case !hadSintel && still:
		t.Errorf("item %s is still in the account after its link was deleted", itemID)
	}
	if !keep {
		t.Errorf("Big Buck Bunny (%s) isn't in the account any more", liveKeepItem)
	}
}

// liveDownload fetches a TorBox link into p.
func liveDownload(ctx context.Context, link debrid.SecretURL, p string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.Reveal(), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// liveMount stands in for rclone's mount of Arrmada's WebDAV: every file the WebDAV lists
// is fetched through it into root/<torrent id>/<path>.
func liveMount(ctx context.Context, t *testing.T, svc *debrid.Service, base string, mi debrid.Mount, root string) {
	done := map[string]bool{}
	for ctx.Err() == nil {
		files, _ := svc.DAVFiles(ctx)
		for _, f := range files {
			if done[f.Path] {
				continue
			}
			dst := filepath.Join(root, filepath.FromSlash(f.Path))
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+debrid.DAVPath+(&url.URL{Path: f.Path}).EscapedPath(), nil)
			req.SetBasicAuth(mi.User, mi.Password)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				continue
			}
			tmp := dst + ".part"
			_ = os.MkdirAll(filepath.Dir(dst), 0o755)
			out, err := os.Create(tmp)
			if err == nil {
				_, err = io.Copy(out, resp.Body)
				out.Close()
			}
			resp.Body.Close()
			if err == nil && resp.StatusCode == http.StatusOK && os.Rename(tmp, dst) == nil {
				done[f.Path] = true
				t.Logf("mount: %s ready through Arrmada's WebDAV", f.Path)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}
