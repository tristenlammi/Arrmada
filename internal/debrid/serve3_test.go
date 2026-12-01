package debrid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// A removal that keeps failing gives up after MaxDeleteAttempts: the row stops blocking Off,
// and the Debrid card lists it so the admin can remove it on torbox.app.
func TestRemovalGivesUpAndIsShown(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, name) VALUES (5, '888', 'Stuck')`)
	f.p.items = []Item{{ID: "888"}}
	f.s.Provider = failingDelete{f.p}
	for i := 0; i < MaxDeleteAttempts; i++ {
		if _, err := f.s.Repoint(ctx); err != nil {
			t.Fatal(err)
		}
		f.s.WaitCleanup()
		if i < MaxDeleteAttempts-1 {
			if _, err := f.s.SetState(ctx, StateOff); !errors.Is(err, ErrHasServing) {
				t.Fatalf("try %d: off allowed with the item still tracked: %v", i+1, err)
			}
		}
	}
	st := f.s.Status(ctx)
	if len(st.CleanupFailures) != 1 || !st.CleanupFailures[0].Dropped || st.CleanupFailures[0].TorrentID != "888" ||
		st.CleanupFailures[0].Attempts != MaxDeleteAttempts {
		t.Fatalf("card: %+v", st.CleanupFailures)
	}
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Fatalf("off after giving up: %v", err)
	}
}

// When the account's list no longer has the item, a failed delete counts as done.
func TestRemovalOfAnItemNoLongerInTheAccount(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, name) VALUES (5, '999', 'Gone')`)
	f.p.items = nil
	f.s.Provider = failingDelete{f.p}
	if _, err := f.s.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup()
	if len(f.s.CleanupFailures(ctx)) != 0 {
		t.Fatal("a failure was recorded for an item that isn't in the account")
	}
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Fatalf("off: %v", err)
	}
}

// LinkFile refuses an item being removed (or just removed) from the account, and leaves
// nothing behind: the caller adds it again first.
func TestLinkRefusesAnItemBeingRemoved(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	for _, status := range []string{itemDeleting, itemDeleted} {
		exec(t, f.s.DB, `DELETE FROM debrid_items`)
		exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, name, status) VALUES (5, ?, 'Big Buck Bunny', ?)`, bbbItem.ID, status)
		lib := filepath.Join(f.lib, "m", status+".mp4")
		if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: bbbItem, File: bbbFile}); !errors.Is(err, ErrItemRemoved) {
			t.Fatalf("%s: %v", status, err)
		}
		if _, err := os.Lstat(lib); !os.IsNotExist(err) {
			t.Fatalf("%s: a refused link was left on disk", status)
		}
		var src string
		_ = f.s.DB.QueryRow(`SELECT source FROM movies WHERE id = 1`).Scan(&src)
		if src != "local" {
			t.Fatalf("%s: the row was marked debrid", status)
		}
	}
}

// A link recorded for an item while its last file is being forgotten: the forget and the
// record are serialised, so either the link wins (the item stays, nothing is removed from
// TorBox) or the forget does (the link is refused); never a link to a removed item.
func TestForgetAndLinkAreSerialised(t *testing.T) {
	for round := 0; round < 30; round++ {
		f := newServeFixture(t)
		ctx := context.Background()
		lib, _ := f.movieLink(t)
		exec(t, f.s.DB, `INSERT INTO episodes (id, series_id, season_number, episode_number) VALUES (23, 2, 1, 3)`)
		other := filepath.Join(f.lib, "tv", "e3.mp4")
		var wg sync.WaitGroup
		var linkErr error
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = debridpath.RemoveLink(lib) }()
		go func() {
			defer wg.Done()
			_, linkErr = f.s.LinkFile(ctx, LinkRequest{Kind: RowEpisode, ID: 23, LibraryPath: other, Item: bbbItem, File: File{ID: "2", Name: "Big Buck Bunny/other.mp4", Size: 10}})
		}()
		wg.Wait()
		f.s.WaitCleanup()
		var status string
		_ = f.s.DB.QueryRow(`SELECT status FROM debrid_items WHERE remote_id = ?`, bbbItem.ID).Scan(&status)
		switch {
		case linkErr == nil:
			if status != "ok" || len(f.p.deletes()) != 0 {
				t.Fatalf("round %d: linked, but the item is %q and TorBox deletes are %v", round, status, f.p.deletes())
			}
		case errors.Is(linkErr, ErrItemRemoved):
			if _, err := os.Lstat(other); !os.IsNotExist(err) {
				t.Fatalf("round %d: a refused link stayed", round)
			}
		default:
			t.Fatalf("round %d: %v", round, linkErr)
		}
	}
}
