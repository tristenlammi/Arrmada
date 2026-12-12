package debrid

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// reqProvider is the serving fake plus an account that can add.
type reqProvider struct {
	*serveProvider
	mu      sync.Mutex
	account map[string]Item // in the account, by id
	next    int
	adds    int
	noFiles bool
	addID   string // the id Add answers with, when set (TorBox answering with an item it has)
	// lostAnswer: Add adds the item but answers an error (the answer was lost).
	lostAnswer bool
	onAdd      func() // runs inside Add, after the item is in the account
}

func newReqFixture(t *testing.T) (serveFixture, *reqProvider) {
	t.Helper()
	f := newServeFixture(t)
	p := &reqProvider{serveProvider: f.p, account: map[string]Item{}, next: 900}
	f.s.Provider = p
	return f, p
}

func (p *reqProvider) Add(_ context.Context, magnet string) (Added, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.adds++
	h := strings.TrimPrefix(magnet, "magnet:?xt=urn:btih:")
	p.next++
	id := fmt.Sprint(p.next)
	if p.addID != "" {
		id = p.addID
	}
	p.account[id] = Item{ID: id, Hash: h, Name: "Sintel", State: "cached",
		Files: []File{{ID: "1", Name: "Sintel/Sintel.mkv", Size: 4096}, {ID: "2", Name: "Sintel/Sintel.srt", Size: 10}}}
	if p.onAdd != nil {
		p.onAdd()
	}
	if p.lostAnswer {
		return Added{}, lostErr{}
	}
	return Added{ID: id, Hash: h, Cached: true}, nil
}

func (p *reqProvider) List(context.Context) ([]Item, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Item
	for _, it := range p.account {
		out = append(out, it)
	}
	return out, nil
}

