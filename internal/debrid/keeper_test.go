package debrid

import (
	"bytes"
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

// The keeper and turning off (Phase 5), against a fake TorBox account over temp folders.
// Nothing here touches real media.

// keepAccount is a fake TorBox account: what's cached (with files), what's in the account,
// failures to inject, and every add and delete.
type keepAccount struct {
	mu      sync.Mutex
	account map[string]Item
	cached  map[string]Cached
	next    int
	adds    int
	checks  int
	lists   int
	deleted []string
	listErr error
	addErr  error
	chkErr  error
	addID   string // Add answers with this id when set
}

func newKeepAccount() *keepAccount {
	return &keepAccount{account: map[string]Item{}, cached: map[string]Cached{}, next: 700}
}

func (a *keepAccount) Account(context.Context) (Account, error) {
	return Account{Plan: 2, PlanName: "Pro", Paid: true, Slots: 10}, nil
}

func (a *keepAccount) CheckCached(_ context.Context, hashes []string) (map[string]Cached, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.checks++
	if a.chkErr != nil {
		return nil, a.chkErr
	}
	out := map[string]Cached{}
	for _, h := range hashes {
		if c, ok := a.cached[h]; ok {
			out[h] = c
		}
	}
	return out, nil
}

func (a *keepAccount) Add(_ context.Context, magnet string) (Added, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.adds++
	if a.addErr != nil {
		return Added{}, a.addErr
	}
	h := strings.TrimPrefix(magnet, "magnet:?xt=urn:btih:")
	c, ok := a.cached[h]
	if !ok {
		return Added{}, errors.New("not cached")
	}
	a.next++
	id := fmt.Sprint(a.next)
	if a.addID != "" {
		id = a.addID
	}
	it := Item{ID: id, Hash: h, Name: c.Name, State: "cached"}
	for i, f := range c.Files {
		it.Files = append(it.Files, File{ID: fmt.Sprint(i + 1), Name: f.Name, Size: f.Size})
	}
	a.account[id] = it
	return Added{ID: id, Hash: h, Cached: true}, nil
}

func (a *keepAccount) List(context.Context) ([]Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lists++
	if a.listErr != nil {
		return nil, a.listErr
	}
	var out []Item
	for _, it := range a.account {
		out = append(out, it)
	}
	return out, nil
}

func (a *keepAccount) Item(_ context.Context, id string) (Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	it, ok := a.account[id]
	if !ok {
		return Item{}, errors.New("ITEM_NOT_FOUND")
	}
	return it, nil
}

func (a *keepAccount) Files(ctx context.Context, id string) ([]File, error) {
	it, err := a.Item(ctx, id)
	return it.Files, err
}

func (a *keepAccount) Link(context.Context, string, string) (SecretURL, error) {
	return NewSecretURL("https://cdn.example/dl?token=SECRET"), nil
}

func (a *keepAccount) Delete(_ context.Context, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.account, id)
	a.deleted = append(a.deleted, id)
	return nil
}

// purge is TorBox removing an item from the account (30 days unread).
func (a *keepAccount) purge(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.account, id)
}

func (a *keepAccount) has(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.account[id]
	return ok
}

func (a *keepAccount) deletes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.deleted...)
}

func (a *keepAccount) addCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.adds
}

// keepFixture is a service switched On over temp mounts and a library, with a film per
// TorBox item.
type keepFixture struct {
	serveFixture
	a *keepAccount
}

func newKeepFixture(t *testing.T) keepFixture {
	t.Helper()
	f := keepFixture{serveFixture: newServeFixture(t), a: newKeepAccount()}
	f.s.Provider = f.a
	t.Cleanup(func() { f.s.WaitKeeper(); f.s.WaitTurnOff(); f.s.WaitCleanup() })
	return f
}

