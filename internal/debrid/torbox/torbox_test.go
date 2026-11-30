package torbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

const testKey = "tb-secret-key-0123456789abcdef"

// fake is a TorBox API stand-in: it checks the bearer key and records every call.
type fake struct {
	t       *testing.T
	mu      sync.Mutex
	calls   []*http.Request
	bodies  []string
	plan    int
	cached  map[string]cachedEntry
	items   []map[string]any
	failAll int // answer every call with this status and a body that echoes the request
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, r)
	f.bodies = append(f.bodies, string(b))
	f.mu.Unlock()
	if f.failAll != 0 {
		w.WriteHeader(f.failAll)
		// A server that echoes what it got: the key and the token must not survive.
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "SERVER_ERROR",
			"detail": "failed " + r.URL.String() + " auth " + r.Header.Get("Authorization")})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testKey && r.URL.Query().Get("token") != testKey {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "BAD_TOKEN", "detail": "bad token"})
		return
	}
	ok := func(data any, detail string) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "error": nil, "detail": detail, "data": data})
	}
	switch r.URL.Path {
	case "/v1/api/user/me":
		ok(map[string]any{"plan": f.plan, "additional_concurrent_slots": 2, "email": "someone@example.com", "premium_expires_at": "2027-01-01T00:00:00Z"}, "")
	case "/v1/api/torrents/checkcached":
		var out []cachedEntry
		for _, h := range strings.Split(r.URL.Query().Get("hash"), ",") {
			if e, ok := f.cached[h]; ok {
				out = append(out, e)
			}
		}
		if out == nil {
			ok(nil, "")
			return
		}
		ok(out, "")
	case "/v1/api/torrents/createtorrent":
		ok(map[string]any{"torrent_id": 777, "hash": "ABCDEF", "auth_id": "x"}, "Found Cached Torrent. Using Cached Download.")
	case "/v1/api/torrents/mylist":
		if id := r.URL.Query().Get("id"); id != "" {
			for _, it := range f.items {
				if fmt.Sprint(it["id"]) == id {
					ok(it, "")
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "NOT_FOUND", "detail": "no such torrent"})
			return
		}
		ok(f.items, "")
	case "/v1/api/torrents/requestdl":
		ok("https://store-1.example/dl/"+r.URL.Query().Get("token")+"/file?x=1", "")
	case "/v1/api/torrents/controltorrent":
		ok(nil, "Torrent deleted")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newFake(t *testing.T) (*fake, *Client) {
	f := &fake{t: t, plan: 3, cached: map[string]cachedEntry{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, NewWithKey(testKey, WithBaseURL(srv.URL), WithInterval(time.Millisecond))
}

func TestAccount(t *testing.T) {
	f, c := newFake(t)
	a, err := c.Account(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !a.Paid || a.PlanName != "Standard" || a.Slots != 7 || a.PermanentBytes != 500<<30 || a.ExpiresAt == "" {
		t.Errorf("Standard plan read as %+v", a)
	}
	f.plan = 0
	a, err = c.Account(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a.Paid || a.PlanName != "Free" {
		t.Errorf("free plan read as %+v", a)
	}
	if h := f.calls[0].Header.Get("Authorization"); h != "Bearer "+testKey {
		t.Errorf("Authorization header = %q", h)
	}
}

func TestWrongKey(t *testing.T) {
	_, c := newFake(t)
	bad := NewWithKey("not-the-key", WithBaseURL(c.base), WithInterval(time.Millisecond))
	_, err := bad.Account(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
	if strings.Contains(err.Error(), "not-the-key") {
		t.Errorf("error carries the key: %v", err)
	}
}

func TestNoKey(t *testing.T) {
	c := New(func() string { return "  " })
	if _, err := c.Account(context.Background()); !errors.Is(err, debrid.ErrNoKey) {
		t.Fatalf("err = %v, want ErrNoKey", err)
	}
	if _, err := c.Link(context.Background(), "1", "2"); !errors.Is(err, debrid.ErrNoKey) {
		t.Fatalf("Link err = %v, want ErrNoKey", err)
	}
}

func hashN(i int) string { return fmt.Sprintf("%040x", i+1) }

func TestCheckCachedBatchesByFifty(t *testing.T) {
	f, c := newFake(t)
	var hashes []string
	for i := 0; i < 120; i++ {
		hashes = append(hashes, strings.ToUpper(hashN(i)))
	}
	hashes = append(hashes, hashes[3], "") // duplicates and blanks are dropped
	f.cached[hashN(3)] = cachedEntry{Name: "Big Buck Bunny", Size: 276, Hash: hashN(3), Files: []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}{{Name: "Big Buck Bunny/Big Buck Bunny.mp4", Size: 270}}}
	f.cached[hashN(110)] = cachedEntry{Name: "Sintel", Size: 1, Hash: strings.ToUpper(hashN(110))}
	got, err := c.CheckCached(context.Background(), hashes)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 3 {
		t.Fatalf("%d calls for 120 hashes, want 3", len(f.calls))
	}
	for i, r := range f.calls {
		n := len(strings.Split(r.URL.Query().Get("hash"), ","))
		if want := []int{50, 50, 20}[i]; n != want {
			t.Errorf("call %d sent %d hashes, want %d", i, n, want)
		}
		if r.URL.Query().Get("format") != "list" || r.URL.Query().Get("list_files") != "true" {
			t.Errorf("call %d query = %s", i, r.URL.RawQuery)
		}
	}
	if len(got) != 2 {
		t.Fatalf("got %d cached, want 2: %v", len(got), got)
	}
	bbb := got[hashN(3)]
	if bbb.Name != "Big Buck Bunny" || len(bbb.Files) != 1 || bbb.Files[0].Size != 270 {
		t.Errorf("Big Buck Bunny = %+v", bbb)
	}
	if _, ok := got[hashN(110)]; !ok {
		t.Errorf("an upper-case hash in the answer wasn't keyed lower-case")
	}
}

func TestCheckCachedNoneCached(t *testing.T) {
	_, c := newFake(t)
	got, err := c.CheckCached(context.Background(), []string{hashN(1)})
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want nothing cached", got, err)
	}
	got, err = c.CheckCached(context.Background(), nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("no hashes: got %v, %v", got, err)
	}
}

func TestAddSendsMagnetNoSeedNoZip(t *testing.T) {
	f, c := newFake(t)
	added, err := c.Add(context.Background(), "magnet:?xt=urn:btih:"+hashN(1))
	if err != nil {
		t.Fatal(err)
	}
	if added.ID != "777" || added.Hash != "abcdef" || !added.Cached {
		t.Errorf("added = %+v", added)
	}
	r := f.calls[0]
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		t.Fatalf("createtorrent sent as %s %s", r.Method, r.Header.Get("Content-Type"))
	}
	body := f.bodies[0]
	for _, want := range []string{`name="magnet"`, "magnet:?xt=urn:btih:" + hashN(1), `name="seed"`, "\r\n\r\n3\r\n", `name="allow_zip"`, "\r\n\r\nfalse\r\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("createtorrent body lacks %q:\n%s", want, body)
		}
	}
}

func TestListFilesLinkDelete(t *testing.T) {
	f, c := newFake(t)
	f.items = []map[string]any{{
		"id": 159523006, "hash": "DEAD", "name": "Big Buck Bunny", "size": 276, "download_state": "cached",
		"files": []map[string]any{{"id": 0, "name": "Big Buck Bunny/Big Buck Bunny.mp4", "size": 270, "short_name": "Big Buck Bunny.mp4"}},
	}}
	items, err := c.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != "159523006" || items[0].Hash != "dead" || items[0].State != "cached" || len(items[0].Files) != 1 || items[0].Files[0].ID != "0" {
		t.Fatalf("items = %+v", items)
	}
	if q := f.calls[0].URL.Query(); q.Get("bypass_cache") != "true" {
		t.Errorf("mylist query = %s", f.calls[0].URL.RawQuery)
	}
	files, err := c.Files(context.Background(), "159523006")
	if err != nil || len(files) != 1 || files[0].Name != "Big Buck Bunny/Big Buck Bunny.mp4" {
		t.Fatalf("files = %+v, %v", files, err)
	}

	link, err := c.Link(context.Background(), "159523006", "0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(link.Reveal(), testKey) {
		t.Fatalf("the fake's link should carry the key; got %q", link.Reveal())
	}
	if q := f.calls[2].URL.Query(); q.Get("torrent_id") != "159523006" || q.Get("file_id") != "0" || q.Get("token") != testKey {
		t.Errorf("requestdl query has the wrong ids")
	}
	assertNoSecret(t, "link", link)

	if err := c.Delete(context.Background(), "159523006"); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(f.bodies[3]), &body); err != nil {
		t.Fatal(err)
	}
	if body["operation"] != "delete" || body["torrent_id"] != float64(159523006) {
		t.Errorf("controltorrent body = %v", body)
	}
	if err := c.Delete(context.Background(), "not-a-number"); err == nil {
		t.Error("Delete took a non-numeric id")
	}
}

// assertNoSecret prints v every way a log line or an error might, and fails if the key
// shows up in any of them.
func assertNoSecret(t *testing.T, what string, v any) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	log.Info("x", "v", v)
	jl := slog.New(slog.NewJSONHandler(&buf, nil))
	jl.Info("x", "v", v)
	js, _ := json.Marshal(map[string]any{"v": v})
	outs := []string{fmt.Sprint(v), fmt.Sprintf("%v %+v %#v %s %q %x", v, v, v, v, v, v), buf.String(), string(js)}
	if err, ok := v.(error); ok {
		outs = append(outs, err.Error())
	}
	for _, s := range outs {
		if strings.Contains(s, testKey) {
			t.Errorf("%s: the key shows in %q", what, s)
		}
	}
}

