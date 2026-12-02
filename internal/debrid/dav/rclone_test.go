package dav

// Opt-in: the WebDAV against a real rclone (and, with FUSE, a real rclone mount and
// ffprobe through it). It never runs in CI. With rclone and ffmpeg on the PATH:
//
//	ARRMADA_RCLONE_TEST=1 go test ./internal/debrid/dav -run Rclone -v
//	ARRMADA_RCLONE_TEST=1 ARRMADA_RCLONE_MOUNT=1 go test ...   (needs /dev/fuse, SYS_ADMIN)
//
// It also measures the alternative the package doc rejects: redirecting reads to the
// TorBox link instead of proxying them.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

func rcloneOrSkip(t *testing.T) {
	t.Helper()
	if os.Getenv("ARRMADA_RCLONE_TEST") != "1" {
		t.Skip("set ARRMADA_RCLONE_TEST=1 to run against a real rclone")
	}
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone isn't installed")
	}
}

// sampleVideo is a real 20 s H.264/AAC MP4 (ffmpeg's test pattern), so ffprobe has
// something to read; random bytes when ffmpeg isn't there.
func sampleVideo(t *testing.T) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "s.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=20:size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=20", "-shortest", "-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", "aac", "-movflags", "+faststart", out)
	if err := cmd.Run(); err != nil {
		t.Logf("no ffmpeg (%v): serving random bytes", err)
		b := make([]byte, 8<<20)
		for i := range b {
			b[i] = byte(i * 7)
		}
		return b
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// redirecting is the rejected design: GET answers 302 to the (cached) TorBox link.
type redirecting struct {
	*Handler
	mu   sync.Mutex
	link debrid.SecretURL
}

func (r *redirecting) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		r.Handler.ServeHTTP(w, req)
		return
	}
	r.mu.Lock()
	if r.link.Empty() {
		r.link, _ = r.Handler.Source.DAVLink(req.Context(), "159523006", "1")
	}
	l := r.link
	r.mu.Unlock()
	http.Redirect(w, req, l.Reveal(), http.StatusFound)
}

func rcloneEnv(base, pass string) []string {
	ob, _ := exec.Command("rclone", "obscure", pass).Output()
	return append(os.Environ(),
		"RCLONE_CONFIG_ARR_TYPE=webdav", "RCLONE_CONFIG_ARR_VENDOR=other",
		"RCLONE_CONFIG_ARR_URL="+base, "RCLONE_CONFIG_ARR_USER=arrmada",
		"RCLONE_CONFIG_ARR_PASS="+strings.TrimSpace(string(ob)))
}

func rclone(t *testing.T, env []string, args ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "rclone", append([]string{"--config", "/dev/null"}, args...)...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%v: %s", err, stderr.String())
	}
	return out, nil
}