// served puts title n (film id n) on TorBox: a cached torrent of one video, in the account
// (added by Arrmada unless reused), linked at its library path. It answers the path and
// the torrent id.
func (f keepFixture) served(t *testing.T, n int, reused bool) (string, string) {
	t.Helper()
	hash := strings.Repeat(fmt.Sprintf("%x", n%16), 39) + fmt.Sprintf("%x", n/16%16)
	name := fmt.Sprintf("Title.%d.1080p", n)
	file := CachedFile{Name: name + "/" + name + ".mkv", Size: int64(1000 + n)}
	f.a.mu.Lock()
	f.a.cached[hash] = Cached{Hash: hash, Name: name, Size: file.Size, Files: []CachedFile{file}}
	f.a.next++
	id := fmt.Sprint(f.a.next)
	it := Item{ID: id, Hash: hash, Name: name, State: "cached", Files: []File{{ID: "1", Name: file.Name, Size: file.Size}}}
	f.a.account[id] = it
	f.a.mu.Unlock()
	if n != 1 {
		exec(t, f.s.DB, `INSERT INTO movies (id, tmdb_id, title) VALUES (?, ?, ?)`, n, 1000+n, name)
	}
	lib := filepath.Join(f.lib, "movies", name, name+".mkv")
	if _, err := f.s.LinkFile(context.Background(), LinkRequest{Kind: RowMovie, ID: int64(n), LibraryPath: lib, Item: it, File: it.Files[0], Reused: reused}); err != nil {
		t.Fatal(err)
	}
	exec(t, f.s.DB, `UPDATE movies SET has_file = 1, movie_file_path = ?, monitored = 1 WHERE id = ?`, lib, n)
	return lib, id
}

func (f keepFixture) item(t *testing.T, film int) (remote, status string, owned int) {
	t.Helper()
	if err := f.s.DB.QueryRow(`SELECT i.remote_id, i.status, i.owned FROM movies m JOIN debrid_files df ON df.id = m.debrid_file_id
		JOIN debrid_items i ON i.id = df.item_id WHERE m.id = ?`, film).Scan(&remote, &status, &owned); err != nil {
		t.Fatal(err)
	}
	return
}

// A purged item is added back by its hash, its file matched, its row moved to the new id,
// and its link pointed at the new id in Arrmada's mount. The next run adds nothing.
func TestKeeperReaddsAPurgedItem(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	lib, old := f.served(t, 1, false)
	_, other := f.served(t, 2, false)
	f.a.purge(old)
	rep, err := f.s.Keep(ctx)
	if err != nil || rep.Readded != 1 || rep.Missing != 1 || rep.Items != 2 {
		t.Fatalf("keep: %+v %v", rep, err)
	}
	remote, status, owned := f.item(t, 1)
	if remote == old || remote == "" || status != itemOK || owned != 1 || !f.a.has(remote) {
		t.Fatalf("item after the re-add: %s %s owned=%d", remote, status, owned)
	}
	want := filepath.Join(f.roots.Arrmada, remote, "Title.1.1080p", "Title.1.1080p.mkv")
	if got, _ := os.Readlink(lib); got != want {
		t.Fatalf("link -> %s, want %s", got, want)
	}
	if r2, _, _ := f.item(t, 2); r2 != other {
		t.Errorf("an item still in the account changed: %s", r2)
	}
	files, err := f.s.DAVFiles(ctx)
	if err != nil || len(files) != 2 {
		t.Fatalf("dav: %+v %v", files, err)
	}
	adds := f.a.addCount()
	if rep, err := f.s.Keep(ctx); err != nil || rep.Readded != 0 || f.a.addCount() != adds {
		t.Fatalf("second run added again: %+v %v", rep, err)
	}
	if k := f.s.LastKeeper(ctx); k == nil || k.Total != 1 {
		t.Errorf("last run: %+v", k)
	}
	if len(f.a.deletes()) != 0 {
		t.Errorf("the keeper removed items: %v", f.a.deletes())
	}
}

