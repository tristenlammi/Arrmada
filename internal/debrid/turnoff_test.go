package debrid

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"sync/atomic"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// sqlRecorder records a dropped film's file as gone the way the movie service does (the
// coordinator's recorder is tested with the real services in internal/automation).
func sqlRecorder(t *testing.T, f keepFixture) func(ctx context.Context, r DropRow) error {
	return func(ctx context.Context, r DropRow) error {
		if _, err := os.Lstat(r.Path); !errors.Is(err, fs.ErrNotExist) {
			return errors.New("the file is on disk")
		}
		_, err := f.s.DB.ExecContext(ctx, `UPDATE movies SET has_file = 0, movie_file_path = '' WHERE id = ? AND movie_file_path = ?`, r.ID, r.Path)
		return err
	}
}

// offLikeMain checks the state turning off must end in: Off, as on main. Nothing served,
// no TorBox files, items (bar the owner's, forgotten), marks or turn-off record, no tasks,
// no mount paths, nothing on the card but the switch, and nothing calls TorBox.
func offLikeMain(t *testing.T, f keepFixture, sch *fakeSched) {
	t.Helper()
	ctx := context.Background()
	if f.s.State(ctx) != StateOff || f.s.TurningOff(ctx) {
		t.Fatalf("state %s, turning off %v", f.s.State(ctx), f.s.TurningOff(ctx))
	}
	var n int
	_ = f.s.DB.QueryRow(`SELECT
		(SELECT COUNT(*) FROM movies WHERE source = 'debrid') + (SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM episodes WHERE source = 'debrid') + (SELECT COUNT(*) FROM debrid_files) +
		(SELECT COUNT(*) FROM debrid_bring_back) + (SELECT COUNT(*) FROM debrid_items WHERE status <> 'forgotten')`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d debrid traces left after Off", n)
	}
	if debridpath.Active() {
		t.Fatal("the mount paths are still set")
	}
	if sch != nil && len(sch.live) != 0 {
		t.Fatalf("tasks left: %v", sch.live)
	}
	st := f.s.Status(ctx)
	if st.Served != 0 || st.Keeper != nil || st.TurnOff != nil || len(st.Unavailable) != 0 || len(st.CleanupFailures) != 0 {
		t.Fatalf("the card shows more than the switch while Off: %+v", st)
	}
	lists, adds := f.a.lists, f.a.addCount()
	if _, err := f.s.Keep(ctx); !errors.Is(err, ErrOff) {
		t.Fatalf("keeper while Off: %v", err)
	}
	if _, err := f.s.Repoint(ctx); !errors.Is(err, ErrOff) {
		t.Fatalf("repoint while Off: %v", err)
	}
	if f.a.lists != lists || f.a.addCount() != adds {
		t.Fatal("TorBox was called while Off")
	}
	if ids, _ := f.s.BringBackTitles(ctx, MediaMovie); len(ids) != 0 {
		t.Fatal("bring-back titles read while Off")
	}
}

// Drop them: every link goes (only links), the films are missing, only Arrmada's own item
// is removed from the account, and the switch is Off, as on main.
func TestTurnOffDrop(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	sch := &fakeSched{}
	f.s.AttachServing(ctx, sch)
	f.s.SetDropRecorder(sqlRecorder(t, f))
	ownLib, own := f.served(t, 1, false)
	theirLib, theirs := f.served(t, 2, true)
	// Film 3 is recorded as served from TorBox, but a local copy has taken its path.
	localLib, _ := f.served(t, 3, false)
	if err := os.Remove(localLib); err != nil {
		t.Fatal(err)
	}
	writeFile(t, localLib, 7000)
	before, _ := os.ReadFile(localLib)

	if _, err := f.s.SetState(ctx, StateOff); !errors.Is(err, ErrHasServing) {
		t.Fatalf("plain Off with films served: %v", err)
	}
	if err := f.s.BeginTurnOff(ctx, "sideways"); !errors.Is(err, ErrBadTurnOff) {
		t.Fatalf("unknown way: %v", err)
	}
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	for _, p := range []string{ownLib, theirLib} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: the link is still there (%v)", p, err)
		}
	}
	if after, err := os.ReadFile(localLib); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the local file was touched: %v", err)
	}
	if d := f.a.deletes(); len(d) != 2 || !contains(d, own) || contains(d, theirs) {
		t.Fatalf("removed from the account: %v (own %s, theirs %s)", d, own, theirs)
	}
	if !f.a.has(theirs) {
		t.Fatal("the owner's item was removed")
	}
	var hasFile int
	_ = f.s.DB.QueryRow(`SELECT has_file FROM movies WHERE id = 1`).Scan(&hasFile)
	if hasFile != 0 {
		t.Error("a dropped film still records a file")
	}
	_ = f.s.DB.QueryRow(`SELECT has_file FROM movies WHERE id = 3`).Scan(&hasFile)
	if hasFile != 1 {
		t.Error("the film whose local copy arrived lost its record")
	}
	offLikeMain(t, f, sch)
}

