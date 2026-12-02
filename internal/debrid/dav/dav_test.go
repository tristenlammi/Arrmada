package dav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

const secretToken = "tb-SECRET-token-0123456789"

// upstream is a fake TorBox CDN: it serves one file's bytes with Range support, only for
// the current link generation (older links answer 403, as an expired requestdl link does).
type upstream struct {
	srv    *httptest.Server
	data   []byte
	gen    atomic.Int32
	gets   atomic.Int32
	mu     sync.Mutex
	range_ []string
}

func newUpstream(t *testing.T, size int) *upstream {
	t.Helper()
	u := &upstream{data: make([]byte, size)}
	rand.New(rand.NewSource(1)).Read(u.data)
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.gets.Add(1)
		u.mu.Lock()
		u.range_ = append(u.range_, r.Header.Get("Range"))
		u.mu.Unlock()
		if r.URL.Query().Get("token") != secretToken || r.URL.Query().Get("gen") != fmt.Sprint(u.gen.Load()) {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "f.mp4", time.Unix(0, 0), bytes.NewReader(u.data))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// source is a fake debrid.Service.
type source struct {
	up     *upstream
	active atomic.Bool
	links  atomic.Int32
	files  []debrid.DAVFile
}

func (s *source) Active(context.Context) bool { return s.active.Load() }
func (s *source) DAVLogin(context.Context) (string, string) {
	if !s.active.Load() {
		return "arrmada", ""
	}
	return "arrmada", "pw"
}
func (s *source) DAVFiles(context.Context) ([]debrid.DAVFile, error) { return s.files, nil }
func (s *source) DAVLink(_ context.Context, item, file string) (debrid.SecretURL, error) {
	s.links.Add(1)
	return debrid.NewSecretURL(fmt.Sprintf("%s/dl/%s/%s?token=%s&gen=%d", s.up.srv.URL, item, file, secretToken, s.up.gen.Load())), nil
}

type fixture struct {
	src  *source
	h    *Handler
	srv  *httptest.Server
	logs *bytes.Buffer
	now  time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	up := newUpstream(t, 3<<20)
	src := &source{up: up, files: []debrid.DAVFile{
		{Key: 1, Path: "159523006/Big Buck Bunny/Big Buck Bunny.mp4", Size: int64(len(up.data)), ModTime: time.Unix(1_800_000_000, 0), ItemID: "159523006", FileID: "1"},
		{Key: 2, Path: "500/Show.S01E01.mkv", Size: int64(len(up.data)), ModTime: time.Unix(1_800_000_000, 0), ItemID: "500", FileID: "0"},
	}}
	src.active.Store(true)
	f := &fixture{src: src, logs: &bytes.Buffer{}, now: time.Unix(1_800_000_000, 0)}
	var logMu sync.Mutex
	f.h = &Handler{Source: src, Prefix: "/dav/debrid/", Log: slog.New(slog.NewTextHandler(lockedWriter{&logMu, f.logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now: func() time.Time { return f.now }}
	f.srv = httptest.NewServer(f.h)
	t.Cleanup(func() {
		f.srv.Close()
		if strings.Contains(f.logs.String(), secretToken) || strings.Contains(f.logs.String(), up.srv.URL) {
			t.Errorf("a TorBox link reached the log:\n%s", f.logs.String())
		}
	})
	return f
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (f *fixture) req(t *testing.T, method, path string, hdr map[string]string, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("arrmada", "pw")
	for k, v := range hdr {
		if k == "Authorization" && v == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type msResp struct {
	Responses []struct {
		Href string `xml:"href"`
		Prop struct {
			Length     string    `xml:"getcontentlength"`
			Collection *struct{} `xml:"resourcetype>collection"`
		} `xml:"propstat>prop"`
		Status string `xml:"propstat>status"`
	} `xml:"response"`
}

func propfind(t *testing.T, f *fixture, path, depth string) msResp {
	t.Helper()
	resp := f.req(t, "PROPFIND", path, map[string]string{"Depth": depth, "Content-Type": "application/xml"},
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:allprop/></d:propfind>`)
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND %s: %d", path, resp.StatusCode)
	}
	var ms msResp
	if err := xml.NewDecoder(resp.Body).Decode(&ms); err != nil {
		t.Fatal(err)
	}
	return ms
}

func TestListing(t *testing.T) {
	f := newFixture(t)
	root := propfind(t, f, "/dav/debrid/", "1")
	if len(root.Responses) != 3 || root.Responses[0].Href != "/dav/debrid/" || root.Responses[0].Prop.Collection == nil {
		t.Fatalf("root: %+v", root)
	}
	if root.Responses[1].Href != "/dav/debrid/159523006/" || root.Responses[2].Href != "/dav/debrid/500/" {
		t.Fatalf("root children: %+v", root.Responses)
	}
	item := propfind(t, f, "/dav/debrid/159523006/", "1")
	if len(item.Responses) != 2 || item.Responses[1].Href != "/dav/debrid/159523006/Big%20Buck%20Bunny/" {
		t.Fatalf("item: %+v", item)
	}
	file := propfind(t, f, "/dav/debrid/159523006/Big%20Buck%20Bunny/Big%20Buck%20Bunny.mp4", "0")
	if len(file.Responses) != 1 || file.Responses[0].Prop.Length != fmt.Sprint(3<<20) || file.Responses[0].Prop.Collection != nil ||
		!strings.Contains(file.Responses[0].Status, "200") {
		t.Fatalf("file: %+v", file)
	}
	if resp := f.req(t, "PROPFIND", "/dav/debrid/nope", map[string]string{"Depth": "0"}, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown path: %d", resp.StatusCode)
	}
	if resp := f.req(t, "PROPFIND", "/dav/debrid/../etc", map[string]string{"Depth": "0"}, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("dot-dot path: %d", resp.StatusCode)
	}
	// Nothing in the listing reached TorBox.
	if f.src.links.Load() != 0 || f.src.up.gets.Load() != 0 {
		t.Error("listing called TorBox")
	}
}

const bbb = "/dav/debrid/159523006/Big%20Buck%20Bunny/Big%20Buck%20Bunny.mp4"

func TestReadsAndRanges(t *testing.T) {
	f := newFixture(t)
	data := f.src.up.data

	// HEAD answers from the record, without TorBox.
	head := f.req(t, http.MethodHead, bbb, nil, "")
	if head.StatusCode != 200 || head.ContentLength != int64(len(data)) || head.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD: %d %d %q", head.StatusCode, head.ContentLength, head.Header.Get("Accept-Ranges"))
	}
	if f.src.links.Load() != 0 {
		t.Error("HEAD fetched a link")
	}

	// The first bytes.
	resp := f.req(t, http.MethodGet, bbb, map[string]string{"Range": "bytes=0-65535"}, "")
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, data[:65536]) || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-65535/%d", len(data)) {
		t.Fatalf("first bytes: %d %q, %d bytes", resp.StatusCode, resp.Header.Get("Content-Range"), len(got))
	}
	// A seek far into the file.
	off := len(data) - 100_000
	resp = f.req(t, http.MethodGet, bbb, map[string]string{"Range": fmt.Sprintf("bytes=%d-", off)}, "")
	got, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, data[off:]) {
		t.Fatalf("seek: %d, %d bytes", resp.StatusCode, len(got))
	}
	// The whole file.
	resp = f.req(t, http.MethodGet, bbb, nil, "")
	got, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !bytes.Equal(got, data) {
		t.Fatalf("whole: %d, %d bytes", resp.StatusCode, len(got))
	}
	// One link for all of that: it's cached.
	if n := f.src.links.Load(); n != 1 {
		t.Errorf("%d links fetched for three reads, want 1", n)
	}

	// The link expires (TorBox answers 403): a new one is fetched and the read still works.
	f.src.up.gen.Add(1)
	resp = f.req(t, http.MethodGet, bbb, map[string]string{"Range": "bytes=100-199"}, "")
	got, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, data[100:200]) {
		t.Fatalf("after expiry: %d, %d bytes", resp.StatusCode, len(got))
	}
	if n := f.src.links.Load(); n != 2 {
		t.Errorf("%d links after an expiry, want 2", n)
	}
	// An hour on, the link is fetched again before use.
	f.now = f.now.Add(LinkTTL + time.Minute)
	resp = f.req(t, http.MethodGet, bbb, map[string]string{"Range": "bytes=0-9"}, "")
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || f.src.links.Load() != 3 {
		t.Errorf("after an hour: %d, %d links", resp.StatusCode, f.src.links.Load())
	}
	// Answers never carry the link.
	for _, h := range []string{"Location", "Content-Location"} {
		if resp.Header.Get(h) != "" {
			t.Errorf("answer carries %s", h)
		}
	}
}

// Parallel ranged reads (rclone's --vfs-read-chunk-streams 4) share one link.
func TestParallelChunks(t *testing.T) {
	f := newFixture(t)
	data := f.src.up.data
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := i * 300_000
			req, _ := http.NewRequest(http.MethodGet, f.srv.URL+bbb, nil)
			req.SetBasicAuth("arrmada", "pw")
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+299_999))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			got, _ := io.ReadAll(resp.Body)
			if !bytes.Equal(got, data[start:start+300_000]) {
				errs <- fmt.Errorf("chunk %d differs", i)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := f.src.links.Load(); n != 1 {
		t.Errorf("%d links for parallel chunks, want 1", n)
	}
}

func TestAuthAndOff(t *testing.T) {
	f := newFixture(t)
	if resp := f.req(t, "PROPFIND", "/dav/debrid/", map[string]string{"Authorization": ""}, ""); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
		t.Errorf("no login: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+bbb, nil)
	req.SetBasicAuth("arrmada", "wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong password: %d", resp.StatusCode)
	}
	for _, m := range []string{http.MethodPut, http.MethodDelete, "MKCOL", "MOVE", "PROPPATCH"} {
		if resp := f.req(t, m, bbb, nil, ""); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d, want 405", m, resp.StatusCode)
		}
	}
	if resp := f.req(t, http.MethodOptions, "/dav/debrid/", nil, ""); resp.Header.Get("DAV") == "" {
		t.Error("OPTIONS doesn't say DAV")
	}
	f.src.active.Store(false)
	for _, m := range []string{"PROPFIND", http.MethodGet, http.MethodHead} {
		if resp := f.req(t, m, bbb, nil, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("Off %s: %d, want 404", m, resp.StatusCode)
		}
	}
	if f.src.links.Load() != 0 || f.src.up.gets.Load() != 0 {
		t.Error("TorBox was called")
	}
}

// When TorBox fails, the answer and the log say so without the link.
func TestFailuresDontLeakTheLink(t *testing.T) {
	f := newFixture(t)
	f.src.up.srv.Close() // TorBox unreachable
	resp := f.req(t, http.MethodGet, bbb, map[string]string{"Range": "bytes=0-9"}, "")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(body), secretToken) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if !strings.Contains(f.logs.String(), "reading from TorBox failed") {
		t.Errorf("the failure wasn't logged:\n%s", f.logs.String())
	}
}

func TestRedact(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("wrapped: %w", errors.New(`Get "https://cdn.example/dl?token=abc&x=1": EOF`)),
		&url.Error{Op: "Get", URL: "https://cdn.example/dl?token=abc", Err: io.ErrUnexpectedEOF},
	} {
		if s := Redact(err); strings.Contains(s, "abc") || strings.Contains(s, "cdn.example") {
			t.Errorf("Redact left the link: %s", s)
		}
	}
}