// An item that wasn't Arrmada's (the owner's, reused by a request), once purged and added
// back by Arrmada, is Arrmada's under its new id. One the owner adds back themselves stays
// theirs.
func TestKeeperOwnership(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	_, old := f.served(t, 1, true)
	if _, _, owned := f.item(t, 1); owned != 0 {
		t.Fatal("a reused item was recorded as Arrmada's")
	}
	f.a.purge(old)
	if rep, err := f.s.Keep(ctx); err != nil || rep.Readded != 1 {
		t.Fatalf("keep: %+v %v", rep, err)
	}
	if remote, _, owned := f.item(t, 1); remote == old || owned != 1 {
		t.Fatalf("re-added by Arrmada: %s owned=%d, want a new id owned", remote, owned)
	}

	// The owner adds film 2's torrent back under a new id before the keeper runs.
	_, id2 := f.served(t, 2, false)
	f.a.mu.Lock()
	it := f.a.account[id2]
	delete(f.a.account, id2)
	it.ID = "999"
	f.a.account["999"] = it
	f.a.mu.Unlock()
	adds := f.a.addCount()
	rep, err := f.s.Keep(ctx)
	if err != nil || rep.Found != 1 || f.a.addCount() != adds {
		t.Fatalf("keep: %+v %v (adds %d -> %d)", rep, err, adds, f.a.addCount())
	}
	if remote, status, owned := f.item(t, 2); remote != "999" || status != itemOK || owned != 0 {
		t.Fatalf("found under the owner's id: %s %s owned=%d", remote, status, owned)
	}
	// Dropping film 2's link never removes the owner's item.
	lib2 := filepath.Join(f.lib, "movies", "Title.2.1080p", "Title.2.1080p.mkv")
	if ok, err := debridpath.RemoveLink(lib2); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.s.WaitCleanup()
	if !f.a.has("999") {
		t.Fatal("the owner's item was removed")
	}
}

// No longer cached: the item is unavailable, its film wanted (not marked to come back, so
// TorBox may serve it again), its dangling link left in place, and it isn't tried again.
func TestKeeperLostItem(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	lib, old := f.served(t, 1, false)
	local := filepath.Join(f.lib, "movies", "Local (2001)", "Local (2001).mkv")
	writeFile(t, local, 5000)
	before, _ := os.ReadFile(local)
	f.a.purge(old)
	f.a.mu.Lock()
	delete(f.a.cached, strings.Repeat("1", 39)+"0")
	f.a.mu.Unlock()
	rep, err := f.s.Keep(ctx)
	if err != nil || rep.Lost != 1 || rep.Readded != 0 {
		t.Fatalf("keep: %+v %v", rep, err)
	}
	if _, status, _ := f.item(t, 1); status != itemLost {
		t.Fatalf("status %s, want lost", status)
	}
	if !debridpath.IsLink(lib) || !debridpath.Missing(lib) {
		t.Fatal("the dangling link should stay until a replacement arrives")
	}
	if !f.s.BringingBack(ctx, RowMovie, 1) || f.s.BringBackMarked(ctx, RowMovie, 1) {
		t.Fatal("a lost film should be wanted, without being marked to skip TorBox")
	}
	if ids, _ := f.s.BringBackTitles(ctx, MediaMovie); !ids[1] {
		t.Fatal("the movie sweep should visit a lost film")
	}
	var paced int
	_ = f.s.DB.QueryRow(`SELECT search_paced FROM movies WHERE id = 1`).Scan(&paced)
	if paced != 1 {
		t.Error("a lost film should be searched in its turn (search_paced)")
	}
	un := f.s.Status(ctx).Unavailable
	if len(un) != 1 || un[0].Reason != reasonNotCached || un[0].Files != 1 {
		t.Fatalf("unavailable: %+v", un)
	}
	// A dangling link isn't a deletion: Stat says ErrMissing, never "not exist".
	if _, err := debridpath.Stat(lib); !errors.Is(err, debridpath.ErrMissing) {
		t.Fatalf("stat: %v", err)
	}
	f.s.WaitKeeper() // the dangling link above started a run of its own
	checks, adds := f.a.checks, f.a.addCount()
	if rep, err := f.s.Keep(ctx); err != nil || rep.Lost != 0 || f.a.checks != checks || f.a.addCount() != adds {
		t.Fatalf("a lost item was tried again: %+v %v", rep, err)
	}
	if after, _ := os.ReadFile(local); !bytes.Equal(before, after) {
		t.Fatal("a local file changed")
	}
	// It comes back if it shows up in the account again (the owner added it).
	f.a.mu.Lock()
	h := strings.Repeat("1", 39) + "0"
	f.a.account["555"] = Item{ID: "555", Hash: h, Name: "Title.1.1080p", State: "cached", Files: []File{{ID: "1", Name: "Title.1.1080p/Title.1.1080p.mkv", Size: 1001}}}
	f.a.mu.Unlock()
	if rep, err := f.s.Keep(ctx); err != nil || rep.Found != 1 {
		t.Fatalf("found again: %+v %v", rep, err)
	}
	if remote, status, owned := f.item(t, 1); remote != "555" || status != itemOK || owned != 0 {
		t.Fatalf("after it came back: %s %s %d", remote, status, owned)
	}
	if f.s.BringingBack(ctx, RowMovie, 1) {
		t.Error("a film whose item is back is still wanted")
	}
}