func TestRcloneProxyAndRedirect(t *testing.T) {
	rcloneOrSkip(t)
	data := sampleVideo(t)
	f := newFixture(t)
	f.src.up.data = data
	f.src.files[0].Size = int64(len(data))
	f.now = time.Now()
	f.h.Now = nil
	file := "159523006/Big Buck Bunny/Big Buck Bunny.mp4"

	for _, mode := range []string{"proxy", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			var h http.Handler = f.h
			if mode == "redirect" {
				h = &redirecting{Handler: f.h}
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			env := rcloneEnv(srv.URL+"/dav/debrid/", "pw")

			out, err := rclone(t, env, "lsjson", "-R", "--files-only", "arr:")
			if err != nil {
				t.Fatalf("lsjson: %v", err)
			}
			var ls []struct {
				Path string
				Size int64
			}
			_ = json.Unmarshal(out, &ls)
			found := false
			for _, e := range ls {
				found = found || (e.Path == file && e.Size == int64(len(data)))
			}
			if len(ls) != 2 || !found {
				t.Fatalf("listing: %s", out)
			}
			start := time.Now()
			head, err := rclone(t, env, "cat", "--count", "65536", "arr:"+file)
			if err != nil || !bytes.Equal(head, data[:65536]) {
				t.Fatalf("first bytes: %v (%d bytes)", err, len(head))
			}
			off := int64(len(data)) * 3 / 4
			seek, err := rclone(t, env, "cat", "--offset", fmt.Sprint(off), "--count", "100000", "arr:"+file)
			if err != nil || !bytes.Equal(seek, data[off:off+100000]) {
				t.Fatalf("seek: %v (%d bytes)", err, len(seek))
			}
			t.Logf("%s: first bytes and a seek through rclone in %s", mode, time.Since(start).Round(time.Millisecond))

			// The link expires (TorBox answers 403 to it from now on).
			f.src.up.gen.Add(1)
			_, err = rclone(t, env, "cat", "--offset", "1000", "--count", "1000", "arr:"+file)
			t.Logf("%s: a read after the link expired: err=%v", mode, err)
			if mode == "proxy" && err != nil {
				t.Errorf("proxy: a read after expiry failed: %v", err)
			}
			if mode == "redirect" && err == nil {
				t.Log("redirect: rclone followed a stale link without failing (unexpected)")
			}
		})
	}
	f.src.up.mu.Lock()
	t.Logf("upstream saw ranges: %q", f.src.up.range_)
	f.src.up.mu.Unlock()
}

// With FUSE: a real rclone mount with the documented flags, read and probed like a media
// server would.
func TestRcloneMount(t *testing.T) {
	rcloneOrSkip(t)
	if os.Getenv("ARRMADA_RCLONE_MOUNT") != "1" {
		t.Skip("set ARRMADA_RCLONE_MOUNT=1 (needs /dev/fuse and SYS_ADMIN)")
	}
	data := sampleVideo(t)
	f := newFixture(t)
	f.src.up.data = data
	f.src.files[0].Size = int64(len(data))
	f.h.Now = nil
	env := rcloneEnv(f.srv.URL+"/dav/debrid/", "pw")
	mnt := filepath.Join(t.TempDir(), "arrmada")
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := rclone(t, env, "mount", "arr:", mnt, "--read-only", "--allow-other", "--dir-cache-time", "30s",
		"--vfs-cache-mode", "full", "--vfs-cache-max-size", "1G", "--cache-dir", cache,
		"--vfs-read-chunk-size", "16M", "--vfs-read-chunk-streams", "4", "--buffer-size", "64M", "--daemon"); err != nil {
		t.Fatalf("mount: %v", err)
	}
	defer exec.Command("fusermount3", "-u", mnt).Run() //nolint:errcheck
	p := filepath.Join(mnt, "159523006", "Big Buck Bunny", "Big Buck Bunny.mp4")
	var fi os.FileInfo
	var err error
	for i := 0; i < 30; i++ {
		if fi, err = os.Stat(p); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil || fi.Size() != int64(len(data)) {
		t.Fatalf("stat through the mount: %v", err)
	}
	// A library link to it, as LinkFile makes, read like a media server would.
	link := filepath.Join(t.TempDir(), "Big Buck Bunny (2008).mp4")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Open(link)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	buf := make([]byte, 4096)
	off := int64(len(data)) / 2
	start := time.Now()
	if _, err := fh.ReadAt(buf, off); err != nil || !bytes.Equal(buf, data[off:off+4096]) {
		t.Fatalf("seek through the mount: %v", err)
	}
	t.Logf("seek through the mount: %s", time.Since(start).Round(time.Millisecond))
	if _, err := exec.LookPath("ffprobe"); err == nil {
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_name", "-of", "json", link).Output()
		if err != nil || !strings.Contains(string(out), "h264") {
			t.Fatalf("ffprobe through the mount: %v %s", err, out)
		}
		t.Logf("ffprobe through the mount: %s", strings.Join(strings.Fields(string(out)), " "))
	}
}
