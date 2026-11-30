package automation

// Live, opt-in: Phase 5's keeper against the real TorBox account. It never runs in CI.
//
// On a temp database and a temp library (never real media), it adds Sintel (or, when
// Sintel is already in the account, Tears of Steel: both Blender's public films) through
// the request path's Acquire, links it at a film's library path, then deletes the item
// straight through the provider, as TorBox's 30-day purge would. The keeper must add it
// back by its hash, under a new torrent id that's Arrmada's, point the link at the new id
// in Arrmada's mount, and serve a ranged read through Arrmada's WebDAV. It also logs what
// controltorrent answers for an id that's no longer in the account (an open question).
// Then the link is deleted and the cleanup checked to have removed the item. An item that
// was in the account before the test is never used or touched, and Big Buck Bunny
// (159523006) never: the provider refuses to delete it.
//
//	ARRMADA_TORBOX_LIVE=1 TORBOX_API_KEY=… go test -count=1 -run LiveKeeper -v ./internal/automation
//
// The key and TorBox's links are never printed: errors are scrubbed and the log is checked
// for them at the end.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/dav"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/debrid/torbox"
	"github.com/tristenlammi/arrmada/internal/store"
)

// Tears of Steel, the WebTorrent demo torrent (a second Blender film, for when Sintel is
// the owner's).
const liveTearsHash = "209c8226b299b308beaf2b9cd3fb49212dbd13ec"

