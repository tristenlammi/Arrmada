package audioserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/books"
	"github.com/tristenlammi/arrmada/internal/listening"
	"github.com/tristenlammi/arrmada/internal/metadata"
	"github.com/tristenlammi/arrmada/internal/netutil"
	"github.com/tristenlammi/arrmada/internal/settings"
	"github.com/tristenlammi/arrmada/internal/store"
)

type harness struct {
	t     *testing.T
	srv   *Server
	http  *httptest.Server
	users *auth.Service
	book  books.Book
	token string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessLogging(t, slog.Default())
}

// newHarnessLogging is newHarness with the server logging to log.
func newHarnessLogging(t *testing.T, log *slog.Logger) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB()
	users := auth.NewService(db)
	ctx := context.Background()
	if _, err := users.CreateUser(ctx, "reader", "correct-horse-1", auth.RoleRequester, false); err != nil {
		t.Fatal(err)
	}
	if _, err := users.CreateUser(ctx, "viewer", "correct-horse-2", auth.RoleReadonly, false); err != nil {
		t.Fatal(err)
	}
	bs := books.NewService(db, nil, slog.Default())
	added, _ := bs.AddWorks(ctx, []metadata.BookResult{{Key: "hc:1", Title: "Dungeon Crawler Carl", Author: "Matt Dinniman"}}, "", true)
	if len(added) != 1 {
		t.Fatal("book not added")
	}
	audio := filepath.Join(dir, "lib", "Matt Dinniman", "Dungeon Crawler Carl")
	_ = os.MkdirAll(audio, 0o755)
	for _, n := range []string{"Part 10.mp3", "Part 2.mp3", "Part 1.mp3"} {
		if err := os.WriteFile(filepath.Join(audio, n), bytes.Repeat([]byte(n[:6]), 2000), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := bs.MarkImported(ctx, added[0].ID, books.KindAudiobook, audio, "MP3", 36000, 3); err != nil {
		t.Fatal(err)
	}
	b, _ := bs.Get(ctx, added[0].ID)
	s := New(Options{DB: db, Books: bs, Listen: listening.NewStore(db), Users: users, Settings: settings.NewService(db),
		Log: log, FFprobe: "ffprobe-not-installed", DataDir: dir})
	for name, pw := range map[string]string{"reader": "listen-pass-1", "viewer": "listen-pass-2"} {
		u, _ := users.UserByUsername(ctx, name)
		if err := s.Accounts.SetPassword(ctx, u.ID, pw, false); err != nil {
			t.Fatal(err)
		}
	}
	h := &harness{t: t, srv: s, http: httptest.NewServer(s.Handler()), users: users, book: b}
	t.Cleanup(h.http.Close)
	return h
}

func (h *harness) do(method, path string, body any, hdr map[string]string) (int, []byte) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.http.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Lissen/1.9 (Android 15)")
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (h *harness) json(method, path string, body any) map[string]any {
	h.t.Helper()
	code, out := h.do(method, path, body, nil)
	if code != 200 {
		h.t.Fatalf("%s %s: HTTP %d %s", method, path, code, out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		h.t.Fatalf("%s %s: not a JSON object: %s", method, path, out)
	}
	return m
}

// need checks fields Lissen's models declare non-null are present and not null.
func need(t *testing.T, where string, m map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if v, ok := m[k]; !ok || v == nil {
			t.Errorf("%s: missing required field %q", where, k)
		}
	}
}

func obj1(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected an object, got %T", v)
	}
	return m
}

func list1(t *testing.T, v any) []any {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("expected a list, got %T", v)
	}
	return l
}