// Drop is resumable: a recorder that fails (a crash after the link went) or panics leaves
// the row served from TorBox with nothing at its path, and the next run (here: a new
// service at start, as after a restart) finishes it.
func TestTurnOffDropResumes(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	lib, _ := f.served(t, 1, false)
	var calls atomic.Int32
	f.s.SetDropRecorder(func(context.Context, DropRow) error {
		if calls.Add(1) == 1 {
			return errors.New("stopped")
		}
		panic("boom")
	})
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	f.s.ContinueTurnOff(ctx) // the panic: recovered, nothing changes
	if f.s.State(ctx) != StatePaused || !f.s.TurningOff(ctx) {
		t.Fatalf("state %s", f.s.State(ctx))
	}
	if _, err := os.Lstat(lib); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the link should be gone already")
	}
	var src string
	_ = f.s.DB.QueryRow(`SELECT source FROM movies WHERE id = 1`).Scan(&src)
	if src != "debrid" {
		t.Fatalf("source %s, want debrid until the record is written", src)
	}
	if p := f.s.TurnOffProgress(ctx); p == nil || p.Mode != TurnOffDrop || p.Left != 1 || p.Total != 1 {
		t.Fatalf("progress: %+v", p)
	}
	// A restart: a new service on the same database carries on at start.
	s2 := &Service{DB: f.s.DB, Settings: f.s.Settings, Keys: f.s.Keys, Provider: f.a, Now: f.s.Now}
	s2.SetDropRecorder(sqlRecorder(t, f))
	sch := &fakeSched{}
	s2.AttachServing(ctx, sch)
	s2.WaitTurnOff()
	s2.WaitCleanup()
	f.s = s2
	offLikeMain(t, f, sch)
}

// Bring them back: every served film is marked and searched in its turn; the switch stays
// Paused (turning off) and only Off is taken; each link stays until its local file
// arrives, then the switch is Off by itself. Switching to drop works at any time.
func TestTurnOffBringBack(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	sch := &fakeSched{}
	f.s.AttachServing(ctx, sch)
	f.s.SetDropRecorder(sqlRecorder(t, f))
	lib1, own := f.served(t, 1, false)
	lib2, _ := f.served(t, 2, false)
	exec(t, f.s.DB, `UPDATE movies SET monitored = 0 WHERE id = 2`)
	if err := f.s.BeginTurnOff(ctx, TurnOffBringBack); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	if f.s.State(ctx) != StatePaused || !f.s.TurningOff(ctx) {
		t.Fatalf("state %s", f.s.State(ctx))
	}
	if !f.s.BringBackMarked(ctx, RowMovie, 1) || !f.s.BringBackMarked(ctx, RowMovie, 2) {
		t.Fatal("the served films aren't marked to come back")
	}
	var paced int
	_ = f.s.DB.QueryRow(`SELECT search_paced FROM movies WHERE id = 1`).Scan(&paced)
	if paced != 1 {
		t.Error("the films aren't searched in their turn")
	}
	if _, err := f.s.SetState(ctx, StateOn); !errors.Is(err, ErrTurningOff) {
		t.Fatalf("On while turning off: %v", err)
	}
	if !debridpath.IsLink(lib1) || !debridpath.IsLink(lib2) {
		t.Fatal("a link went before its local file arrived")
	}
	p := f.s.TurnOffProgress(ctx)
	if p == nil || p.Mode != TurnOffBringBack || p.Left != 2 || p.NotSearched != 1 {
		t.Fatalf("progress: %+v", p)
	}
	if st := f.s.Status(ctx); st.TurnOff == nil || st.Served != 2 {
		t.Fatalf("status: %+v", st)
	}
	// Film 1's local copy is imported over its link (as the importer does).
	tmp := lib1 + ".part"
	writeFile(t, tmp, 1001)
	if err := os.Rename(tmp, lib1); err != nil {
		t.Fatal(err)
	}
	local, _ := os.ReadFile(lib1)
	if _, err := f.s.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup()
	if f.s.State(ctx) != StatePaused {
		t.Fatal("Off with a film still served")
	}
	if !contains(f.a.deletes(), own) {
		t.Fatal("the item of the film that came back wasn't removed")
	}
	// Film 2 isn't monitored, so it won't come back: the admin drops the rest.
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	if got, _ := os.ReadFile(lib1); !bytes.Equal(got, local) {
		t.Fatal("the local file that came back was touched")
	}
	if err := f.s.BeginTurnOff(ctx, TurnOffBringBack); !errors.Is(err, ErrOff) {
		t.Fatalf("bring back after Off: %v", err)
	}
	offLikeMain(t, f, sch)
}

// Turning off with nothing served is Off at once; while dropping, bring back isn't
// offered.
func TestTurnOffNothingServed(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	if err := f.s.BeginTurnOff(ctx, TurnOffBringBack); err != nil || f.s.State(ctx) != StateOff {
		t.Fatalf("%v, state %s", err, f.s.State(ctx))
	}
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); !errors.Is(err, ErrOff) {
		t.Fatalf("while Off: %v", err)
	}
}

func TestTurnOffDropRefusesBringBack(t *testing.T) {
	ctx := context.Background()
	f := newKeepFixture(t)
	f.served(t, 1, false)
	// A recorder that never finishes, so the drop stays in progress.
	f.s.SetDropRecorder(func(context.Context, DropRow) error { return errors.New("not yet") })
	if err := f.s.BeginTurnOff(ctx, TurnOffDrop); err != nil {
		t.Fatal(err)
	}
	f.s.WaitTurnOff()
	if err := f.s.BeginTurnOff(ctx, TurnOffBringBack); !errors.Is(err, ErrDropping) {
		t.Fatalf("bring back while dropping: %v", err)
	}
	// The keeper leaves items being dropped alone.
	if rep, err := f.s.Keep(ctx); err != nil || rep.Items != 0 {
		t.Fatalf("keeper while dropping: %+v %v", rep, err)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