func TestLiveKeeperRestoresAPurgedItem(t *testing.T) {
	if os.Getenv("ARRMADA_TORBOX_LIVE") != "1" {
		t.Skip("live TorBox test: set ARRMADA_TORBOX_LIVE=1 and TORBOX_API_KEY")
	}
	key := strings.TrimSpace(os.Getenv("TORBOX_API_KEY"))
	if key == "" {
		t.Skip("TORBOX_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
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
	inAccount := map[string]bool{}
	for _, it := range before {
		inAccount[strings.ToLower(it.Hash)] = true
	}
	hash, title := "", ""
	switch {
	case !inAccount[liveSintelHash]:
		hash, title = liveSintelHash, "Sintel"
	case !inAccount[liveTearsHash]:
		hash, title = liveTearsHash, "Tears of Steel"
	default:
		t.Skip("Sintel and Tears of Steel are both in the account already (the owner's): the test only purges an item it added")
	}
	t.Logf("using %s (%s)", title, hash)
	// Whatever happens, every item of that hash is removed again: none was there before the
	// test (never Big Buck Bunny).
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		items, err := client.List(cctx)
		if err != nil {
			t.Logf("cleanup list: %s", scrub(err.Error()))
			return
		}
		for _, it := range items {
			if strings.ToLower(it.Hash) == hash && it.ID != liveKeepItem {
				if err := client.Delete(cctx, it.ID); err != nil {
					t.Errorf("cleanup: couldn't delete %s: %s", it.ID, scrub(err.Error()))
				} else {
					t.Logf("cleanup: deleted %s", it.ID)
				}
			}
		}
	})

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := t.TempDir()
	roots := debridpath.Roots{Arrmada: filepath.Join(base, "mnt", "arrmada"), TorBox: filepath.Join(base, "mnt", "torbox")}
	for _, d := range []string{roots.Arrmada, roots.TorBox} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	set := &tbSettings{m: map[string]string{debrid.KeyMountArrmada: roots.Arrmada, debrid.KeyMountTorBox: roots.TorBox}}
	svc := &debrid.Service{DB: st.DB(), Settings: set, Keys: tbKeys{set}, Provider: liveGuard{client},
		ForKey: func(k string) debrid.Provider { return liveGuard{client.WithKey(k)} }, Log: log}
	defer func() {
		svc.WaitKeeper()
		svc.WaitCleanup()
		debridpath.Clear()
		debridpath.SetUnlinkHook(nil)
		debridpath.SetMissingHook(nil)
	}()
	if res, err := svc.SetKey(ctx, key); err != nil || !res.OK {
		t.Fatalf("connection check: %+v %v", res, err)
	}
	if _, err := svc.SetState(ctx, debrid.StateOn); err != nil {
		t.Fatalf("on: %v", err)
	}

	// Added by Arrmada (the request path's Acquire), linked at a film's library path.
	acq, err := svc.Acquire(ctx, hash)
	if err != nil {
		t.Fatalf("acquire: %s", scrub(err.Error()))
	}
	if !acq.Added {
		t.Fatalf("%s was in the account already; the test only purges an item it added", acq.Item.ID)
	}
	var video debrid.File
	for _, f := range acq.Item.Files {
		if f.Size > video.Size {
			video = f
		}
	}
	if _, err := st.DB().Exec(`INSERT INTO movies (id, tmdb_id, title, monitored) VALUES (1, 45745, ?, 1)`, title); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(base, "media", "movies", title, title+filepath.Ext(video.Name))
	link, err := svc.LinkFile(ctx, debrid.LinkRequest{Kind: debrid.RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: video})
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE movies SET has_file = 1, movie_file_path = ? WHERE id = 1`, lib); err != nil {
		t.Fatal(err)
	}
	old := acq.Item.ID
	t.Logf("added %s as torrent %s, file %q (%d bytes), linked -> %s", title, old, video.Name, video.Size, link.Target)

	// TorBox "purges" it: deleted straight through the provider.
	if err := client.Delete(ctx, old); err != nil {
		t.Fatalf("delete (the simulated purge): %s", scrub(err.Error()))
	}
	gone := false
	for i := 0; i < 20 && !gone; i++ {
		items, err := client.List(ctx)
		if err != nil {
			t.Fatalf("mylist: %s", scrub(err.Error()))
		}
		gone = true
		for _, it := range items {
			if it.ID == old {
				gone = false
			}
		}
		if !gone {
			time.Sleep(time.Second)
		}
	}
	if !gone {
		t.Fatalf("torrent %s is still listed after its delete", old)
	}
	// What controltorrent answers for an id that's no longer in the account.
	if err := client.Delete(ctx, old); err != nil {
		t.Logf("controltorrent delete of a gone id: %s (the client treats it as an error)", scrub(err.Error()))
	} else {
		t.Logf("controltorrent delete of a gone id: success (TorBox's ITEM_NOT_FOUND/NOT_OWNER, or no error)")
	}

	// The keeper adds it back.
	t0 := time.Now()
	rep, err := svc.Keep(ctx)
	if err != nil {
		t.Fatalf("keep: %v", err)
	}
	t.Logf("keeper: %+v in %s", rep, time.Since(t0).Round(time.Millisecond))
	if rep.Readded != 1 {
		t.Fatalf("the keeper didn't add %s back: %+v; log:\n%s", title, rep, scrub(logs.String()))
	}
	var remote string
	var owned int
	if err := st.DB().QueryRow(`SELECT i.remote_id, i.owned FROM movies m JOIN debrid_files f ON f.id = m.debrid_file_id
		JOIN debrid_items i ON i.id = f.item_id WHERE m.id = 1`).Scan(&remote, &owned); err != nil {
		t.Fatal(err)
	}
	if remote == old || remote == "" || owned != 1 {
		t.Fatalf("after the re-add: torrent %q owned=%d (old %s)", remote, owned, old)
	}
	target, _ := os.Readlink(lib)
	want := filepath.Join(roots.Arrmada, remote, filepath.FromSlash(video.Name))
	if target != want {
		t.Fatalf("link -> %s, want %s", target, want)
	}
	t.Logf("re-added as torrent %s; link -> %s", remote, target)

	// A ranged read of the re-added item through Arrmada's WebDAV.
	h := &dav.Handler{Source: svc, Prefix: debrid.DAVPath, Log: log}
	srv := httptest.NewServer(h)
	defer srv.Close()
	mi, err := svc.MountInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+debrid.DAVPath+remote+"/"+(&url.URL{Path: video.Name}).EscapedPath(), nil)
	req.SetBasicAuth(mi.User, mi.Password)
	req.Header.Set("Range", "bytes=0-65535")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("read: %s", scrub(dav.Redact(err)))
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || len(b) != 65536 {
		t.Fatalf("read the re-added item: HTTP %d, %d bytes", resp.StatusCode, len(b))
	}

	// A second run adds nothing.
	if rep, err := svc.Keep(ctx); err != nil || rep.Readded != 0 || rep.Missing != 0 {
		t.Fatalf("second keeper run: %+v %v", rep, err)
	}

	// Tidy: the link deleted the way a delete does; the cleanup removes Arrmada's item.
	if ok, err := debridpath.RemoveLink(lib); !ok || err != nil {
		t.Fatalf("remove link: %v %v", ok, err)
	}
	svc.WaitCleanup()
	after, err := client.List(ctx)
	if err != nil {
		t.Fatalf("mylist after: %s", scrub(err.Error()))
	}
	keep := false
	for _, it := range after {
		if it.ID == remote {
			t.Errorf("torrent %s is still in the account after its link was deleted", remote)
		}
		keep = keep || it.ID == liveKeepItem
	}
	if !keep {
		t.Errorf("Big Buck Bunny (%s) isn't in the account any more", liveKeepItem)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Error("ran out of time")
	}
}