// A failed or partial listing never counts anything as gone; a failing add is retried and
// called unavailable after keeperMaxAttempts; an item with no hash is unavailable at once.
func TestKeeperFailures(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	_, old := f.served(t, 1, false)
	_, noHash := f.served(t, 2, false)
	exec(t, f.s.DB, `UPDATE debrid_items SET info_hash = '' WHERE remote_id = ?`, noHash)
	f.a.purge(old)
	f.a.purge(noHash)

	f.a.listErr = errors.New("TorBox answered 502")
	rep, err := f.s.Keep(ctx)
	if err != nil || rep.Missing != 0 || rep.Error == "" || f.a.addCount() != 0 {
		t.Fatalf("failed listing: %+v %v", rep, err)
	}
	if _, status, _ := f.item(t, 1); status != itemOK {
		t.Fatalf("a failed listing changed the status: %s", status)
	}
	f.a.listErr = nil

	f.a.addErr = errors.New("TorBox answered 500")
	for i := 1; i <= keeperMaxAttempts; i++ {
		rep, err := f.s.Keep(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, status, _ := f.item(t, 1)
		if i < keeperMaxAttempts && (status != itemMissing || rep.Waiting != 1) {
			t.Fatalf("try %d: %s %+v", i, status, rep)
		}
		if i == keeperMaxAttempts && status != itemLost {
			t.Fatalf("after %d failed adds: %s", i, status)
		}
	}
	if _, status, _ := f.item(t, 2); status != itemLost {
		t.Fatalf("no hash: %s, want lost", status)
	}
	var reasons []string
	for _, u := range f.s.UnavailableItems(ctx) {
		reasons = append(reasons, u.Reason)
	}
	if len(reasons) != 2 || !strings.Contains(strings.Join(reasons, "|"), "no torrent hash") || !strings.Contains(strings.Join(reasons, "|"), "failed 3 times") {
		t.Fatalf("reasons: %v", reasons)
	}
	if len(f.a.deletes()) != 0 {
		t.Errorf("failures removed items: %v", f.a.deletes())
	}
}

// At most KeeperPerRun items are added back per run; the rest wait for the next one.
func TestKeeperPacesReadds(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	n := KeeperPerRun + 3
	for i := 1; i <= n; i++ {
		_, id := f.served(t, i, false)
		f.a.purge(id)
	}
	rep, err := f.s.Keep(ctx)
	if err != nil || rep.Readded != KeeperPerRun || rep.Waiting != 3 {
		t.Fatalf("first run: %+v %v", rep, err)
	}
	rep, err = f.s.Keep(ctx)
	if err != nil || rep.Readded != 3 || rep.Waiting != 0 {
		t.Fatalf("second run: %+v %v", rep, err)
	}
	if k := f.s.LastKeeper(ctx); k.Total != n {
		t.Errorf("total %d, want %d", k.Total, n)
	}
}

// Paused, the keeper still runs; Off, nothing does (and no call is made).
func TestKeeperFollowsTheSwitch(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	_, old := f.served(t, 1, false)
	f.a.purge(old)
	if _, err := f.s.SetState(ctx, StatePaused); err != nil {
		t.Fatal(err)
	}
	if rep, err := f.s.Keep(ctx); err != nil || rep.Readded != 1 {
		t.Fatalf("paused: %+v %v", rep, err)
	}
	// Off needs nothing served: drop the link first (as turning off would).
	lib := filepath.Join(f.lib, "movies", "Title.1.1080p", "Title.1.1080p.mkv")
	if _, err := debridpath.RemoveLink(lib); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup()
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	lists := f.a.lists
	if _, err := f.s.Keep(ctx); !errors.Is(err, ErrOff) || f.a.lists != lists {
		t.Fatalf("off: %v, lists %d -> %d", err, lists, f.a.lists)
	}
	f.s.KickKeeper()
	f.s.WaitKeeper()
	if f.a.lists != lists {
		t.Fatal("a kick while Off called TorBox")
	}
}

// The keeper task exists exactly while On or Paused, beside the repoint task.
func TestKeeperTaskFollowsTheSwitch(t *testing.T) {
	ctx := context.Background()
	s, fp, _, _ := newService(t)
	s.Provider = &serveProvider{fakeProvider: fp}
	t.Cleanup(func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil); debridpath.SetMissingHook(nil) })
	fsch := &fakeSched{}
	s.AttachServing(ctx, fsch)
	turnOn(t, s)
	if _, ok := fsch.live[KeeperTask]; !ok {
		t.Fatal("On: no keeper task")
	}
	if err := fsch.live[KeeperTask](ctx); err != nil {
		t.Fatalf("a keeper run with nothing served: %v", err)
	}
	if _, err := s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	if len(fsch.live) != 0 {
		t.Fatalf("Off: tasks left %v", fsch.live)
	}
}

