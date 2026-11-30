package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Phase 5 review fixes.

// staleAccount answers an add of a hash already in the account with that item's id, as
// TorBox does. On the first add, the owner adds film 2's hash on torbox.app (item "555"),
// after the keeper's listing.
type staleAccount struct {
	*keepAccount
	ownerHash string
	fired     bool
}

func (a *staleAccount) Add(ctx context.Context, magnet string) (Added, error) {
	h := strings.TrimPrefix(magnet, "magnet:?xt=urn:btih:")
	a.mu.Lock()
	if !a.fired {
		a.fired = true
		c := a.cached[a.ownerHash]
		it := Item{ID: "555", Hash: a.ownerHash, Name: c.Name, State: "cached"}
		for i, f := range c.Files {
			it.Files = append(it.Files, File{ID: fmt.Sprint(i + 1), Name: f.Name, Size: f.Size})
		}
		a.account["555"] = it
	}
	for id, it := range a.account {
		if it.Hash == h {
			a.adds++
			a.mu.Unlock()
			return Added{ID: id, Hash: h, Cached: true}, nil
		}
	}
	a.mu.Unlock()
	return a.keepAccount.Add(ctx, magnet)
}

func filmHash(n int) string {
	return strings.Repeat(fmt.Sprintf("%x", n%16), 39) + fmt.Sprintf("%x", n/16%16)
}

// The keeper lists the account again right before each add: an item the owner added
// since the run's listing is adopted as theirs, never claimed (and so never removed).
func TestKeeperNeverClaimsAnItemAddedSinceItsListing(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	_, old1 := f.served(t, 1, false)
	lib2, old2 := f.served(t, 2, false)
	f.s.Provider = &staleAccount{keepAccount: f.a, ownerHash: filmHash(2)}
	f.a.purge(old1)
	f.a.purge(old2)
	if _, err := f.s.Keep(ctx); err != nil {
		t.Fatal(err)
	}
	if remote, status, owned := f.item(t, 2); remote != "555" || status != itemOK || owned != 0 {
		t.Fatalf("film 2: %s %s owned=%d; want the owner's 555, not Arrmada's", remote, status, owned)
	}
	if _, _, owned := f.item(t, 1); owned != 1 {
		t.Fatal("film 1's own re-add should be Arrmada's")
	}
	if ok, err := debridpath.RemoveLink(lib2); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.s.WaitCleanup()
	if !f.a.has("555") {
		t.Fatalf("the owner's item was removed: %v", f.a.deletes())
	}
}

// slowCheck holds the keeper in its cache check until released.
type slowCheck struct {
	*keepAccount
	entered, release chan struct{}
	once             bool
}

func (a *slowCheck) CheckCached(ctx context.Context, h []string) (map[string]Cached, error) {
	if !a.once {
		a.once = true
		close(a.entered)
		<-a.release
	}
	return a.keepAccount.CheckCached(ctx, h)
}

// A keeper run going when TorBox is dropped on the way to Off adds nothing, and Off waits
// for it to end (the next sweep reaches it).
func TestKeeperAddsNothingAfterOff(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	sch := &fakeSched{}
	f.s.AttachServing(ctx, sch)
	f.s.SetDropRecorder(sqlRecorder(t, f))
	_, old := f.served(t, 1, false)
	sc := &slowCheck{keepAccount: f.a, entered: make(chan struct{}), release: make(chan struct{})}
	f.s.Provider = sc
	f.a.purge(old)
	done := make(chan struct{})
	go func() { _, _ = f.s.Keep(ctx); close(done) }()
	<-sc.entered
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	f.s.WaitCleanup()
	if f.s.State(ctx) == StateOff {
		t.Fatal("Off was written while a keeper run was going")
	}
	adds := f.a.addCount()
	close(sc.release)
	<-done
	f.s.ContinueTurnOff(ctx)
	f.s.WaitCleanup()
	if f.a.addCount() != adds {
		t.Fatal("the keeper added to TorBox while the files were being dropped")
	}
	offLikeMain(t, f, sch)
}