func (p *reqProvider) Item(ctx context.Context, id string) (Item, error) {
	if err := ctx.Err(); err != nil {
		return Item{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	it, ok := p.account[id]
	if !ok {
		return Item{}, errors.New("gone")
	}
	if p.noFiles {
		it.Files = nil
	}
	return it, nil
}

func (p *reqProvider) Delete(ctx context.Context, id string) error {
	p.mu.Lock()
	delete(p.account, id)
	p.mu.Unlock()
	return p.serveProvider.Delete(ctx, id)
}

// lostErr is TorBox not answering (the client's transient errors say so).
type lostErr struct{}

func (lostErr) Error() string   { return "connection reset" }
func (lostErr) Transient() bool { return true }

const sintelHash = "08ada5a7a6183aae1e09d831df6748d566095a10"

// The policies: Prefer cached answers every cached release in rank order, Best only the
// first release and only when it's cached, Never nothing. A release with no hash, or over
// the plan's limit, is never offered; a cooling-down account takes nothing.
func TestPickCachedPolicies(t *testing.T) {
	ctx := context.Background()
	s, p, _, _ := newService(t)
	turnOn(t, s)
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	p.cached[b] = Cached{Hash: b, Size: 10}
	p.cached[c] = Cached{Hash: c, Size: 10}
	rels := []Release{{Key: "A", Hash: strings.ToUpper(a)}, {Key: "none"}, {Key: "B", Hash: b}, {Key: "C", Hash: c}}

	got, err := s.PickCached(ctx, PolicyPrefer, rels)
	if err != nil || len(got) != 2 || got[0].Key != "B" || got[1].Key != "C" {
		t.Fatalf("prefer: %+v %v", got, err)
	}
	if got, err := s.PickCached(ctx, PolicyBest, rels); err != nil || len(got) != 0 {
		t.Fatalf("best with the top release uncached: %+v %v", got, err)
	}
	if got, err := s.PickCached(ctx, PolicyBest, rels[2:]); err != nil || len(got) != 1 || got[0].Key != "B" {
		t.Fatalf("best with the top release cached: %+v %v", got, err)
	}
	before := p.callCount()
	if got, err := s.PickCached(ctx, PolicyNever, rels); err != nil || got != nil || p.callCount() != before {
		t.Fatalf("never: %+v %v, %d calls", got, err, p.callCount()-before)
	}

	// The plan's per-download limit: the cache's own size counts too.
	p.account.MaxDownloadBytes = 200 << 30
	p.cached[b] = Cached{Hash: b, Size: 250 << 30}
	if got, _ := s.PickCached(ctx, PolicyPrefer, rels); len(got) != 1 || got[0].Key != "C" {
		t.Fatalf("over the limit: %+v", got)
	}
	if got, _ := s.PickCached(ctx, PolicyPrefer, []Release{{Key: "big", Hash: c, Size: 300 << 30}}); len(got) != 0 {
		t.Fatalf("a listing over the limit was offered: %+v", got)
	}

	// TorBox fills in cooldown_until on paid accounts too, but the cooldown only binds the
	// free plan: a paid account with one in the future still picks.
	p.account.CooldownUntil = s.now().Add(time.Hour).UTC().Format(time.RFC3339)
	if got, err := s.PickCached(ctx, PolicyPrefer, rels); err != nil || len(got) == 0 {
		t.Fatalf("a paid account with a cooldown date: %+v %v", got, err)
	}
	if !p.account.Paid || s.CoolingDown(p.account) {
		t.Fatal("a paid account reads as cooling down")
	}
	if s.CoolingDown(Account{CooldownUntil: s.now().Add(time.Hour).UTC().Format(time.RFC3339)}) != true {
		t.Fatal("a free account's cooldown in the future isn't one")
	}
	p.account.CooldownUntil = s.now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if _, err := s.PickCached(ctx, PolicyPrefer, rels); err != nil {
		t.Fatalf("a cooldown in the past: %v", err)
	}

	p.cacheErr = errors.New("TorBox answered 502")
	if _, err := s.PickCached(ctx, PolicyPrefer, rels); err == nil {
		t.Fatal("a failed cache check picked something")
	}
}

// Paused and Off: nothing new goes to TorBox, and nothing is asked.
func TestPickCachedOnlyWhenOn(t *testing.T) {
	ctx := context.Background()
	s, p, _, set := newService(t)
	rel := []Release{{Key: "x", Hash: strings.Repeat("a", 40)}}
	if _, err := s.PickCached(ctx, PolicyPrefer, rel); !errors.Is(err, ErrOff) {
		t.Fatalf("off: %v", err)
	}
	if _, err := s.Acquire(ctx, rel[0].Hash); !errors.Is(err, ErrOff) {
		t.Fatalf("off acquire: %v", err)
	}
	if s.Policy(ctx, "any") != PolicyNever || !s.KeepLocal(ctx, MediaMovie, 1) || s.TitleServed(ctx, MediaMovie, 1) {
		t.Fatal("off must read as never / keep local / not served")
	}
	if err := s.SetPolicy(ctx, "any", "best"); !errors.Is(err, ErrOff) {
		t.Fatalf("set policy while off: %v", err)
	}
	turnOn(t, s)
	set.m[KeyState] = string(StatePaused)
	before := p.callCount()
	if _, err := s.PickCached(ctx, PolicyPrefer, rel); !errors.Is(err, ErrOff) || p.callCount() != before {
		t.Fatalf("paused: %v, %d calls", err, p.callCount()-before)
	}
	if s.RequestsOn(ctx) {
		t.Fatal("paused must not take requests")
	}
}

// Policies and keep_local are stored and read back; prefer is the default and is stored
// as no row.
func TestPolicyAndKeepLocal(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	turnOn(t, s)
	if got := s.Policy(ctx, "custom:1"); got != PolicyPrefer {
		t.Fatalf("default policy %q", got)
	}
	for _, p := range []string{"best", "never", "prefer"} {
		if err := s.SetPolicy(ctx, "custom:1", p); err != nil {
			t.Fatal(err)
		}
		if got := s.Policy(ctx, "custom:1"); string(got) != p {
			t.Fatalf("set %q, read %q", p, got)
		}
	}
	if err := s.SetPolicy(ctx, "custom:1", "sometimes"); !errors.Is(err, ErrBadPolicy) {
		t.Fatalf("bad policy: %v", err)
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM debrid_policies`).Scan(&n)
	if n != 0 {
		t.Errorf("prefer stored as %d rows, want none", n)
	}
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title) VALUES (7, 7, 'Sintel')`)
	if s.KeepLocal(ctx, MediaMovie, 7) {
		t.Fatal("kept local by default")
	}
	if err := s.SetKeepLocal(ctx, MediaMovie, 7, true); err != nil || !s.KeepLocal(ctx, MediaMovie, 7) {
		t.Fatalf("keep local: %v", err)
	}
	if err := s.SetKeepLocal(ctx, MediaMovie, 7, false); err != nil || s.KeepLocal(ctx, MediaMovie, 7) {
		t.Fatalf("let go: %v", err)
	}
	if err := s.SetKeepLocal(ctx, MediaSeries, 404, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown show: %v", err)
	}
}

// Acquire adds a cached torrent and waits for its files; one already in the account is
// used as it is. An item it added that then can't be used is removed from the account
// through the cleanup queue; one that was already there never is.
func TestAcquireAndDiscard(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	acq, err := f.s.Acquire(ctx, strings.ToUpper(sintelHash))
	if err != nil || !acq.Added || len(acq.Item.Files) != 2 || acq.Item.Hash != sintelHash {
		t.Fatalf("acquire: %+v %v", acq, err)
	}
	// Acquired again before it was linked: the same item, still Arrmada's own add.
	again, err := f.s.Acquire(ctx, sintelHash)
	if err != nil || !again.Added || again.Item.ID != acq.Item.ID || p.adds != 1 {
		t.Fatalf("second acquire should reuse the item as Arrmada's: %+v %v (adds %d)", again, err, p.adds)
	}
	// An item the owner added is used as it is and never removed.
	theirs := strings.Repeat("c", 40)
	p.mu.Lock()
	p.account["77"] = Item{ID: "77", Hash: theirs, Name: "Theirs", State: "cached", Files: []File{{ID: "1", Name: "t.mkv", Size: 9}}}
	p.mu.Unlock()
	own, err := f.s.Acquire(ctx, theirs)
	if err != nil || own.Added || own.Item.ID != "77" {
		t.Fatalf("the owner's item: %+v %v", own, err)
	}
	f.s.Discard(own) // already there: kept
	f.s.WaitCleanup()
	if len(p.deletes()) != 0 {
		t.Fatalf("an item that was already in the account was removed: %v", p.deletes())
	}
	p.mu.Lock()
	delete(p.account, "77")
	p.mu.Unlock()
	f.s.Discard(acq)
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 1 || d[0] != acq.Item.ID {
		t.Fatalf("deletes %v, want %s", d, acq.Item.ID)
	}

	// Files that never show: discarded at once.
	restore := SetFilesWaitForTest(30*time.Millisecond, 5*time.Millisecond)
	defer restore()
	p.noFiles = true
	if _, err := f.s.Acquire(ctx, strings.Repeat("e", 40)); !errors.Is(err, ErrNotCached) {
		t.Fatalf("no files: %v", err)
	}
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 2 {
		t.Fatalf("an added item that never listed its files stayed in the account: %v", d)
	}
}

// Unlink takes back a request's link whose import failed: the link (only that one), the
// row's record, and the TorBox item, through the cleanup queue.
func TestUnlinkUndoesARequestLink(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(f.lib, "movies", "Sintel (2010)", "Sintel (2010).mkv")
	res, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: acq.Item.Files[0]})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Unlink(ctx, UnlinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Target: res.Target, FileID: res.FileID})
	f.s.WaitCleanup()
	if _, err := os.Lstat(lib); !os.IsNotExist(err) {
		t.Fatalf("the link is still there: %v", err)
	}
	var source string
	var fid int64
	_ = f.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid)
	if source != "local" || fid != 0 {
		t.Fatalf("row %s %d", source, fid)
	}
	var files int
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_files`).Scan(&files)
	if files != 0 || len(p.deletes()) != 1 {
		t.Fatalf("files %d, deletes %v", files, p.deletes())
	}

	// A real file put at the path meanwhile is never removed.
	writeFile(t, lib, 5)
	f.s.Unlink(ctx, UnlinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Target: res.Target, FileID: res.FileID})
	if fi, err := os.Lstat(lib); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("a local file was removed: %v", err)
	}
}

// Removing an old link after the row was linked to a new file (an upgrade that renamed)
// forgets the old file only: the row keeps its new record.
func TestForgetLinkKeepsANewerRecord(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	oldLib := filepath.Join(f.lib, "movies", "BBB (2008)", "BBB (2008) 1080p.mp4")
	old, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: oldLib, Item: bbbItem, File: bbbFile})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, f.s.DB, `UPDATE movies SET has_file = 1, movie_file_path = ? WHERE id = 1`, oldLib)
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil {
		t.Fatal(err)
	}
	newLib := filepath.Join(f.lib, "movies", "BBB (2008)", "BBB (2008) 2160p.mkv")
	nw, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: newLib, Item: acq.Item, File: acq.Item.Files[0]})
	if err != nil {
		t.Fatal(err)
	}
	// The movie service recycles the old file: for a link, only the link goes.
	if gone, err := debridpath.RemoveLink(oldLib); !gone || err != nil {
		t.Fatalf("remove old link: %v %v", gone, err)
	}
	f.s.WaitCleanup()
	var source string
	var fid int64
	_ = f.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid)
	if source != "debrid" || fid != nw.FileID {
		t.Fatalf("row %s %d, want debrid %d", source, fid, nw.FileID)
	}
	var n int
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_files WHERE id = ?`, old.FileID).Scan(&n)
	if n != 0 {
		t.Error("the old file wasn't forgotten")
	}
	if d := p.deletes(); len(d) != 1 || d[0] != bbbItem.ID {
		t.Errorf("deletes %v, want the old item", d)
	}
}

