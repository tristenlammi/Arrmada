package dav

// Live, opt-in: Phase 2's serving against the real TorBox account. It never runs in CI.
//
// It uses the Big Buck Bunny item already in the account (torrent 159523006) and ADDS AND
// DELETES NOTHING there: the provider it hands the service refuses Add and Delete. It
// links that file at a temp library path through Arrmada's WebDAV served locally, reads
// the first bytes and a ranged seek over HTTP, and, when ffprobe is installed, probes the
// file through the WebDAV URL. With ARRMADA_RCLONE_MOUNT=1 (rclone, /dev/fuse, SYS_ADMIN)
// it also mounts the WebDAV where the link points and reads and probes the library link
// itself; with DEBRID_WEBDAV_URL, DEBRID_USER and DEBRID_PASS too, it mounts TorBox's own
// WebDAV and checks the repoint sweep moves the link onto it.
//
//	ARRMADA_TORBOX_LIVE=1 TORBOX_API_KEY=… go test -count=1 -run Live -v ./internal/debrid/dav
//
// The key and TorBox's links are never printed: errors are redacted and the log is
// checked for them at the end.

import (
	"bytes"
	"context"
	"errors"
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
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/debrid/torbox"
	"github.com/tristenlammi/arrmada/internal/store"
)

const (
	liveItem = "159523006"
	liveFile = "Big Buck Bunny/Big Buck Bunny.mp4"
	liveSize = 276134947
)

// memStore is settings and keys in memory.
type memStore struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *memStore) Get(_ context.Context, k, def string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.m[k]; v != "" {
		return v
	}
	return def
}
func (s *memStore) Set(_ context.Context, k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
	return nil
}

type memKeyStore struct{ *memStore }

func (k memKeyStore) Value(ctx context.Context, id string) string { return k.Get(ctx, "key:"+id, "") }
func (k memKeyStore) Set(ctx context.Context, id, v string) error {
	return k.memStore.Set(ctx, "key:"+id, v)
}
func (k memKeyStore) Clear(ctx context.Context, id string) error {
	return k.memStore.Set(ctx, "key:"+id, "")
}

// readOnly is the real client with Add and Delete refused: the live test changes nothing
// in the account.
type readOnly struct{ *torbox.Client }

var errReadOnly = errors.New("the live test never adds to or deletes from the TorBox account")