func TestErrorsAreRedacted(t *testing.T) {
	f, c := newFake(t)
	f.failAll = http.StatusInternalServerError
	_, err := c.Link(context.Background(), "1", "2")
	if err == nil {
		t.Fatal("no error from a failing server")
	}
	assertNoSecret(t, "requestdl error", err)
	if !strings.Contains(err.Error(), "REDACTED") {
		t.Errorf("the redacted error should say so: %v", err)
	}
	_, err = c.Account(context.Background())
	if err == nil {
		t.Fatal("no error from a failing server")
	}
	assertNoSecret(t, "user/me error", err)
	var api *APIError
	if !errors.As(err, &api) || api.Status != 500 {
		t.Errorf("err = %v, want an APIError with status 500", err)
	}
}

func TestTransportErrorsAreRedacted(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close() // nothing listens: the client's error carries the URL it tried
	c := NewWithKey(testKey, WithBaseURL(base), WithInterval(time.Millisecond))
	_, err := c.Link(context.Background(), "1", "2")
	if err == nil {
		t.Fatal("no error from a closed server")
	}
	assertNoSecret(t, "transport error", err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.Link(ctx, "1", "2")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled call should still be context.Canceled: %v", err)
	}
	assertNoSecret(t, "cancelled", err)
}

// A typed key's client shares the saved key's limiter: together they still make at most
// one call per interval.
func TestWithKeySharesTheLimiter(t *testing.T) {
	_, c := newFake(t)
	c.lim.interval = 40 * time.Millisecond
	other := c.WithKey("typed")
	if other.lim != c.lim {
		t.Fatal("WithKey made a limiter of its own")
	}
	start := time.Now()
	for i := 0; i < 4; i++ {
		cl := c
		if i%2 == 1 {
			cl = other
		}
		_, _ = cl.Account(context.Background())
	}
	if d := time.Since(start); d < 110*time.Millisecond {
		t.Errorf("4 calls over two clients took %v; they should share the spacing", d)
	}
}