// A title check marks the files a similar cached release would serve; the daily sweep
// keeps it while TorBox still has the release, and the title's next check looks again.
func TestEquivalentOnDemand(t *testing.T) {
	ctx := context.Background()
	s, fp, db, _ := newService(t)
	librarySetup(t, db)
	turnOn(t, s)
	calls := 0
	var answer []EquivalentRow
	s.SetEquivalentFinder(func(_ context.Context, _ EquivalentQuery) (EquivalentResult, error) {
		calls++
		return EquivalentResult{Rows: answer, Queries: 1}, nil
	})
	const movieID = 2 // Alien: no recorded torrent, so never exact
	answer = []EquivalentRow{{Kind: RowMovie, ID: movieID, Release: EquivalentRelease{Hash: sintelHash, Title: "Alien.1979.1080p.BluRay.x264-GRP"}}}
	out, err := s.CheckMovie(ctx, movieID)
	if err != nil || calls != 1 {
		t.Fatalf("check: %v, %d searches", err, calls)
	}
	if len(out.Files) != 1 || out.Files[0].State != CacheEquivalent {
		t.Fatalf("state %q, want equivalent", out.Files[0].State)
	}
	// The daily sweep asks TorBox about the recorded release (still cached) and keeps it;
	// it never searches the indexers.
	fp.mu.Lock()
	fp.cached[sintelHash] = Cached{Hash: sintelHash}
	fp.mu.Unlock()
	if _, err := s.Sweep(ctx, Scope{}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("the daily sweep searched the indexers")
	}
	var st string
	_ = db.QueryRow(`SELECT cache_state FROM movies WHERE id = ?`, movieID).Scan(&st)
	if st != CacheEquivalent {
		t.Fatalf("the daily sweep cleared a fresh equivalent: %q", st)
	}
	// A second title check within the pace's gap doesn't search, and says when it can.
	answer = nil
	out, _ = s.CheckMovie(ctx, movieID)
	if calls != 1 || out.EquivNote == "" || out.Files[0].State != CacheEquivalent {
		t.Fatalf("a second check at once searched (%d searches, note %q)", calls, out.EquivNote)
	}
	later := time.Unix(1_800_000_000, 0).Add(time.Hour)
	s.Now = func() time.Time { return later }
	out, _ = s.CheckMovie(ctx, movieID)
	if calls != 2 || out.Files[0].State == CacheEquivalent {
		t.Fatal("the title's own check kept an equivalent it no longer found")
	}
}

