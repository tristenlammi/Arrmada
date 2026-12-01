package debrid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Final review fixes.

// A folder that can't be read is "don't know", never "the original is nowhere": the
// unfinished delete isn't forgettable and recovery doesn't settle on a guess.
func TestUnreadableFolderIsNotForgettable(t *testing.T) {
	ctx := context.Background()
	o := newOffFixture(t, synthetic(4096, 90))
	writeBytes(t, o.lib, synthetic(5000, 90)) // another file at the path
	dir, base := filepath.Dir(o.lib), filepath.Base(o.lib)
	e := journalEntry{Path: o.lib, Aside: filepath.Join(dir, ".arrmada-offload-1-"+base), Size: int64(len(o.bytes)), Rows: []RowRef{{Kind: RowMovie, ID: 1}}}
	if err := o.s.journal(ctx, &e); err != nil {
		t.Fatal(err)
	}
	restore := debridpath.SetReadDirFaultForTest(errors.New("input/output error"))
	o.s.RecoverOffloads(ctx)
	if !o.s.offloadsPending(ctx) {
		t.Fatal("recovery settled an entry it couldn't look at")
	}
	un := o.s.UnfinishedDeletes(ctx)
	if len(un) != 1 || un[0].Forgettable || !strings.Contains(un[0].Error, "couldn't look") {
		t.Fatalf("unfinished: %+v", un)
	}
	if err := o.s.ForgetUnfinishedDelete(ctx, o.lib); !errors.Is(err, ErrNotForgettable) {
		t.Fatalf("forget while the folder can't be read: %v", err)
	}
	restore()
	if un := o.s.UnfinishedDeletes(ctx); len(un) != 1 || !un[0].Forgettable {
		t.Fatalf("readable again: %+v", un)
	}
}

// A mark a pass left before pacing its title (a crash, a failed update) is paced by the
// next pass.
func TestBringBackPacesAPendingMark(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	f.served(t, 1, false)
	if err := f.s.BeginTurnOff(ctx, TurnOffBringBack); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	// Film 2: marked by a pass that stopped before pacing it.
	f.served(t, 2, false)
	exec(t, f.s.DB, `INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at) VALUES ('movie', 2, 'movie', 2, ?)`, markPacePending)
	exec(t, f.s.DB, `UPDATE movies SET search_paced = 0 WHERE id IN (1, 2)`)
	f.s.ContinueTurnOff(ctx)
	var p1, p2, pending int
	_ = f.s.DB.QueryRow(`SELECT search_paced FROM movies WHERE id = 1`).Scan(&p1)
	_ = f.s.DB.QueryRow(`SELECT search_paced FROM movies WHERE id = 2`).Scan(&p2)
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_bring_back WHERE added_at = ?`, markPacePending).Scan(&pending)
	if p2 != 1 || p1 != 0 || pending != 0 {
		t.Fatalf("paced: film 1 %d (want 0, searched already), film 2 %d (want 1); pending marks %d", p1, p2, pending)
	}
}

// An unmounted share shows as an empty mount point, or the title's folder missing: a
// missing file there isn't dropped.
func TestDropStuckOnAnEmptyMountPoint(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	sch := &fakeSched{}
	f.s.AttachServing(ctx, sch)
	f.s.SetDropRecorder(sqlRecorder(t, f))
	root := filepath.Join(f.lib, "movies")
	f.s.Protected = func(context.Context) []string { return []string{root} }
	lib, _ := f.served(t, 1, false)
	writeFile(t, filepath.Join(root, "Other (2001)", "Other (2001).mkv"), 10)
	stuck := func(what string) {
		t.Helper()
		if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
			t.Fatal(err)
		}
		f.s.WaitTurnOff()
		var src string
		_ = f.s.DB.QueryRow(`SELECT source FROM movies WHERE id = 1`).Scan(&src)
		if src != "debrid" {
			t.Fatalf("%s: the film was dropped", what)
		}
		if p := f.s.TurnOffProgress(ctx); p == nil || len(p.Stuck) != 1 || p.Stuck[0].Path != lib {
			t.Fatalf("%s: progress %+v", what, p)
		}
	}
	// The title's folder is gone (the rest of the library is there).
	title := filepath.Dir(lib)
	if err := os.Rename(title, title+".away"); err != nil {
		t.Fatal(err)
	}
	stuck("title folder missing")
	if err := os.Rename(title+".away", title); err != nil {
		t.Fatal(err)
	}
	// The whole share unmounted: an empty mount point.
	if err := os.Rename(root, root+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	stuck("empty mount point")
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root+".away", root); err != nil {
		t.Fatal(err)
	}
	f.s.ContinueTurnOff(ctx)
	offLikeMain(t, f, sch)
}

// The fresh listing skips an item Arrmada is removing (it may vanish any moment): the
// keeper adds the hash again instead of moving files onto it.
func TestKeeperSkipsAnItemBeingRemoved(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	_, old := f.served(t, 1, false)
	f.a.purge(old)
	h := filmHash(1)
	f.a.mu.Lock()
	f.a.account["888"] = Item{ID: "888", Hash: h, Name: "Title.1.1080p", State: "cached", Files: []File{{ID: "1", Name: "Title.1.1080p/Title.1.1080p.mkv", Size: 1001}}}
	f.a.mu.Unlock()
	exec(t, f.s.DB, `INSERT INTO debrid_items (provider, remote_id, info_hash, name, status, owned) VALUES ('torbox', '888', ?, 'Title.1.1080p', ?, 1)`, h, itemDeleting)
	rep, err := f.s.Keep(ctx)
	if err != nil || rep.Readded != 1 {
		t.Fatalf("keep: %+v %v", rep, err)
	}
	if remote, status, owned := f.item(t, 1); remote == "888" || remote == old || status != itemOK || owned != 1 {
		t.Fatalf("film 1: %s %s owned=%d; want a new item of Arrmada's", remote, status, owned)
	}
}

// Going Off makes the keeper's context before cancelling it, so a run that took the lock
// but hasn't tied itself to the context yet still stops.
func TestStopKeeperCancelsAContextItMakes(t *testing.T) {
	s, _, _, _ := newService(t)
	release := s.stopKeeper()
	s.keepCtxMu.Lock()
	c := s.keepCtx
	s.keepCtxMu.Unlock()
	if c == nil || c.Err() == nil {
		t.Fatal("no cancelled keeper context while Off is being written")
	}
	release()
}