// The whole Lissen conversation, checked against its models.
func TestLissenConversation(t *testing.T) {
	h := newHarness(t)
	key := itemKeyFor(h.book.ID, 0)

	st := h.json("GET", "/status", nil)
	if list1(t, st["authMethods"])[0] != "local" {
		t.Fatalf("status authMethods: %v", st["authMethods"])
	}

	// Wrong password, then a read-only account, then the real sign-in.
	if code, _ := h.do("POST", "/login", map[string]string{"username": "reader", "password": "nope"}, nil); code != 401 {
		t.Fatalf("wrong password: HTTP %d", code)
	}
	if code, _ := h.do("POST", "/login", map[string]string{"username": "viewer", "password": "listen-pass-2"}, nil); code != 403 {
		t.Fatalf("read-only account: HTTP %d, want 403", code)
	}
	code, out := h.do("POST", "/login", map[string]string{"username": "reader", "password": "listen-pass-1"}, map[string]string{"x-return-tokens": "true"})
	if code != 200 {
		t.Fatalf("login: HTTP %d %s", code, out)
	}
	var login map[string]any
	_ = json.Unmarshal(out, &login)
	user := obj1(t, login["user"])
	need(t, "login.user", user, "id", "username", "token", "accessToken", "refreshToken")
	if login["userDefaultLibraryId"] != libraryID {
		t.Fatalf("userDefaultLibraryId = %v", login["userDefaultLibraryId"])
	}
	h.token = user["accessToken"].(string)
	refresh := user["refreshToken"].(string)

	auth := h.json("POST", "/api/authorize", nil)
	need(t, "authorize.user", obj1(t, auth["user"]), "username")
	need(t, "authorize.serverSettings", obj1(t, auth["serverSettings"]), "version")

	libs := h.json("GET", "/api/libraries", nil)
	need(t, "library", obj1(t, list1(t, libs["libraries"])[0]), "id", "name", "mediaType")

	lib := h.json("GET", "/api/libraries/"+libraryID+"?include=filterdata", nil)
	need(t, "library.filterdata", obj1(t, lib["filterdata"]), "authors", "genres", "tags", "series")

	items := h.json("GET", "/api/libraries/"+libraryID+"/items?limit=10&page=0&sort=media.metadata.title&desc=0&minified=1&filter=progress.bm90LWZpbmlzaGVk&collapseseries=0", nil)
	need(t, "items", items, "results", "page", "total")
	res := list1(t, items["results"])
	if len(res) != 1 {
		t.Fatalf("items results = %d, want 1", len(res))
	}
	it := obj1(t, res[0])
	need(t, "items[0]", it, "id", "media")
	need(t, "items[0].media", obj1(t, it["media"]), "metadata")

	book := h.json("GET", "/api/items/"+key, nil)
	need(t, "item", book, "id", "ino", "libraryId", "media", "addedAt", "ctimeMs")
	media := obj1(t, book["media"])
	need(t, "item.media", media, "metadata", "audioFiles", "chapters")
	need(t, "item.media.metadata", obj1(t, media["metadata"]), "title")
	files := list1(t, media["audioFiles"])
	if len(files) != 3 {
		t.Fatalf("audio files = %d, want 3", len(files))
	}
	f0 := obj1(t, files[0])
	need(t, "audioFile", f0, "index", "ino", "metadata", "mimeType")
	need(t, "audioFile.metadata", obj1(t, f0["metadata"]), "filename", "ext", "size")
	if name := obj1(t, f0["metadata"])["filename"]; name != "Part 1.mp3" {
		t.Fatalf("first file %v — files must be in natural order (Part 1, 2, 10)", name)
	}
	if obj1(t, obj1(t, files[2])["metadata"])["filename"] != "Part 10.mp3" {
		t.Fatal("Part 10 must come last")
	}

	play := h.json("POST", "/api/items/"+key+"/play", map[string]any{
		"deviceInfo":         map[string]string{"clientName": "Lissen", "deviceId": "dev-1", "deviceName": "Pixel 8"},
		"supportedMimeTypes": []string{"audio/mpeg"}, "mediaPlayer": "exo", "forceTranscode": false, "forceDirectPlay": true,
	})
	need(t, "play", play, "id", "libraryItemId", "audioTracks")
	sid := play["id"].(string)

	if code, out := h.do("POST", "/api/session/"+sid+"/sync", map[string]float64{"timeListened": 0, "currentTime": 120}, nil); code != 200 {
		t.Fatalf("sync: HTTP %d %s", code, out)
	}
	prog := h.json("GET", "/api/me/progress/"+key, nil)
	need(t, "progress", prog, "libraryItemId", "currentTime", "isFinished", "lastUpdate", "progress")
	if prog["currentTime"].(float64) != 120 {
		t.Fatalf("progress currentTime = %v", prog["currentTime"])
	}
	// Closing with no body says nothing about where the app is: the place stays put.
	if code, out := h.do("POST", "/api/session/"+sid+"/close", nil, nil); code != 200 {
		t.Fatalf("close: HTTP %d %s", code, out)
	}
	if got := h.json("GET", "/api/me/progress/"+key, nil)["currentTime"].(float64); got != 120 {
		t.Fatalf("an empty close moved the place to %v", got)
	}

	// Streaming, with a Range request (seeking).
	ino := f0["ino"].(string)
	if code, _ := h.do("GET", "/api/items/"+key+"/file/"+ino, nil, nil); code != 200 {
		t.Fatalf("stream: HTTP %d", code)
	}
	if code, _ := h.do("GET", "/api/items/"+key+"/file/"+ino, nil, map[string]string{"Range": "bytes=100-199"}); code != 206 {
		t.Fatalf("range request: HTTP %d, want 206", code)
	}

	// Offline listening uploaded later.
	local := h.json("POST", "/api/session/local-all", map[string]any{
		"deviceInfo": map[string]string{"clientName": "Lissen", "deviceId": "dev-1", "deviceName": "Pixel 8"},
		"sessions": []map[string]any{{"id": "off-1", "libraryItemId": key, "mediaType": "book", "displayTitle": "x",
			"duration": 36000, "playMethod": 3, "mediaPlayer": "exo", "deviceInfo": map[string]string{"clientName": "Lissen", "deviceId": "dev-1", "deviceName": "Pixel 8"},
			"date": "2026-09-01", "dayOfWeek": "Tuesday", "startTime": 120, "currentTime": 900, "timeListening": 780,
			"startedAt": 1, "updatedAt": 9_999_999_999_999}},
	})
	r0 := obj1(t, list1(t, local["results"])[0])
	if r0["id"] != "off-1" || r0["success"] != true {
		t.Fatalf("local-all result: %v", r0)
	}
	if got := h.json("GET", "/api/me/progress/"+key, nil)["currentTime"].(float64); got != 900 {
		t.Fatalf("place after the offline upload = %v, want 900", got)
	}
	// A progress PATCH back to the start is held like any big jump back, not saved.
	if r := h.json("PATCH", "/api/me/progress/"+key, map[string]any{"currentTime": 0, "duration": 36000}); r["currentTime"] != 900.0 {
		t.Fatalf("a PATCH back to 0:00 replaced the place: %v", r["currentTime"])
	}

	// Bookmarks and /api/me.
	bm := h.json("POST", "/api/me/item/"+key+"/bookmark", map[string]any{"time": 300, "title": "Good bit"})
	need(t, "bookmark", bm, "libraryItemId", "time", "title", "createdAt")
	me := h.json("GET", "/api/me", nil)
	if len(list1(t, me["mediaProgress"])) != 1 || len(list1(t, me["bookmarks"])) != 1 {
		t.Fatalf("/api/me progress/bookmarks: %v %v", me["mediaProgress"], me["bookmarks"])
	}
	if code, _ := h.do("DELETE", "/api/me/item/"+key+"/bookmark/300", nil, nil); code != 200 {
		t.Fatal("bookmark delete failed")
	}

	// Home shelves, authors, search, batch.
	code, out = h.do("GET", "/api/libraries/"+libraryID+"/personalized", nil, nil)
	var shelves []map[string]any
	if code != 200 || json.Unmarshal(out, &shelves) != nil || len(shelves) == 0 {
		t.Fatalf("personalized: %d %s", code, out)
	}
	need(t, "shelf", shelves[0], "id", "labelStringKey", "entities")
	if shelves[0]["id"] != "continue-listening" {
		t.Fatalf("first shelf is %v, want continue-listening", shelves[0]["id"])
	}
	need(t, "shelf entity", obj1(t, list1(t, shelves[0]["entities"])[0]), "id", "libraryId")
	authors := h.json("GET", "/api/libraries/"+libraryID+"/authors?limit=20&page=0&sort=name&desc=0", nil)
	need(t, "authors", authors, "results", "page", "total")
	need(t, "author", obj1(t, list1(t, authors["results"])[0]), "id", "name")
	search := h.json("GET", "/api/libraries/"+libraryID+"/search?q=crawler&limit=10", nil)
	need(t, "search", search, "book", "authors", "series")
	if len(list1(t, search["book"])) != 1 {
		t.Fatalf("search found %v", search["book"])
	}
	batch := h.json("POST", "/api/items/batch/get", map[string]any{"libraryItemIds": []string{key, "b999"}})
	if len(list1(t, batch["libraryItems"])) != 1 {
		t.Fatalf("batch: %v", batch["libraryItems"])
	}
	authorID := obj1(t, list1(t, authors["results"])[0])["id"].(string)
	ai := h.json("GET", "/api/authors/"+authorID+"?include=items", nil)
	if len(list1(t, ai["libraryItems"])) != 1 {
		t.Fatalf("author items: %v", ai["libraryItems"])
	}

	// Refresh gives a working access token; the old refresh token keeps working.
	code, out = h.do("POST", "/auth/refresh", nil, map[string]string{"x-refresh-token": refresh, "x-return-tokens": "true"})
	if code != 200 {
		t.Fatalf("refresh: HTTP %d %s", code, out)
	}
	var ref map[string]any
	_ = json.Unmarshal(out, &ref)
	h.token = obj1(t, ref["user"])["accessToken"].(string)
	h.json("GET", "/api/me", nil)
	if code, _ := h.do("POST", "/auth/refresh", nil, map[string]string{"x-refresh-token": refresh}); code != 200 {
		t.Fatal("refresh token must survive a refresh (no rotation)")
	}

	// Revoking the device signs it out.
	devs, _ := h.srv.Accounts.Devices(context.Background(), 0)
	if len(devs) != 1 || devs[0].Device != "Pixel 8" {
		t.Fatalf("devices: %+v", devs)
	}
	_ = h.srv.Accounts.RevokeFamily(context.Background(), devs[0].Family, 0)
	if code, _ := h.do("GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("revoked device still signed in: HTTP %d", code)
	}
}