// An item Arrmada didn't add (it was in the account when a request found it) is never
// removed from the account: deleting its link forgets its rows and leaves it there. The
// same torrent added again by Arrmada later (a new id) is Arrmada's, and is removed.
func TestUnownedItemIsNeverRemoved(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	p.account["300"] = Item{ID: "300", Hash: sintelHash, Name: "Sintel", State: "cached",
		Files: []File{{ID: "1", Name: "Sintel/Sintel.mkv", Size: 4096}}}
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil || acq.Added || acq.Item.ID != "300" {
		t.Fatalf("acquire: %+v %v", acq, err)
	}
	lib := filepath.Join(f.lib, "movies", "Sintel (2010)", "Sintel (2010).mkv")
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: acq.Item.Files[0], Reused: !acq.Added}); err != nil {
		t.Fatal(err)
	}
	exec(t, f.s.DB, `UPDATE movies SET has_file = 1, movie_file_path = ? WHERE id = 1`, lib)
	f.s.Discard(acq) // a no-op for an item Arrmada didn't add
	if gone, err := debridpath.RemoveLink(lib); !gone || err != nil {
		t.Fatalf("remove: %v %v", gone, err)
	}
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 0 {
		t.Fatalf("an item Arrmada didn't add was removed from the account: %v", d)
	}
	var files int
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_files`).Scan(&files)
	if files != 0 {
		t.Fatalf("its rows weren't forgotten: %d files", files)
	}

	// Gone from the account (purged); Arrmada adds it again: that one is Arrmada's.
	delete(p.account, "300")
	again, err := f.s.Acquire(ctx, sintelHash)
	if err != nil || !again.Added {
		t.Fatalf("re-add: %+v %v", again, err)
	}
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: again.Item, File: again.Item.Files[0], Reused: !again.Added}); err != nil {
		t.Fatal(err)
	}
	if gone, err := debridpath.RemoveLink(lib); !gone || err != nil {
		t.Fatalf("remove: %v %v", gone, err)
	}
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 1 || d[0] != again.Item.ID {
		t.Fatalf("deletes %v, want the re-added %s", d, again.Item.ID)
	}
}

// Unlink of a relink (LinkFile over an earlier TorBox link at the same path) points the
// link back and gives the row its old file again.
func TestUnlinkRestoresARelink(t *testing.T) {
	ctx := context.Background()
	f, _ := newReqFixture(t)
	lib, old := f.movieLink(t)
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: acq.Item.Files[0]})
	if err != nil || !res.Replaced || res.Previous != old.Target || res.PrevFileID != old.FileID {
		t.Fatalf("relink: %+v %v", res, err)
	}
	f.s.Unlink(ctx, UnlinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Target: res.Target, FileID: res.FileID, Previous: res.Previous, PrevFileID: res.PrevFileID})
	f.s.WaitCleanup()
	if got, _ := os.Readlink(lib); got != old.Target {
		t.Fatalf("link -> %q, want it back at %q", got, old.Target)
	}
	var source string
	var fid int64
	_ = f.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid)
	if source != "debrid" || fid != old.FileID {
		t.Fatalf("row %s %d, want debrid %d", source, fid, old.FileID)
	}
}

// After a failed TorBox call the request path leaves TorBox alone for five minutes:
// every grab downloads as before without asking.
func TestOutagePausesRequests(t *testing.T) {
	ctx := context.Background()
	s, p, _, _ := newService(t)
	turnOn(t, s)
	now := time.Unix(1_800_000_000, 0)
	s.Now = func() time.Time { return now }
	rel := []Release{{Key: "x", Hash: strings.Repeat("a", 40)}}
	// A refusal about the item, or the caller giving up, pauses nothing.
	p.cacheErr = errors.New("TorBox answered 400 (BAD_HASH)")
	if _, err := s.PickCached(ctx, PolicyPrefer, rel); err == nil || s.outage() {
		t.Fatalf("a 4xx refusal paused TorBox: %v", err)
	}
	p.cacheErr = unwell{}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.PickCached(cancelled, PolicyPrefer, rel); err == nil || s.outage() {
		t.Fatalf("the caller's own cancellation paused TorBox: %v", err)
	}
	if _, err := s.PickCached(ctx, PolicyPrefer, rel); err == nil || !s.outage() {
		t.Fatal("TorBox not answering didn't pause the request path")
	}
	p.cacheErr = nil
	before := p.callCount()
	if _, err := s.PickCached(ctx, PolicyPrefer, rel); !errors.Is(err, ErrNotAvailable) || p.callCount() != before {
		t.Fatalf("during the pause: %v, %d calls", err, p.callCount()-before)
	}
	if _, err := s.Acquire(ctx, rel[0].Hash); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("acquire during the pause: %v", err)
	}
	now = now.Add(outagePause + time.Second)
	if _, err := s.PickCached(ctx, PolicyPrefer, rel); err != nil || p.callCount() == before {
		t.Fatalf("after the pause: %v", err)
	}
}

// A policy that can't be read is Never; only no saved row is Prefer.
func TestPolicyUnreadableIsNever(t *testing.T) {
	ctx := context.Background()
	s, _, db, _ := newService(t)
	turnOn(t, s)
	exec(t, db, `INSERT INTO debrid_policies (profile, policy) VALUES ('odd', 'sometimes')`)
	if got := s.Policy(ctx, "odd"); got != PolicyNever {
		t.Fatalf("an unknown stored policy read as %q", got)
	}
	exec(t, db, `DROP TABLE debrid_policies`)
	if got := s.Policy(ctx, "custom:1"); got != PolicyNever {
		t.Fatalf("an unreadable policy read as %q", got)
	}
}

// unwell is a provider error that says TorBox itself is unwell (a 5xx, a timeout).
type unwell struct{}

func (unwell) Error() string   { return "TorBox answered 502" }
func (unwell) Transient() bool { return true }

// An item Arrmada didn't add stays the owner's for good: deleting its title forgets its
// rows (the row stays, "forgotten"), and acquiring the hash again reuses it, still not
// Arrmada's, and never removes it. Also when TorBox answers an add with that item, and
// when its row went in the meantime.
func TestUnownedItemStaysTheOwners(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	p.account["300"] = Item{ID: "300", Hash: sintelHash, Name: "Sintel", State: "cached",
		Files: []File{{ID: "1", Name: "Sintel/Sintel.mkv", Size: 4096}}}
	lib := filepath.Join(f.lib, "movies", "Sintel (2010)", "Sintel (2010).mkv")
	cycle := func(label string) {
		t.Helper()
		acq, err := f.s.Acquire(ctx, sintelHash)
		if err != nil || acq.Added || acq.Item.ID != "300" {
			t.Fatalf("%s: acquire %+v %v; want the owner's item, not added", label, acq, err)
		}
		if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: acq.Item.Files[0], Reused: !acq.Added}); err != nil {
			t.Fatalf("%s: link %v", label, err)
		}
		exec(t, f.s.DB, `UPDATE movies SET has_file = 1, movie_file_path = ? WHERE id = 1`, lib)
		var owned int
		_ = f.s.DB.QueryRow(`SELECT owned FROM debrid_items WHERE remote_id = '300'`).Scan(&owned)
		if owned != 0 {
			t.Fatalf("%s: the owner's item recorded as Arrmada's", label)
		}
		f.s.Discard(acq)
		if gone, err := debridpath.RemoveLink(lib); !gone || err != nil {
			t.Fatalf("%s: remove %v %v", label, gone, err)
		}
		f.s.WaitCleanup()
		if d := p.deletes(); len(d) != 0 {
			t.Fatalf("%s: the owner's item was removed: %v", label, d)
		}
		var status string
		_ = f.s.DB.QueryRow(`SELECT status FROM debrid_items WHERE remote_id = '300'`).Scan(&status)
		if status != itemForgotten {
			t.Fatalf("%s: row status %q, want forgotten", label, status)
		}
	}
	cycle("first")
	cycle("again") // a forgotten row isn't "being removed": the listed item is reused

	// The row went meanwhile (as if pruned) and the list shows the item without its hash:
	// TorBox answers the add with the item it has. Listed, so not Arrmada's.
	exec(t, f.s.DB, `DELETE FROM debrid_items`)
	it := p.account["300"]
	it.Hash = ""
	p.account["300"] = it
	p.addID = "300"
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil || acq.Added {
		t.Fatalf("an add answered with a listed item counted as Arrmada's: %+v %v", acq, err)
	}
	// Not listed at all, but recorded once as the owner's: still not Arrmada's.
	exec(t, f.s.DB, `INSERT INTO debrid_items (remote_id, info_hash, status, owned) VALUES ('300', ?, 'forgotten', 0)`, sintelHash)
	delete(p.account, "300")
	acq, err = f.s.Acquire(ctx, sintelHash)
	if err != nil || acq.Added {
		t.Fatalf("an id once recorded as the owner's counted as Arrmada's: %+v %v", acq, err)
	}
	f.s.Discard(acq)
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 0 {
		t.Fatalf("removed: %v", d)
	}

	// Defense in depth: a removal queued for a row of an id ever recorded as the owner's
	// never reaches TorBox.
	exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, status, owned) VALUES (77, '300', 'deleting', 1)`)
	f.s.queueItemDelete(77)
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 0 {
		t.Fatalf("an owned row for the owner's id was removed: %v", d)
	}
	// The Off guard doesn't count forgotten items.
	exec(t, f.s.DB, `DELETE FROM debrid_items WHERE status <> 'forgotten'`)
	if n, err := f.s.servedFiles(ctx); err != nil || n != 0 {
		t.Fatalf("served %d %v; forgotten rows must not block Off", n, err)
	}
}

// Unlink only puts back an earlier file that's still recorded and whose item isn't going
// away; otherwise the row is local and the link removed.
func TestUnlinkDoesntRestoreAGoingItem(t *testing.T) {
	ctx := context.Background()
	f, _ := newReqFixture(t)
	lib, old := f.movieLink(t)
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: acq.Item.Files[0]})
	if err != nil || res.PrevFileID != old.FileID {
		t.Fatalf("relink: %+v %v", res, err)
	}
	exec(t, f.s.DB, `UPDATE debrid_items SET status = 'deleting' WHERE remote_id = ?`, bbbItem.ID)
	f.s.Unlink(ctx, UnlinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Target: res.Target, FileID: res.FileID, Previous: res.Previous, PrevFileID: res.PrevFileID})
	f.s.WaitCleanup()
	if _, err := os.Lstat(lib); !os.IsNotExist(err) {
		t.Fatalf("the link was pointed back at an item that's going away: %v", err)
	}
	var source string
	var fid int64
	_ = f.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid)
	if source != "local" || fid != 0 {
		t.Fatalf("row %s %d, want local", source, fid)
	}
}
