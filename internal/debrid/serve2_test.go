package debrid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// A mount can't be, contain or sit inside a library, downloads or data folder.
func TestSetRootsRefusesAppFolders(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	f.s.Protected = func(context.Context) []string {
		return []string{"/media/movies", "/media/tv", "/storage/downloads", "/data", ""}
	}
	for _, bad := range [][2]string{
		{"/media/movies", "/mnt/debrid/torbox"},          // a library folder
		{"/media/movies/debrid", "/mnt/debrid/torbox"},   // inside one
		{"/media", "/mnt/debrid/torbox"},                 // around them
		{"/mnt/debrid/arrmada", "/storage/downloads/tb"}, // inside downloads
		{"/mnt/debrid/arrmada", "/data/torbox"},          // inside the data folder
	} {
		if err := f.s.SetRoots(ctx, bad[0], bad[1]); err == nil {
			t.Errorf("SetRoots%v accepted", bad)
		}
	}
	if err := f.s.SetRoots(ctx, "/mnt/debrid/arrmada", "/mnt/debrid/torbox"); err != nil {
		t.Errorf("good roots: %v", err)
	}
}

// The Off guard counts every trace of TorBox: a recorded TorBox file or an item still in
// the account (its removal queued or failed), not only rows marked source = 'debrid'.
func TestOffRefusedWhileTorBoxRowsRemain(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, name) VALUES (5, '777', 'Orphan')`)
	if _, err := f.s.SetState(ctx, StateOff); !errors.Is(err, ErrHasServing) {
		t.Fatalf("off with an item row left: %v", err)
	}
	exec(t, f.s.DB, `INSERT INTO debrid_files (item_id, remote_file_id, path, size) VALUES (5, '1', 'x.mkv', 1)`)
	if _, err := f.s.SetState(ctx, StateOff); !errors.Is(err, ErrHasServing) {
		t.Fatalf("off with a file row left: %v", err)
	}
	// The repoint sweep tidies orphans: the file row nothing uses goes, the item is
	// removed from the account (in the background), and then Off is allowed.
	if _, err := f.s.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup()
	if d := f.p.deletes(); len(d) != 1 || d[0] != "777" {
		t.Fatalf("TorBox deletes: %v", d)
	}
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Fatalf("off once tidied: %v", err)
	}
}

// A TorBox removal that fails leaves the item's row for the next try.
func TestFailedItemRemovalIsRetried(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	exec(t, f.s.DB, `INSERT INTO debrid_items (id, remote_id, name) VALUES (5, '888', 'Orphan')`)
	f.p.items = []Item{{ID: "888"}} // still in the account
	f.s.Provider = failingDelete{f.p}
	if _, err := f.s.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup()
	var n int
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_items WHERE status <> 'deleted'`).Scan(&n)
	if n != 1 {
		t.Fatalf("item rows after a failed removal: %d, want 1", n)
	}
	f.s.Provider = f.p
	if _, err := f.s.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup()
	_ = f.s.DB.QueryRow(`SELECT COUNT(*) FROM debrid_items WHERE status <> 'deleted'`).Scan(&n)
	if n != 0 {
		t.Fatalf("item rows after the retry: %d", n)
	}
}

type failingDelete struct{ *serveProvider }

func (failingDelete) Delete(context.Context, string) error { return errors.New("TorBox is down") }

// A link deleted after the repoint listed it (the delete's database step not done yet) is
// not brought back.
func TestRepointDoesNotResurrectADeletedLink(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	lib, _ := f.movieLink(t)
	writeFile(t, filepath.Join(f.roots.TorBox, "Big Buck Bunny", "Big Buck Bunny.mp4"), 4096)
	if err := os.Remove(lib); err != nil { // the delete removed the link; its row is still there
		t.Fatal(err)
	}
	if _, err := f.s.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lib); !os.IsNotExist(err) {
		t.Fatal("the repoint brought a deleted link back")
	}
}

// A relink checks the link it replaces under the lock: one changed by hand meanwhile to
// point at something else is refused.
func TestRelinkRefusesAForeignLink(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	lib, _ := f.movieLink(t)
	if err := os.Remove(lib); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(f.lib, "own.mp4")
	writeFile(t, local, 10)
	if err := os.Symlink(local, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: bbbItem, File: bbbFile}); !errors.Is(err, ErrForeignLink) {
		t.Fatalf("relink over someone's link: %v", err)
	}
	if got, _ := os.Readlink(lib); got != local {
		t.Fatal("someone's link was replaced")
	}
}

// The WebDAV's listing generation moves on every link and every forget.
func TestDAVGenMoves(t *testing.T) {
	f := newServeFixture(t)
	g0 := f.s.DAVGen()
	lib, _ := f.movieLink(t)
	g1 := f.s.DAVGen()
	if g1 == g0 {
		t.Error("linking didn't move the generation")
	}
	if _, err := debridpath.RemoveLink(lib); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup()
	if f.s.DAVGen() == g1 {
		t.Error("forgetting didn't move the generation")
	}
}