// A plain Off stops a keeper run in flight first (its context is cancelled), and nothing
// is called after Off.
func TestPlainOffStopsTheKeeper(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	lib, _ := f.served(t, 1, false)
	sc := &slowCheck{keepAccount: f.a, entered: make(chan struct{}), release: make(chan struct{})}
	f.s.Provider = sc
	// Film 2 is in use and purged, so the run reaches its cache check.
	_, old2 := f.served(t, 2, false)
	f.a.purge(old2)
	done := make(chan struct{})
	go func() { _, _ = f.s.Keep(ctx); close(done) }()
	<-sc.entered
	off := make(chan error, 1)
	go func() { _, err := f.s.SetState(ctx, StateOff); off <- err }()
	// Wait until Off has cancelled the run (it then waits for the run to end).
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.s.keepCtxMu.Lock()
		c := f.s.keepCtx
		f.s.keepCtxMu.Unlock()
		if c != nil && c.Err() != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Off never cancelled the keeper run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(sc.release)
	<-done
	if err := <-off; !errors.Is(err, ErrHasServing) {
		t.Fatalf("Off with films served: %v", err)
	}
	if f.a.addCount() != 0 {
		t.Fatal("the keeper added after Off began")
	}
	_ = lib
}

// Bring back marks every pass: a row served after turning off began (a request or Delete
// (Locally) in flight) is marked too, so turning off can finish by itself.
func TestBringBackMarksLateRows(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	sch := &fakeSched{}
	f.s.AttachServing(ctx, sch)
	f.served(t, 1, false)
	if err := f.s.BeginTurnOff(ctx, TurnOffBringBack); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	f.served(t, 2, false) // lands after the marks
	var paced int
	exec(t, f.s.DB, `UPDATE movies SET search_paced = 0 WHERE id = 1`) // film 1 was searched since
	f.s.ContinueTurnOff(ctx)
	if !f.s.BringBackMarked(ctx, RowMovie, 2) {
		t.Fatal("a row served after the first marks was never marked")
	}
	_ = f.s.DB.QueryRow(`SELECT search_paced FROM movies WHERE id = 1`).Scan(&paced)
	if paced != 0 {
		t.Error("a title already searched was queued again")
	}
	_ = f.s.DB.QueryRow(`SELECT search_paced FROM movies WHERE id = 2`).Scan(&paced)
	if paced != 1 {
		t.Error("the late title isn't searched in its turn")
	}
}

// A drop step that keeps failing is listed with its error in plain words, and retried: an
// unmounted library (the library folder itself gone) isn't read as files gone.
func TestDropStuckOnAMissingLibrary(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	sch := &fakeSched{}
	f.s.AttachServing(ctx, sch)
	f.s.SetDropRecorder(sqlRecorder(t, f))
	root := filepath.Join(f.lib, "movies")
	f.s.Protected = func(context.Context) []string { return []string{root} }
	lib, _ := f.served(t, 1, false)
	away := root + ".unmounted"
	if err := os.Rename(root, away); err != nil {
		t.Fatal(err)
	}
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	var src string
	var hasFile int
	_ = f.s.DB.QueryRow(`SELECT source, has_file FROM movies WHERE id = 1`).Scan(&src, &hasFile)
	if src != "debrid" || hasFile != 1 {
		t.Fatalf("a film on an unmounted library was dropped: %s %d", src, hasFile)
	}
	p := f.s.TurnOffProgress(ctx)
	if p == nil || len(p.Stuck) != 1 || p.Stuck[0].Path != lib || !strings.Contains(p.Stuck[0].Error, "mounted") {
		t.Fatalf("progress: %+v", p)
	}
	// The admin mounts it again; the next sweep finishes.
	if err := os.Rename(away, root); err != nil {
		t.Fatal(err)
	}
	f.s.ContinueTurnOff(ctx)
	offLikeMain(t, f, sch)
}