// No layer of a returned error, however it's unwrapped, carries the key or a token.
func TestNoUnwrapLayerCarriesTheKey(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	f, live := newFake(t)
	f.failAll = http.StatusInternalServerError
	closed := NewWithKey(testKey, WithBaseURL(base), WithInterval(time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var errs []error
	for _, fn := range []func() error{
		func() error { _, err := closed.Link(context.Background(), "1", "2"); return err },
		func() error { _, err := closed.Account(context.Background()); return err },
		func() error { _, err := live.Link(context.Background(), "1", "2"); return err },
		func() error { _, err := live.Account(context.Background()); return err },
		func() error { _, err := closed.Link(ctx, "1", "2"); return err },
		func() error {
			_, ok := newFake(t)
			_, err := NewWithKey("wrong", WithBaseURL(ok.base), WithInterval(time.Millisecond)).Account(context.Background())
			return err
		},
	} {
		if err := fn(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) != 6 {
		t.Fatalf("got %d errors, want 6", len(errs))
	}
	var walk func(err error, depth int)
	walk = func(err error, depth int) {
		if err == nil || depth > 20 {
			return
		}
		s := err.Error()
		if strings.Contains(s, testKey) || regexpToken.MatchString(s) {
			t.Errorf("layer %d carries a secret: %q", depth, s)
		}
		assertNoSecret(t, "layer", err)
		switch u := err.(type) {
		case interface{ Unwrap() []error }:
			for _, e := range u.Unwrap() {
				walk(e, depth+1)
			}
		default:
			walk(errors.Unwrap(err), depth+1)
		}
	}
	for _, err := range errs {
		walk(err, 0)
	}
	// Matching still works through the redaction.
	if !errors.Is(errs[4], context.Canceled) {
		t.Errorf("cancel lost: %v", errs[4])
	}
	if !errors.Is(errs[5], ErrUnauthorized) {
		t.Errorf("unauthorized lost: %v", errs[5])
	}
	var api *APIError
	if !errors.As(errs[3], &api) || strings.Contains(api.Detail, testKey) {
		t.Errorf("APIError: %v", api)
	}
}

// regexpToken is an unredacted token= value.
var regexpToken = regexp.MustCompile(`(?i)token=[^R&\s]`)

func TestRedactString(t *testing.T) {
	for in, want := range map[string]string{
		"GET https://api/x?token=abc&file_id=1": "GET https://api/x?token=REDACTED&file_id=1",
		"key " + testKey + " in text":           "key REDACTED in text",
		"Token=zzz":                             "Token=REDACTED",
	} {
		if got := redactString(in, testKey); got != want {
			t.Errorf("redactString(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRateLimit(t *testing.T) {
	_, c := newFake(t)
	c.lim.interval = 40 * time.Millisecond
	start := time.Now()
	for i := 0; i < 4; i++ {
		if _, err := c.Account(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// Four calls: the first at once, then three spaced 40 ms apart.
	if d := time.Since(start); d < 110*time.Millisecond {
		t.Errorf("4 calls took %v; the limiter should space them", d)
	}
	if New(func() string { return "" }).lim.interval != MinInterval || MinInterval < 200*time.Millisecond {
		t.Errorf("the production spacing must allow at most 5 calls a second")
	}
}
