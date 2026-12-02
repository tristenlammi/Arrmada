package debrid

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Phase 3 review, round 3.

// A link Arrmada had no record of (a library from another tool, a row made local while
// its link stayed) that a request linked over is pointed back when the request's import
// fails: never deleted.
func TestUnlinkRestoresAnUnrecordedLink(t *testing.T) {
	ctx := context.Background()
	f, _ := newReqFixture(t)
	lib := filepath.Join(f.lib, "movies", "Sintel (2010)", "Sintel (2010).mkv")
	theirs := filepath.Join(f.roots.TorBox, "Sintel", "Sintel.mkv")
	writeFile(t, theirs, 4096)
	if err := os.MkdirAll(filepath.Dir(lib), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(theirs, lib); err != nil {
		t.Fatal(err)
	}
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: acq.Item.Files[0]})
	if err != nil || res.Previous != theirs || res.PrevFileID != 0 {
		t.Fatalf("link over the unrecorded link: %+v %v", res, err)
	}
	f.s.Unlink(ctx, UnlinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Target: res.Target, FileID: res.FileID, Previous: res.Previous, PrevFileID: res.PrevFileID})
	f.s.WaitCleanup()
	if got, err := os.Readlink(lib); err != nil || got != theirs {
		t.Fatalf("library entry -> %q (%v), want the unrecorded link back at %q", got, err, theirs)
	}
	var source string
	_ = f.s.DB.QueryRow(`SELECT source FROM movies WHERE id = 1`).Scan(&source)
	if source != "local" {
		t.Errorf("row %s, want local as it was", source)
	}
}

// A record Unlink can't read (anything but "no such row") leaves the link and the row as
// they are: nothing is made local or removed on a guess.
func TestUnlinkUnreadableLeavesItAlone(t *testing.T) {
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
	exec(t, f.s.DB, `ALTER TABLE debrid_files RENAME TO debrid_files_gone`)
	f.s.Unlink(ctx, UnlinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Target: res.Target, FileID: res.FileID, Previous: res.Previous, PrevFileID: res.PrevFileID})
	exec(t, f.s.DB, `ALTER TABLE debrid_files_gone RENAME TO debrid_files`)
	if got, err := os.Readlink(lib); err != nil || got != res.Target {
		t.Fatalf("link -> %q (%v), want it left at %q", got, err, res.Target)
	}
	var source string
	var fid int64
	_ = f.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid)
	if source != "debrid" || fid != res.FileID {
		t.Errorf("row %s %d, want it left as it was", source, fid)
	}
}

// Acquire's own deadline running out right after the add can't make the new item read as
// someone else's: it's discarded as Arrmada's, and nothing is ever recorded unowned.
func TestAcquireDeadlineAfterAddDiscards(t *testing.T) {
	f, p := newReqFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	p.onAdd = cancel
	if _, err := f.s.Acquire(ctx, sintelHash); err == nil {
		t.Fatal("acquire after the caller gave up succeeded")
	}
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 1 {
		t.Fatalf("deletes %v: the item added just before the deadline stayed in the account", d)
	}
	var unowned int
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_items WHERE owned = 0`).Scan(&unowned)
	if unowned != 0 {
		t.Errorf("%d items recorded as not Arrmada's", unowned)
	}
}

// Arrmada removes an item only by the id TorBox gave its own add. An add whose answer was
// lost proves nothing: the item it may have added is left in the account as the owner's
// (a leak, never a removal), the next Acquire of the hash reuses it as someone else's, and
// no sweep ever matches it by hash.
func TestAddWithLostAnswerLeaksNeverRemoves(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	p.lostAnswer = true
	if _, err := f.s.Acquire(ctx, sintelHash); err == nil {
		t.Fatal("the add's error wasn't returned")
	}
	p.lostAnswer = false
	f.s.endOutage() // TorBox not answering paused requests for a while
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil || acq.Added || p.adds != 1 {
		t.Fatalf("second acquire: %+v %v (adds %d); want the listed item, as the owner's", acq, err, p.adds)
	}
	f.s.Discard(acq)
	exec(t, f.s.DB, `UPDATE debrid_items SET added_at = 0`)
	f.s.sweepAdding(ctx)
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 0 {
		t.Fatalf("deletes %v: an item Arrmada can't prove it added was removed", d)
	}
}

// The reviewers' case: an add refused with nothing added, then a real add of the same hash
// linked to a film. The sweep never removes the linked item.
func TestStaleAddingRowNeverRemovesALinkedItem(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	p.lostAnswer = true
	p.onAdd = func() { delete(p.account, fmt.Sprint(p.next)) } // nothing was added
	if _, err := f.s.Acquire(ctx, sintelHash); err == nil {
		t.Fatal("want the add's error")
	}
	p.lostAnswer, p.onAdd = false, nil
	f.s.endOutage()
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil || !acq.Added {
		t.Fatalf("acquire: %+v %v", acq, err)
	}
	lib := filepath.Join(f.lib, "movies", "Sintel (2010)", "Sintel (2010).mkv")
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: acq.Item, File: acq.Item.Files[0], Reused: !acq.Added}); err != nil {
		t.Fatal(err)
	}
	exec(t, f.s.DB, `UPDATE debrid_items SET added_at = 0`)
	f.s.sweepAdding(ctx)
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 0 {
		t.Fatalf("deletes %v: the sweep removed item %s that a film is linked to", d, acq.Item.ID)
	}
}

// A hash-only row left from long ago (say while the switch was Off) never claims an item
// the owner added later, and the sweep drops it without touching the account.
func TestOldHashOnlyRowClaimsNothing(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	exec(t, f.s.DB, `INSERT INTO debrid_items (provider, remote_id, info_hash, status, owned, added_at) VALUES ('torbox', '', ?, 'adding', 1, 0)`, sintelHash)
	p.mu.Lock()
	p.account["77"] = Item{ID: "77", Hash: sintelHash, Name: "Sintel", State: "cached", Files: []File{{ID: "1", Name: "Sintel/Sintel.mkv", Size: 4096}}}
	p.mu.Unlock()
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err != nil || acq.Added {
		t.Fatalf("acquire: %+v %v; want the owner's item, not Arrmada's", acq, err)
	}
	f.s.Discard(acq)
	f.s.sweepAdding(ctx)
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 0 {
		t.Fatalf("deletes %v", d)
	}
	var left int
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_items WHERE status = 'adding'`).Scan(&left)
	if left != 0 {
		t.Errorf("%d hash-only rows left", left)
	}
}