// The Arrmada password signs in, and so does an audiobook password set before apps used
// it. Someone with neither (a Plex sign-in account) can't connect. Changing the old
// audiobook password (with sign-out) or removing it signs devices out, and an admin
// switching a user off locks them out.
func TestAudioPasswordAndAccess(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	u, _ := h.users.UserByUsername(ctx, "reader")
	login := func(user, pw string) (int, string) {
		code, out := h.do("POST", "/login", map[string]string{"username": user, "password": pw}, nil)
		if code != 200 {
			return code, ""
		}
		var l map[string]any
		_ = json.Unmarshal(out, &l)
		return code, obj1(t, l["user"])["accessToken"].(string)
	}

	if code, _ := login("reader", "correct-horse-1"); code != 200 {
		t.Fatalf("Arrmada password: HTTP %d", code)
	}
	if code, _ := login("reader", "listen-pass-1"); code != 200 {
		t.Fatalf("the audiobook password from before: HTTP %d", code)
	}
	if err := h.srv.Accounts.RemovePassword(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := login("reader", "listen-pass-1"); code != 401 {
		t.Fatalf("a removed audiobook password still signs in: HTTP %d", code)
	}
	code, arrmadaTok := login("reader", "correct-horse-1")
	if code != 200 {
		t.Fatalf("Arrmada password after removing the old one: HTTP %d", code)
	}
	if !h.srv.Accounts.HasPassword(ctx, u.ID) || !h.srv.Accounts.HasAccountPassword(ctx, u.ID) || h.srv.Accounts.HasOldPassword(ctx, u.ID) {
		t.Fatal("password state after removing the old one is wrong")
	}

	// A Plex sign-in account holds a random password nobody knows (password_login 0):
	// it can't sign in, and a phone signed in before stops working.
	if _, err := h.srv.Accounts.db.ExecContext(ctx, `UPDATE users SET password_login = 0 WHERE id = ?`, u.ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := login("reader", "correct-horse-1"); code != 401 {
		t.Fatalf("an account with no password of its own signed in: HTTP %d", code)
	}
	h.token = arrmadaTok
	if code, _ := h.do("GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("device kept its sign-in with no password left on the account: HTTP %d", code)
	}
	if h.srv.Accounts.HasPassword(ctx, u.ID) || h.srv.Accounts.PasswordsSet(ctx)[u.ID] {
		t.Fatal("an account with no password counts as having one")
	}
	if err := h.srv.Accounts.SetPassword(ctx, u.ID, "short", false); err == nil {
		t.Fatal("a too-short password was accepted")
	}
	if err := h.srv.Accounts.SetPassword(ctx, u.ID, "listen-pass-1", false); err != nil {
		t.Fatal(err)
	}
	code, tok := login("READER", "listen-pass-1") // usernames aren't case-sensitive
	if code != 200 {
		t.Fatalf("audiobook password login: HTTP %d", code)
	}
	h.token = tok
	h.json("GET", "/api/me", nil)

	// Changing it without sign-out keeps the phone; with sign-out drops it.
	if err := h.srv.Accounts.SetPassword(ctx, u.ID, "listen-pass-2", false); err != nil {
		t.Fatal(err)
	}
	h.json("GET", "/api/me", nil)
	if code, _ := login("reader", "listen-pass-1"); code != 401 {
		t.Fatalf("old password still works: HTTP %d", code)
	}
	if err := h.srv.Accounts.SetPassword(ctx, u.ID, "listen-pass-3", true); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("device survived a password change with sign-out: HTTP %d", code)
	}

	// Removing the password signs out too.
	_, h.token = login("reader", "listen-pass-3")
	h.json("GET", "/api/me", nil)
	if err := h.srv.Accounts.RemovePassword(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do("GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("device survived removing the password: HTTP %d", code)
	}

	_ = h.srv.Accounts.SetPassword(ctx, u.ID, "listen-pass-4", false)
	_, h.token = login("reader", "listen-pass-4")
	_ = h.srv.SetAllowed(ctx, u.ID, false)
	if code, _ := h.do("GET", "/api/me", nil, nil); code != 401 {
		t.Fatalf("switched-off user still has access: HTTP %d", code)
	}
}

// Every sign-in costs the same two password checks, whichever passwords the account has
// and whether it exists at all, so the time an answer takes gives neither away.
func TestMatchPasswordWhicheverIsSet(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	u, _ := h.users.UserByUsername(ctx, "reader") // has both
	a := h.srv.Accounts
	if got := a.matchPassword(ctx, u, "correct-horse-1"); got == "" || got != a.accountHash(ctx, u.ID) {
		t.Error("the Arrmada password didn't match its own hash")
	}
	if got := a.matchPassword(ctx, u, "listen-pass-1"); got == "" || got != a.oldHash(ctx, u.ID) {
		t.Error("the old audiobook password didn't match its own hash")
	}
	// The stand-in used where there's no hash never counts as a match.
	const standIn = "arrmada-audiobook-timing-guard"
	if a.matchPassword(ctx, nil, standIn) != "" {
		t.Error("nobody's account matched the stand-in password")
	}
	if err := a.RemovePassword(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if a.matchPassword(ctx, u, standIn) != "" || a.matchPassword(ctx, u, "listen-pass-1") != "" {
		t.Error("a missing password matched")
	}
}

// Proxy headers only count from a local proxy (the Cloudflare tunnel); from anywhere
// else they could be forged to dodge the login limit.
func TestClientIP(t *testing.T) {
	for _, c := range []struct{ remote, cf, want string }{
		{"127.0.0.1:5000", "203.0.113.9", "203.0.113.9"},
		{"172.18.0.4:5000", "203.0.113.9", "203.0.113.9"},
		{"198.51.100.7:5000", "203.0.113.9", "198.51.100.7"},
		{"198.51.100.7:5000", "", "198.51.100.7"},
	} {
		r := httptest.NewRequest("POST", "/login", nil)
		r.RemoteAddr = c.remote
		if c.cf != "" {
			r.Header.Set("Cf-Connecting-Ip", c.cf)
		}
		if got := netutil.ClientIP(r); got != c.want {
			t.Errorf("clientIP(%s, cf=%q) = %s, want %s", c.remote, c.cf, got, c.want)
		}
	}
}

// Guessing one account's password is limited however many addresses take turns.
func TestLoginLimitPerAccount(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 10; i++ {
		if code, _ := h.do("POST", "/login", map[string]string{"username": "reader", "password": "wrong"},
			map[string]string{"Cf-Connecting-Ip": fmt.Sprintf("203.0.113.%d", i)}); code != 401 {
			t.Fatalf("attempt %d: HTTP %d", i, code)
		}
	}
	if code, _ := h.do("POST", "/login", map[string]string{"username": "reader", "password": "listen-pass-1"},
		map[string]string{"Cf-Connecting-Ip": "203.0.113.200"}); code != 429 {
		t.Fatalf("11th attempt on one account from a new address: HTTP %d, want 429", code)
	}
}

// fakeThrottle records what /login told it, and holds sign-ins while hold is set.
type fakeThrottle struct {
	mu                sync.Mutex
	hold              bool
	failed, succeeded []string
	open              int // turns handed out and not yet given back
}

func (f *fakeThrottle) Turn(_ *http.Request, _ string) (func(), bool, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hold {
		return nil, true, 42 * time.Second
	}
	f.open++
	return func() { f.mu.Lock(); f.open--; f.mu.Unlock() }, false, 0
}

func (f *fakeThrottle) Failed(_ *http.Request, u, _ string) {
	f.mu.Lock()
	f.failed = append(f.failed, u)
	f.mu.Unlock()
}

func (f *fakeThrottle) Succeeded(_ *http.Request, u string) {
	f.mu.Lock()
	f.succeeded = append(f.succeeded, u)
	f.mu.Unlock()
}

// With a throttle set, /login answers to it alone: only wrong passwords are reported as
// failures, a held sign-in gets 429 with Retry-After, and the old attempt cap is gone (a
// listening app signing in over and over is never shut out by its own successes).
func TestLoginUsesTheThrottle(t *testing.T) {
	h := newHarness(t)
	f := &fakeThrottle{}
	h.srv.SetThrottle(f)
	for i := 0; i < 15; i++ {
		if code, _ := h.do("POST", "/login", map[string]string{"username": "reader", "password": "listen-pass-1"}, nil); code != 200 {
			t.Fatalf("sign-in %d: HTTP %d", i, code)
		}
	}
	if code, _ := h.do("POST", "/login", map[string]string{"username": "reader", "password": "wrong"}, nil); code != 401 {
		t.Fatalf("wrong password: HTTP %d", code)
	}
	f.mu.Lock()
	if len(f.succeeded) != 15 || len(f.failed) != 1 || f.failed[0] != "reader" || f.open != 0 {
		t.Errorf("succeeded %d, failed %v, turns still held %d", len(f.succeeded), f.failed, f.open)
	}
	f.hold = true
	f.mu.Unlock()
	r, _ := http.NewRequest("POST", h.http.URL+"/login", strings.NewReader(`{"username":"reader","password":"listen-pass-1"}`))
	r.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 429 || res.Header.Get("Retry-After") != "43" {
		t.Errorf("held sign-in: HTTP %d, Retry-After %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
}

// Routes newer Audiobookshelf clients (Plappa) call while loading answer in the right
// shape, and the expanded item is a superset of the list item, as Audiobookshelf 2.36+
// promises.
func TestNewerClientRoutes(t *testing.T) {
	h := newHarness(t)
	key := itemKeyFor(h.book.ID, 0)
	_, out := h.do("POST", "/login", map[string]string{"username": "reader", "password": "listen-pass-1"}, nil)
	var login map[string]any
	_ = json.Unmarshal(out, &login)
	h.token = obj1(t, login["user"])["accessToken"].(string)

	h.json("PATCH", "/api/me/progress/"+key, map[string]any{"currentTime": 120, "duration": 36000})
	h.json("POST", "/api/me/item/"+key+"/bookmark", map[string]any{"time": 60, "title": "Mordecai"})
	if mp := list1(t, h.json("GET", "/api/me/progress", nil)["mediaProgress"]); len(mp) != 1 || obj1(t, mp[0])["libraryItemId"] != key {
		t.Fatalf("/api/me/progress = %v", mp)
	}
	if bm := list1(t, h.json("GET", "/api/me/bookmarks", nil)["bookmarks"]); len(bm) != 1 {
		t.Fatalf("/api/me/bookmarks = %v", bm)
	}
	if bm := list1(t, h.json("GET", "/api/me/bookmarks/"+key, nil)["bookmarks"]); len(bm) != 1 {
		t.Fatalf("/api/me/bookmarks/{id} = %v", bm)
	}
	for _, p := range []string{"/api/me/listening-sessions?itemsPerPage=10&page=0", "/api/me/item/listening-sessions/" + key, "/api/me/sessions"} {
		need(t, p, h.json("GET", p, nil), "sessions", "total", "numPages", "itemsPerPage")
	}
	lib := "/api/libraries/" + libraryID
	for _, p := range []string{lib + "/collections", lib + "/playlists", lib + "/recent-episodes"} {
		need(t, p, h.json("GET", p, nil), "results", "total")
	}
	need(t, "narrators", h.json("GET", lib+"/narrators", nil), "narrators")
	need(t, "stats", h.json("GET", lib+"/stats", nil), "totalItems", "totalDuration", "totalSize")
	need(t, "collections", h.json("GET", "/api/collections", nil), "collections")
	need(t, "playlists", h.json("GET", "/api/playlists", nil), "playlists")
	h.json("GET", "/api/me/series/x/remove-from-continue-listening", nil)

	list := obj1(t, list1(t, h.json("GET", lib+"/items?limit=10&page=0", nil)["results"])[0])
	full := h.json("GET", "/api/items/"+key+"?expanded=1", nil)
	for k := range list {
		if _, ok := full[k]; !ok && k != "userMediaProgress" {
			t.Errorf("expanded item lacks list field %q", k)
		}
	}
	fullMedia := obj1(t, full["media"])
	for k := range obj1(t, list["media"]) {
		if _, ok := fullMedia[k]; !ok {
			t.Errorf("expanded media lacks list field %q", k)
		}
	}
	for k := range obj1(t, obj1(t, list["media"])["metadata"]) {
		if _, ok := obj1(t, fullMedia["metadata"])[k]; !ok {
			t.Errorf("expanded metadata lacks list field %q", k)
		}
	}

	if code, _ := h.do("GET", "/api/no-such-route", nil, nil); code != 404 {
		t.Fatalf("unknown route: HTTP %d", code)
	}
}

// Signing in the other ways Audiobookshelf allows: a form post, and refreshing with the
// refresh_token cookie. Access tokens read like Audiobookshelf's JWTs.
func TestFormLoginCookieRefreshAndTokenShape(t *testing.T) {
	h := newHarness(t)
	form := url.Values{"username": {"reader"}, "password": {"listen-pass-1"}}.Encode()
	req, _ := http.NewRequest("POST", h.http.URL+"/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("form login: HTTP %d", resp.StatusCode)
	}
	var login map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&login)
	access := obj1(t, login["user"])["accessToken"].(string)

	parts := strings.Split(access, ".")
	if len(parts) != 3 {
		t.Fatalf("access token isn't JWT-shaped: %d parts", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err != nil || json.Unmarshal(raw, &claims) != nil {
		t.Fatalf("claims don't decode: %v", err)
	}
	if exp, _ := claims["exp"].(float64); exp < float64(time.Now().Add(29*24*time.Hour).Unix()) || claims["type"] != "access" || claims["username"] != "reader" {
		t.Fatalf("claims = %v", claims)
	}

	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "refresh_token" {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly {
		t.Fatalf("no refresh_token cookie: %v", resp.Cookies())
	}
	code, out := h.do("POST", "/auth/refresh", nil, map[string]string{"Cookie": "refresh_token=" + cookie.Value})
	if code != 200 {
		t.Fatalf("cookie refresh: HTTP %d %s", code, out)
	}
	h.token = access
	h.json("GET", "/api/libraries", nil)
}

// An offline upload in the types an iOS app may send — fractional times, ISO dates,
// numeric ids, an odd device block — is taken like Audiobookshelf takes it, and an empty
// upload is nothing to sync rather than an error.
func TestLenientOfflineUpload(t *testing.T) {
	h := newHarness(t)
	key := itemKeyFor(h.book.ID, 0)
	_, out := h.do("POST", "/login", map[string]string{"username": "reader", "password": "listen-pass-1"}, nil)
	var login map[string]any
	_ = json.Unmarshal(out, &login)
	h.token = obj1(t, login["user"])["accessToken"].(string)

	if code, out := h.do("POST", "/api/session/local-all", nil, nil); code != 200 {
		t.Fatalf("empty upload: HTTP %d %s", code, out)
	}
	now := time.Now()
	body := map[string]any{
		"deviceInfo": map[string]any{"deviceId": 42, "clientName": "plappa", "sdkVersion": 26},
		"sessions": []any{
			map[string]any{"id": 7, "libraryItemId": key, "episodeId": nil, "duration": "36000", "currentTime": 300.5,
				"timeListening": 30.25, "startTime": 270.25, "startedAt": float64(now.Add(-time.Minute).UnixMilli()) + 0.5,
				"updatedAt": now.UTC().Format(time.RFC3339Nano), "displayTitle": "Dungeon Crawler Carl"},
			"not a session",
		},
	}
	res := list1(t, h.json("POST", "/api/session/local-all", body)["results"])
	if len(res) != 2 || obj1(t, res[0])["success"] != true || obj1(t, res[1])["success"] != false {
		t.Fatalf("results = %v", res)
	}
	p := h.json("GET", "/api/me/progress/"+key, nil)
	if p["currentTime"].(float64) != 300.5 {
		t.Fatalf("place after upload = %v", p["currentTime"])
	}

	// Plappa's form: the sessions as a bare list.
	bare := []any{map[string]any{"id": "s2", "libraryItemId": key, "currentTime": 400, "duration": 36000,
		"timeListening": 20, "startTime": 380, "startedAt": now.UnixMilli(), "updatedAt": now.Add(time.Second).UnixMilli()}}
	code, out := h.do("POST", "/api/session/local-all", bare, nil)
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	if code != 200 || len(list1(t, got["results"])) != 1 || obj1(t, list1(t, got["results"])[0])["success"] != true {
		t.Fatalf("bare-list upload: HTTP %d %s", code, out)
	}

	lib := obj1(t, list1(t, h.json("GET", "/api/libraries?include=stats", nil)["libraries"])[0])
	need(t, "library.stats", obj1(t, lib["stats"]), "totalItems", "totalSize", "totalDuration", "numAudioFiles")
	need(t, "library.settings", obj1(t, lib["settings"]), "metadataPrecedence", "coverAspectRatio")
	need(t, "library.folders[0]", obj1(t, list1(t, lib["folders"])[0]), "addedAt", "fullPath")
}

// Every answer carries the basic security headers, errors and preflights included, and web
// clients on another origin are still let in. Nosniff makes the type sent the one that
// counts, so audio has to be sent as audio.
func TestSecurityHeaders(t *testing.T) {
	h := newHarness(t)
	h.signIn()
	item := "/api/items/" + itemKeyFor(h.book.ID, 0)
	for _, c := range []struct {
		method, path string
		code         int
		contentType  string
	}{
		{"GET", "/ping", 200, "application/json; charset=utf-8"},
		{"GET", item + "/file/" + inoFor("Part 1.mp3"), 200, "audio/mpeg"},
		{"GET", item + "/download", 200, "application/zip"},
		{"GET", item + "/cover", 404, "text/plain; charset=utf-8"},
		{"GET", "/no/such/route", 404, ""},
		{"OPTIONS", item, 204, ""},
	} {
		req, _ := http.NewRequest(c.method, h.http.URL+c.path, nil)
		req.Header.Set("Authorization", "Bearer "+h.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.code {
			t.Errorf("%s %s: HTTP %d, want %d", c.method, c.path, resp.StatusCode, c.code)
		}
		if got := resp.Header.Get("Content-Type"); c.contentType != "" && got != c.contentType {
			t.Errorf("%s %s: Content-Type %q, want %q", c.method, c.path, got, c.contentType)
		}
		for name, want := range map[string]string{
			"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer",
			"Access-Control-Allow-Origin": "*",
		} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("%s %s: %s = %q, want %q", c.method, c.path, name, got, want)
			}
		}
	}
}