func (readOnly) Add(context.Context, string) (debrid.Added, error) {
	return debrid.Added{}, errReadOnly
}
func (readOnly) Delete(context.Context, string) error { return errReadOnly }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestLiveServeBigBuckBunny(t *testing.T) {
	if os.Getenv("ARRMADA_TORBOX_LIVE") != "1" {
		t.Skip("live TorBox test: set ARRMADA_TORBOX_LIVE=1 and TORBOX_API_KEY")
	}
	key := strings.TrimSpace(os.Getenv("TORBOX_API_KEY"))
	if key == "" {
		t.Skip("TORBOX_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() {
		if out := logs.String(); strings.Contains(out, key) || strings.Contains(strings.ToLower(out), "token=") {
			t.Error("the TorBox key or a link reached the log")
		}
	})
	scrub := func(err error) string { return strings.ReplaceAll(Redact(err), key, "REDACTED") }

	// The item as the account lists it: read only.
	client := torbox.NewWithKey(key)
	items, err := client.List(ctx)
	if err != nil {
		t.Fatalf("mylist: %s", scrub(err))
	}
	var item debrid.Item
	for _, it := range items {
		if it.ID == liveItem {
			item = it
		}
	}
	if item.ID == "" {
		t.Fatalf("torrent %s (Big Buck Bunny) isn't in the account (%d items)", liveItem, len(items))
	}
	var file debrid.File
	for _, f := range item.Files {
		if f.Name == liveFile {
			file = f
		}
	}
	if file.ID == "" || file.Size != liveSize {
		t.Fatalf("%q in item %s: %+v", liveFile, liveItem, file)
	}
	t.Logf("item %s %q: file id %s, %d bytes", item.ID, item.Name, file.ID, file.Size)

	// A service on a temp database, switched On, with temp mount folders.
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
	mem := &memStore{m: map[string]string{debrid.KeyMountArrmada: roots.Arrmada, debrid.KeyMountTorBox: roots.TorBox}}
	svc := &debrid.Service{DB: st.DB(), Settings: mem, Keys: memKeyStore{mem}, Provider: readOnly{client},
		ForKey: func(k string) debrid.Provider { return readOnly{client.WithKey(k)} }, Log: log}
	defer func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil) }()
	if res, err := svc.SetKey(ctx, key); err != nil || !res.OK {
		t.Fatalf("connection check: %+v %s", res, scrub(err))
	}
	if _, err := svc.SetState(ctx, debrid.StateOn); err != nil {
		t.Fatalf("on: %s", scrub(err))
	}
	if _, err := st.DB().Exec(`INSERT INTO movies (id, tmdb_id, title, year) VALUES (1, 10378, 'Big Buck Bunny', 2008)`); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(base, "media", "movies", "Big Buck Bunny (2008)", "Big Buck Bunny (2008).mp4")
	res, err := svc.LinkFile(ctx, debrid.LinkRequest{Kind: debrid.RowMovie, ID: 1, LibraryPath: lib, Item: item, File: file})
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := st.DB().Exec(`UPDATE movies SET has_file = 1, movie_file_path = ? WHERE id = 1`, lib); err != nil {
		t.Fatal(err)
	}
	t.Logf("linked %s -> %s", lib, res.Target)

	// Arrmada's WebDAV, served locally.
	h := &Handler{Source: svc, Prefix: debrid.DAVPath, Log: log}
	srv := httptest.NewServer(h)
	defer srv.Close()
	m, err := svc.MountInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fileURL := srv.URL + debrid.DAVPath + liveItem + "/" + (&url.URL{Path: liveFile}).EscapedPath()
	get := func(rng string) (*http.Response, []byte, time.Duration) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
		req.SetBasicAuth(m.User, m.Password)
		req.Header.Set("Range", rng)
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %s", rng, scrub(err))
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %s", rng, scrub(err))
		}
		return resp, b, time.Since(start)
	}
	resp, head, took := get("bytes=0-65535")
	if resp.StatusCode != http.StatusPartialContent || len(head) != 65536 || string(head[4:8]) != "ftyp" {
		t.Fatalf("first bytes: HTTP %d, %d bytes, %q", resp.StatusCode, len(head), head[4:8])
	}
	t.Logf("first 64 KiB through Arrmada's WebDAV: %s (MP4 ftyp box found)", took.Round(time.Millisecond))
	const off = 200_000_000
	resp, seek, took := get(fmt.Sprintf("bytes=%d-%d", off, off+65535))
	if want := fmt.Sprintf("bytes %d-%d/%d", off, off+65535, liveSize); resp.StatusCode != http.StatusPartialContent || len(seek) != 65536 || resp.Header.Get("Content-Range") != want {
		t.Fatalf("seek: HTTP %d, %d bytes, %q (want %q)", resp.StatusCode, len(seek), resp.Header.Get("Content-Range"), want)
	}
	t.Logf("ranged seek to %d through Arrmada's WebDAV: %s", off, took.Round(time.Millisecond))

	if _, err := exec.LookPath("ffprobe"); err == nil {
		u, _ := url.Parse(fileURL)
		u.User = url.UserPassword(m.User, m.Password)
		out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_name", "-of", "csv=p=0", u.String()).Output()
		if err != nil {
			t.Fatalf("ffprobe through the WebDAV URL: %v", err)
		}
		t.Logf("ffprobe through the WebDAV URL: %s", strings.Join(strings.Fields(string(out)), " "))
	} else {
		t.Log("no ffprobe: skipped probing")
	}

	if os.Getenv("ARRMADA_RCLONE_MOUNT") != "1" {
		t.Log("ARRMADA_RCLONE_MOUNT unset: not mounting")
		return
	}
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Fatal("ARRMADA_RCLONE_MOUNT=1 but rclone isn't installed")
	}
	mount := func(remote, dir string, env []string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "rclone", "--config", "/dev/null", "mount", remote, dir, "--read-only", "--allow-other",
			"--dir-cache-time", "30s", "--vfs-cache-mode", "full", "--vfs-cache-max-size", "2G",
			"--cache-dir", filepath.Join(base, "cache", filepath.Base(dir)),
			"--vfs-read-chunk-size", "16M", "--vfs-read-chunk-streams", "4", "--buffer-size", "64M", "--daemon")
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mount %s: %v %s", dir, err, strings.ReplaceAll(string(out), key, "REDACTED"))
		}
		t.Cleanup(func() { _ = exec.Command("fusermount3", "-u", dir).Run() })
	}
	obscure := func(p string) string {
		out, _ := exec.Command("rclone", "obscure", p).Output()
		return strings.TrimSpace(string(out))
	}
	mount("arr:", roots.Arrmada, append(os.Environ(), "RCLONE_CONFIG_ARR_TYPE=webdav", "RCLONE_CONFIG_ARR_VENDOR=other",
		"RCLONE_CONFIG_ARR_URL="+srv.URL+debrid.DAVPath, "RCLONE_CONFIG_ARR_USER="+m.User, "RCLONE_CONFIG_ARR_PASS="+obscure(m.Password)))
	var fi os.FileInfo
	for i := 0; i < 30; i++ {
		if fi, err = os.Stat(lib); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil || fi.Size() != liveSize {
		t.Fatalf("the library link through the mount: %v", err)
	}
	readLink := func(label string) {
		t.Helper()
		f, err := os.Open(lib)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		buf := make([]byte, 65536)
		start := time.Now()
		if _, err := f.ReadAt(buf, 150_000_000); err != nil {
			t.Fatalf("%s: seek through the library link: %v", label, err)
		}
		t.Logf("%s: seek through the library link: %s", label, time.Since(start).Round(time.Millisecond))
		if _, err := exec.LookPath("ffprobe"); err == nil {
			out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", lib).Output()
			if err != nil {
				t.Fatalf("%s: ffprobe the library link: %v", label, err)
			}
			t.Logf("%s: ffprobe the library link: duration %s", label, strings.TrimSpace(string(out)))
		}
	}
	readLink("Arrmada's mount")

	wurl, wuser, wpass := os.Getenv("DEBRID_WEBDAV_URL"), os.Getenv("DEBRID_USER"), os.Getenv("DEBRID_PASS")
	if wurl == "" || wuser == "" || wpass == "" {
		t.Log("DEBRID_WEBDAV_URL/USER/PASS unset: not trying TorBox's own WebDAV")
		return
	}
	mount("tb:", roots.TorBox, append(os.Environ(), "RCLONE_CONFIG_TB_TYPE=webdav", "RCLONE_CONFIG_TB_VENDOR=other",
		"RCLONE_CONFIG_TB_URL="+wurl, "RCLONE_CONFIG_TB_USER="+wuser, "RCLONE_CONFIG_TB_PASS="+obscure(wpass)))
	var rep debrid.RepointReport
	for i := 0; i < 30; i++ {
		if rep, err = svc.Repoint(ctx); err == nil && rep.Moved == 1 {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if rep.Moved != 1 {
		t.Fatalf("repoint onto TorBox's WebDAV: %+v %v", rep, err)
	}
	target, _ := os.Readlink(lib)
	t.Logf("repointed to TorBox's own mount: %s", target)
	readLink("TorBox's mount")
}