// An add answered with an id the account already listed is TorBox handing back the item
// it has: reused, never discarded, even when the add's wait fails.
func TestAddAnsweredWithAListedIDIsReused(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	other := strings.Repeat("d", 40)
	p.mu.Lock()
	p.account["88"] = Item{ID: "88", Hash: other, Name: "Theirs", State: "cached", Files: []File{{ID: "1", Name: "t.mkv", Size: 9}}}
	p.addID = "88"
	p.mu.Unlock()
	acq, err := f.s.Acquire(ctx, sintelHash)
	if err == nil && acq.Added {
		t.Fatalf("an id the account listed was taken as Arrmada's: %+v", acq)
	}
	f.s.Discard(acq)
	f.s.WaitCleanup()
	if d := p.deletes(); len(d) != 0 {
		t.Fatalf("deletes %v", d)
	}
}

// Passes acquiring one hash at once add it once, and each knows the item is Arrmada's.
func TestConcurrentAcquiresAddOnce(t *testing.T) {
	ctx := context.Background()
	f, p := newReqFixture(t)
	var wg sync.WaitGroup
	got := make([]Acquired, 4)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = f.s.Acquire(ctx, sintelHash)
		}()
	}
	wg.Wait()
	if p.adds != 1 {
		t.Fatalf("%d adds for one hash", p.adds)
	}
	for _, a := range got {
		if a.Item.ID != got[0].Item.ID || !a.Added {
			t.Errorf("passes: %+v; want one item, Arrmada's for each", got)
		}
	}
}

func (s *Service) endOutage() {
	s.pauseMu.Lock()
	s.pausedUntil = time.Time{}
	s.pauseMu.Unlock()
}

// Unlink of a relink to the same target, whose earlier item is now going away: the link
// goes and the row is local, rather than a local row with a link to an item that's leaving.
func TestUnlinkSameTargetGoingItem(t *testing.T) {
	ctx := context.Background()
	f, _ := newReqFixture(t)
	lib, _ := f.movieLink(t)
	res, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: bbbItem, File: bbbFile})
	if err != nil || res.Previous != res.Target || res.PrevFileID == 0 {
		t.Fatalf("relink: %+v %v", res, err)
	}
	exec(t, f.s.DB, `UPDATE debrid_items SET status = 'deleting' WHERE remote_id = ?`, bbbItem.ID)
	f.s.Unlink(ctx, UnlinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Target: res.Target, FileID: res.FileID, Previous: res.Previous, PrevFileID: res.PrevFileID})
	f.s.WaitCleanup()
	if _, err := os.Lstat(lib); !os.IsNotExist(err) {
		t.Fatalf("a link to an item that's going away stayed: %v", err)
	}
	var source string
	_ = f.s.DB.QueryRow(`SELECT source FROM movies WHERE id = 1`).Scan(&source)
	if source != "local" {
		t.Errorf("row %s", source)
	}
}
