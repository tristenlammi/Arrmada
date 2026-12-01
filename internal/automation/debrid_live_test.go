package automation

// Live, opt-in: Phase 3's cached branch against the real TorBox account. It never runs in
// CI.
//
// On a temp database and a temp library (never real media), it offers Sintel (Blender's
// public film, the WebTorrent demo torrent) to the cached branch exactly as a missing-film
// grab does: the hash read from its magnet, the cache check, the add, the wait for the
// files, the link at the film's library path, the import record. It then reads the film's
// first bytes and a ranged seek through Arrmada's own WebDAV, deletes the link the way a
// delete does, and checks the cleanup queue removed the item from the account. If Sintel
// was already in the account, Arrmada didn't add it and the test checks it stays there.
// Big Buck Bunny (torrent 159523006) is never touched: the provider refuses to delete it.
//
// With DEBRID_WEBDAV_URL, DEBRID_USER and DEBRID_PASS set and ARRMADA_TORBOX_WEBDAV_WAIT
// (minutes, e.g. 20), it also waits for TorBox's own WebDAV to list the item and logs its
// files next to mylist's files[].name, to confirm how a multi-file torrent maps (the
// repoint sweep relies on it). TorBox's listing lags ~15 minutes.
//
//	ARRMADA_TORBOX_LIVE=1 TORBOX_API_KEY=… go test -count=1 -run LiveRequest -v ./internal/automation
//
// The key and TorBox's links are never printed: errors are scrubbed and the log is checked
// for them at the end.

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/dav"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/debrid/torbox"
	"github.com/tristenlammi/arrmada/internal/eventbus"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/store"
)

const (
	liveSintelHash   = "08ada5a7a6183aae1e09d831df6748d566095a10"
	liveSintelMagnet = "magnet:?xt=urn:btih:" + liveSintelHash + "&dn=Sintel"
	liveKeepItem     = "159523006" // Big Buck Bunny: the owner keeps it
)

// liveGuard is the real client, refusing to delete the item the owner keeps.
type liveGuard struct{ *torbox.Client }

func (g liveGuard) Delete(ctx context.Context, id string) error {
	if id == liveKeepItem {
		return errors.New("the live test never deletes Big Buck Bunny")
	}
	return g.Client.Delete(ctx, id)
}

type liveLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *liveLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *liveLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestLiveRequestFromTorBox(t *testing.T) {
	if os.Getenv("ARRMADA_TORBOX_LIVE") != "1" {
		t.Skip("live TorBox test: set ARRMADA_TORBOX_LIVE=1 and TORBOX_API_KEY")
	}
	key := strings.TrimSpace(os.Getenv("TORBOX_API_KEY"))
	if key == "" {
		t.Skip("TORBOX_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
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
			t.Logf("Sintel is already in the account as %s; it will be used and left there (Arrmada didn't add it)", it.ID)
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

	// A temp database and library, debrid switched On.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := t.TempDir()
	moviesDir := filepath.Join(base, "media", "movies")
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
	acct, _ := client.Account(ctx)
	t.Logf("account: %s, max download %d GB, cooldown %q", acct.PlanName, acct.MaxDownloadBytes>>30, acct.CooldownUntil)

	q := quality.NewService(st.DB())
	createDefault(t, q, quality.StoredProfile{MediaType: quality.MediaMovie, Name: "Any"})
	c := &Coordinator{db: st.DB(), log: log, bus: eventbus.New(log), quality: q,
		movies: movies.NewService(st.DB(), nil, nil, moviesDir, "", nil, log)}
	c.SetDebrid(svc)
	m, err := movies.NewRepo(st.DB()).Create(ctx, movies.Movie{TMDBID: 45745, Title: "Sintel", Year: 2010, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	vs, err := c.movies.VersionRows(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	profile := c.effectiveProfile(ctx, vs[0].QualityProfile, quality.MediaMovie)

	// The cached branch, as a missing-film grab takes it.
	start := time.Now()
	took, ok := c.debridMovieFrom(ctx, m, vs[0], profile, debrid.PolicyPrefer,
		[]indexer.Release{{Title: "Sintel.2010.1080p.WEB-DL", Indexer: "live", DownloadURL: liveSintelMagnet}}, nil)
	if !ok {
		t.Fatalf("the cached branch didn't take Sintel; log:\n%s", scrub(logs.String()))
	}
	t.Logf("served %q from TorBox in %s", took.Title, time.Since(start).Round(time.Millisecond))
	var lib, source string
	var fileID int64
	if err := st.DB().QueryRow(`SELECT movie_file_path, source, debrid_file_id FROM movies WHERE id = ?`, m.ID).Scan(&lib, &source, &fileID); err != nil {
		t.Fatal(err)
	}
	target, _ := os.Readlink(lib)
	t.Logf("library link %s -> %s (source %s)", lib, target, source)
	if source != "debrid" || !debridpath.IsLink(lib) {
		t.Fatalf("not recorded as served from TorBox: %s", source)
	}
	var itemID, itemName, filePath string
	var size int64
	if err := st.DB().QueryRow(`SELECT i.remote_id, i.name, f.path, f.size FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id WHERE f.id = ?`, fileID).
		Scan(&itemID, &itemName, &filePath, &size); err != nil {
		t.Fatal(err)
	}
	t.Logf("item %s %q, file %q, %d bytes", itemID, itemName, filePath, size)
	if live, err := client.Item(ctx, itemID); err == nil {
		for _, f := range live.Files {
			t.Logf("  mylist files[].name %q (%d bytes)", f.Name, f.Size)
		}
	}

	// Bytes through Arrmada's WebDAV.
	h := &dav.Handler{Source: svc, Prefix: debrid.DAVPath, Log: log}
	srv := httptest.NewServer(h)
	defer srv.Close()
	mi, err := svc.MountInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fileURL := srv.URL + debrid.DAVPath + itemID + "/" + (&url.URL{Path: filePath}).EscapedPath()
	for _, rng := range []string{"bytes=0-65535", fmt.Sprintf("bytes=%d-%d", size/2, size/2+65535)} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
		req.SetBasicAuth(mi.User, mi.Password)
		req.Header.Set("Range", rng)
		t0 := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %s", rng, scrub(dav.Redact(err)))
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent || len(b) != 65536 {
			t.Fatalf("GET %s: HTTP %d, %d bytes", rng, resp.StatusCode, len(b))
		}
		t.Logf("%s through Arrmada's WebDAV: %s", rng, time.Since(t0).Round(time.Millisecond))
		if strings.HasPrefix(rng, "bytes=0-") && string(b[4:8]) != "ftyp" {
			t.Errorf("the first bytes aren't an MP4 (%q)", b[4:8])
		}
	}

	if wait := os.Getenv("ARRMADA_TORBOX_WEBDAV_WAIT"); wait != "" {
		liveWebDAVMapping(ctx, t, itemName, filePath, wait, scrub)
	}

	// Deleted the way a delete does: only the link goes. An item this test added is then
	// removed from the account by the cleanup queue; one that was there before (Arrmada
	// didn't add it) is forgotten and left in the account.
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
		if it.ID == itemID {
			still = true
		}
		if it.ID == liveKeepItem {
			keep = true
		}
	}
	switch {
	case hadSintel && !still:
		t.Errorf("Sintel was in the account before the test and was removed (%s)", itemID)
	case hadSintel:
		t.Logf("Sintel was in the account before: its rows were forgotten and it was left there")
	case still:
		t.Errorf("item %s is still in the account after its link was deleted", itemID)
	default:
		t.Logf("item %s removed from the account by the cleanup queue", itemID)
	}
	if !keep {
		t.Errorf("Big Buck Bunny (%s) isn't in the account any more", liveKeepItem)
	}
}

// liveWebDAVMapping waits (up to wait minutes) for TorBox's own WebDAV to list the item and
// logs its files beside mylist's files[].name.
func liveWebDAVMapping(ctx context.Context, t *testing.T, itemName, filePath, wait string, scrub func(string) string) {
	wurl, user, pass := strings.TrimRight(os.Getenv("DEBRID_WEBDAV_URL"), "/"), os.Getenv("DEBRID_USER"), os.Getenv("DEBRID_PASS")
	if wurl == "" || user == "" || pass == "" {
		t.Log("DEBRID_WEBDAV_URL/USER/PASS unset: not checking TorBox's WebDAV")
		return
	}
	mins, _ := strconv.Atoi(wait)
	deadline := time.Now().Add(time.Duration(mins) * time.Minute)
	propfind := func(p string) ([]string, int) {
		req, _ := http.NewRequestWithContext(ctx, "PROPFIND", wurl+(&url.URL{Path: p}).EscapedPath(), nil)
		req.SetBasicAuth(user, pass)
		req.Header.Set("Depth", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Logf("PROPFIND: %s", scrub(dav.Redact(err)))
			return nil, 0
		}
		defer resp.Body.Close()
		var ms struct {
			Responses []struct {
				Href string `xml:"href"`
			} `xml:"response"`
		}
		_ = xml.NewDecoder(resp.Body).Decode(&ms)
		var out []string
		for _, r := range ms.Responses {
			if u, err := url.PathUnescape(r.Href); err == nil {
				out = append(out, u)
			}
		}
		return out, resp.StatusCode
	}
	for {
		names, code := propfind("/" + itemName + "/")
		if code == http.StatusMultiStatus && len(names) > 1 {
			t.Logf("TorBox's WebDAV lists /%s/ (mylist files[].name of the linked file: %q):", itemName, filePath)
			for _, n := range names {
				t.Logf("  %s", n)
			}
			want := "/" + strings.TrimPrefix(filePath, "/")
			found := false
			for _, n := range names {
				if strings.HasSuffix(strings.TrimRight(n, "/"), want) || path.Base(n) == path.Base(filePath) && strings.Contains(n, itemName) {
					found = true
				}
			}
			t.Logf("files[].name %q at the WebDAV root: %v", filePath, found)
			return
		}
		if time.Now().After(deadline) {
			t.Logf("TorBox's WebDAV didn't list %q within %s minutes (HTTP %d)", itemName, wait, code)
			return
		}
		time.Sleep(time.Minute)
	}
}