// An unfinished Delete (Locally) whose original can't be found, with another file at its
// path, is listed as forgettable; forgetting it clears the record only, never a file. One
// whose original is beside its path can't be forgotten (it settles by itself).
func TestForgetUnfinishedDelete(t *testing.T) {
	ctx := context.Background()
	o := newOffFixture(t, synthetic(4096, 90))
	other := synthetic(5000, 90)
	writeBytes(t, o.lib, other)
	dir, base := filepath.Dir(o.lib), filepath.Base(o.lib)
	e := journalEntry{Path: o.lib, Aside: filepath.Join(dir, ".arrmada-offload-1-"+base), Size: int64(len(o.bytes)), Rows: []RowRef{{Kind: RowMovie, ID: 1}}}
	if err := o.s.journal(ctx, &e); err != nil {
		t.Fatal(err)
	}
	o.s.RecoverOffloads(ctx)
	un := o.s.UnfinishedDeletes(ctx)
	if len(un) != 1 || !un[0].Forgettable || !strings.Contains(un[0].Error, "can't be found") {
		t.Fatalf("unfinished: %+v", un)
	}
	if st := o.s.Status(ctx); len(st.UnfinishedDeletes) != 1 {
		t.Fatalf("the card doesn't list it: %+v", st.UnfinishedDeletes)
	}
	if err := o.s.ForgetUnfinishedDelete(ctx, "/elsewhere/x.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown path: %v", err)
	}
	if err := o.s.ForgetUnfinishedDelete(ctx, o.lib); err != nil {
		t.Fatal(err)
	}
	if o.s.offloadsPending(ctx) {
		t.Fatal("the record stayed")
	}
	if got, _ := os.ReadFile(o.lib); !bytes.Equal(got, other) {
		t.Fatal("forgetting touched the file at the path")
	}

	// The original beside the path: not forgettable.
	aside := filepath.Join(dir, ".arrmada-offload-2-"+base)
	writeBytes(t, aside, o.bytes)
	e2 := journalEntry{Path: o.lib, Aside: aside, Size: int64(len(o.bytes)), Rows: []RowRef{{Kind: RowMovie, ID: 1}}}
	if err := o.s.journal(ctx, &e2); err != nil {
		t.Fatal(err)
	}
	if err := o.s.ForgetUnfinishedDelete(ctx, o.lib); !errors.Is(err, ErrNotForgettable) {
		t.Fatalf("an unfinished delete whose original is beside it: %v", err)
	}
	if got, _ := os.ReadFile(aside); !bytes.Equal(got, o.bytes) {
		t.Fatal("the original changed")
	}
}

// The switch's moves are serialized: a turn-off found with the switch On is Paused again,
// and BeginTurnOff never turns an Off back into Paused.
func TestTurnOffStateMachine(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	f.s.SetDropRecorder(func(context.Context, DropRow) error { return errors.New("not yet") })
	f.served(t, 1, false)
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	// A crash or race left it On with the turn-off recorded.
	if err := f.s.Settings.Set(ctx, KeyState, string(StateOn)); err != nil {
		t.Fatal(err)
	}
	f.s.ContinueTurnOff(ctx)
	if f.s.State(ctx) != StatePaused {
		t.Fatalf("state %s, want paused while turning off", f.s.State(ctx))
	}
	// Off reached meanwhile: BeginTurnOff refuses rather than pausing it again.
	if err := f.s.Settings.Set(ctx, KeyState, string(StateOff)); err != nil {
		t.Fatal(err)
	}
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); !errors.Is(err, ErrOff) || f.s.State(ctx) != StateOff {
		t.Fatalf("BeginTurnOff after Off: %v, state %s", err, f.s.State(ctx))
	}
}

// Off with nothing to do writes nothing; any move to Off clears the keeper's notes.
func TestOffWritesNothingAndClearsKeeperNotes(t *testing.T) {
	ctx := context.Background()
	s, _, _, set := newService(t)
	if _, err := s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{keyTurnOff, keyKeeperItems, keyKeeper, KeyState} {
		if _, ok := set.m[k]; ok {
			t.Errorf("Off -> Off wrote %s", k)
		}
	}
	turnOn(t, s)
	set.m[keyKeeperItems] = `{"1":{"attempts":2}}`
	set.m[keyKeeper] = `{"at":1}`
	if _, err := s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	if set.m[keyKeeperItems] != "" || set.m[keyKeeper] != "" {
		t.Fatal("a plain Off left the keeper's notes")
	}
}