// A dangling debrid link found by any Stat starts the keeper (at most once per gap).
func TestDanglingLinkKicksTheKeeper(t *testing.T) {
	f := newKeepFixture(t)
	lib, old := f.served(t, 1, false)
	f.a.purge(old)
	if _, err := debridpath.Stat(lib); !errors.Is(err, debridpath.ErrMissing) {
		t.Fatalf("stat: %v", err)
	}
	f.s.WaitKeeper()
	deadline := time.Now().Add(5 * time.Second)
	for f.a.addCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.a.addCount() != 1 {
		t.Fatalf("the keeper didn't run after a dangling link: adds %d", f.a.addCount())
	}
}

// A run that stopped between recording a re-add and pointing its link fixes the link on
// the next run.
func TestKeeperFixesStaleLinks(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	lib, old := f.served(t, 1, false)
	// The record moved to 801, the link still names the old id.
	f.a.mu.Lock()
	it := f.a.account[old]
	delete(f.a.account, old)
	it.ID = "801"
	f.a.account["801"] = it
	f.a.mu.Unlock()
	exec(t, f.s.DB, `UPDATE debrid_items SET remote_id = '801' WHERE remote_id = ?`, old)
	if _, err := f.s.Keep(ctx); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(f.roots.Arrmada, "801", "Title.1.1080p", "Title.1.1080p.mkv")
	if got, _ := os.Readlink(lib); got != want {
		t.Fatalf("link -> %s, want %s", got, want)
	}
}
