package debrid

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// serveProvider is fakeProvider plus the calls serving makes (links, deletes).
type serveProvider struct {
	*fakeProvider
	mu      sync.Mutex
	deleted []string
	linked  int
	items   []Item // what List answers
}

func (p *serveProvider) List(context.Context) ([]Item, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Item(nil), p.items...), nil
}

func (p *serveProvider) Link(_ context.Context, item, file string) (SecretURL, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.linked++
	return NewSecretURL("https://cdn.example/dl/" + item + "/" + file + "?token=SECRET-TOKEN"), nil
}

func (p *serveProvider) Delete(_ context.Context, item string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleted = append(p.deleted, item)
	return nil
}

func (p *serveProvider) deletes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.deleted...)
}

// serveFixture is a service switched On with temp mounts, a library folder, a film and two
// episodes. Nothing here touches real media.
type serveFixture struct {
	s     *Service
	p     *serveProvider
	roots debridpath.Roots
	lib   string
}

func newServeFixture(t *testing.T) serveFixture {
	t.Helper()
	s, fp, db, set := newService(t)
	sp := &serveProvider{fakeProvider: fp}
	s.Provider = sp
	base := t.TempDir()
	f := serveFixture{s: s, p: sp, lib: filepath.Join(base, "media"),
		roots: debridpath.Roots{Arrmada: filepath.Join(base, "mnt", "arrmada"), TorBox: filepath.Join(base, "mnt", "torbox")}}
	for _, d := range []string{f.lib, f.roots.Arrmada, f.roots.TorBox} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	set.m[KeyMountArrmada], set.m[KeyMountTorBox] = f.roots.Arrmada, f.roots.TorBox
	turnOn(t, s)
	t.Cleanup(func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil) })
	exec(t, db, `INSERT INTO movies (id, tmdb_id, title) VALUES (1, 1, 'Big Buck Bunny')`)
	exec(t, db, `INSERT INTO series (id, tmdb_id, title) VALUES (2, 2, 'Show')`)
	exec(t, db, `INSERT INTO episodes (id, series_id, season_number, episode_number) VALUES (21, 2, 1, 1), (22, 2, 1, 2)`)
	return f
}

func writeFile(t *testing.T, p string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

var bbbItem = Item{ID: "159523006", Hash: "ABCDEF0123456789abcdef0123456789abcdef01", Name: "Big Buck Bunny"}
var bbbFile = File{ID: "1", Name: "Big Buck Bunny/Big Buck Bunny.mp4", Size: 4096}

func (f serveFixture) movieLink(t *testing.T) (string, LinkResult) {
	t.Helper()
	lib := filepath.Join(f.lib, "movies", "Big Buck Bunny (2008)", "Big Buck Bunny (2008).mp4")
	res, err := f.s.LinkFile(context.Background(), LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: bbbItem, File: bbbFile})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, f.s.DB, `UPDATE movies SET has_file = 1, movie_file_path = ? WHERE id = 1`, lib)
	return lib, res
}

func TestLinkFile(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	lib, res := f.movieLink(t)
	want := filepath.Join(f.roots.Arrmada, "159523006", "Big Buck Bunny", "Big Buck Bunny.mp4")
	if got, err := os.Readlink(lib); err != nil || got != want || res.Target != want {
		t.Fatalf("link -> %q (%v), result %+v; want %q", got, err, res, want)
	}
	var source string
	var fid int64
	if err := f.s.DB.QueryRow(`SELECT source, debrid_file_id FROM movies WHERE id = 1`).Scan(&source, &fid); err != nil || source != "debrid" || fid != res.FileID {
		t.Fatalf("movie row: %s %d %v", source, fid, err)
	}
	var hash, name, path string
	var size int64
	if err := f.s.DB.QueryRow(`SELECT i.info_hash, i.name, f.path, f.size FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id WHERE f.id = ?`, fid).
		Scan(&hash, &name, &path, &size); err != nil || hash != "abcdef0123456789abcdef0123456789abcdef01" || name != "Big Buck Bunny" || path != bbbFile.Name || size != 4096 {
		t.Fatalf("recorded: %s %s %s %d %v", hash, name, path, size, err)
	}
	if !debridpath.IsLink(lib) {
		t.Error("the link doesn't read as a debrid link")
	}
	// The WebDAV lists exactly this one file, under its torrent id.
	files, err := f.s.DAVFiles(ctx)
	if err != nil || len(files) != 1 || files[0].Path != "159523006/Big Buck Bunny/Big Buck Bunny.mp4" || files[0].ItemID != "159523006" || files[0].FileID != "1" {
		t.Fatalf("dav files: %+v %v", files, err)
	}
	// Linking again (a relink) swaps the link in place and records nothing twice.
	res2, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: lib, Item: bbbItem, File: bbbFile})
	if err != nil || !res2.Replaced || res2.FileID != res.FileID {
		t.Fatalf("relink: %+v %v", res2, err)
	}
	var n int
	_ = f.s.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM debrid_items) + (SELECT COUNT(*) FROM debrid_files)`).Scan(&n)
	if n != 2 {
		t.Errorf("%d item+file rows after a relink, want 2", n)
	}
	if fig, err := f.s.Served(ctx); err != nil || fig.Files != 1 || fig.Bytes != 4096 {
		t.Errorf("served: %+v %v", fig, err)
	}
}

// Linking never overwrites a real file (or a folder, or someone's own link), and records
// nothing when it refuses.
func TestLinkNeverOverwritesALocalFile(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	real := filepath.Join(f.lib, "movies", "Film (2000)", "Film (2000).mkv")
	writeFile(t, real, 777)
	_, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: real, Item: bbbItem, File: bbbFile})
	if !errors.Is(err, ErrLocalFile) {
		t.Fatalf("over a regular file: %v", err)
	}
	if fi, err := os.Lstat(real); err != nil || !fi.Mode().IsRegular() || fi.Size() != 777 {
		t.Fatal("the local file was changed")
	}
	// A symlink to a local file (an owner's own layout) is left alone too.
	own := filepath.Join(f.lib, "movies", "Own.mkv")
	if err := os.Symlink(real, own); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: own, Item: bbbItem, File: bbbFile}); !errors.Is(err, ErrForeignLink) {
		t.Fatalf("over someone's link: %v", err)
	}
	// A folder.
	dir := filepath.Join(f.lib, "movies", "Folder.mkv")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: dir, Item: bbbItem, File: bbbFile}); !errors.Is(err, ErrLocalFile) {
		t.Fatalf("over a folder: %v", err)
	}
	var n int
	_ = f.s.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM debrid_items) + (SELECT COUNT(*) FROM debrid_files) + (SELECT COUNT(*) FROM movies WHERE source = 'debrid')`).Scan(&n)
	if n != 0 {
		t.Errorf("a refused link recorded %d rows", n)
	}
	// Bad requests: no row, a path escaping the item, a path inside a mount, Off.
	for _, req := range []LinkRequest{
		{Kind: RowMovie, ID: 99, LibraryPath: filepath.Join(f.lib, "x.mkv"), Item: bbbItem, File: bbbFile},
		{Kind: RowMovie, ID: 1, LibraryPath: filepath.Join(f.lib, "y.mkv"), Item: bbbItem, File: File{ID: "1", Name: "../../etc/passwd", Size: 1}},
		{Kind: RowMovie, ID: 1, LibraryPath: filepath.Join(f.roots.TorBox, "z.mkv"), Item: bbbItem, File: bbbFile},
		{Kind: "book", ID: 1, LibraryPath: filepath.Join(f.lib, "w.mkv"), Item: bbbItem, File: bbbFile},
	} {
		if _, err := f.s.LinkFile(ctx, req); err == nil {
			t.Errorf("accepted %+v", req)
		}
		if _, err := os.Lstat(req.LibraryPath); err == nil {
			t.Errorf("a refused request left a link at %s", req.LibraryPath)
		}
	}
	if _, err := f.s.SetState(ctx, StatePaused); err != nil {
		t.Fatal(err)
	}
	exec(t, f.s.DB, `UPDATE movies SET source = 'local'`)
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowMovie, ID: 1, LibraryPath: filepath.Join(f.lib, "off.mkv"), Item: bbbItem, File: bbbFile}); !errors.Is(err, ErrOff) {
		t.Errorf("off: %v", err)
	}
	if debridpath.Active() {
		t.Error("Off left the debrid paths set")
	}
}

// The repoint sweep moves a link to TorBox's twin only once it's there with the right size,
// tries the single-file fallback, and never touches a regular file.
func TestRepoint(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	lib, _ := f.movieLink(t)

	// Not listed by TorBox's WebDAV yet.
	rep, err := f.s.Repoint(ctx)
	if err != nil || rep.Links != 1 || rep.Waiting != 1 || rep.Moved != 0 {
		t.Fatalf("before the twin: %+v %v", rep, err)
	}
	// There, but the wrong size: not trusted.
	twin := filepath.Join(f.roots.TorBox, "Big Buck Bunny", "Big Buck Bunny.mp4")
	writeFile(t, twin, 10)
	if rep, _ = f.s.Repoint(ctx); rep.Moved != 0 {
		t.Fatalf("wrong-size twin was trusted: %+v", rep)
	}
	writeFile(t, twin, 4096)
	if rep, _ = f.s.Repoint(ctx); rep.Moved != 1 {
		t.Fatalf("twin with the right size: %+v", rep)
	}
	if got, _ := os.Readlink(lib); got != twin {
		t.Fatalf("link -> %s, want %s", got, twin)
	}
	if rep, _ = f.s.Repoint(ctx); rep.Links != 0 {
		t.Errorf("a link already on TorBox's mount was looked at again: %+v", rep)
	}

	// A single-file torrent: files[].name has no folder; TorBox may list it under the item.
	ep := filepath.Join(f.lib, "tv", "Show", "Season 01", "Show - S01E01.mkv")
	if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowEpisode, ID: 21, LibraryPath: ep,
		Item: Item{ID: "500", Name: "Show.S01E01"}, File: File{ID: "0", Name: "Show.S01E01.mkv", Size: 2048}}); err != nil {
		t.Fatal(err)
	}
	exec(t, f.s.DB, `UPDATE episodes SET has_file = 1, file_path = ? WHERE id = 21`, ep)
	writeFile(t, filepath.Join(f.roots.TorBox, "Show.S01E01", "Show.S01E01.mkv"), 2048)
	if rep, _ = f.s.Repoint(ctx); rep.Moved != 1 {
		t.Fatalf("single-file fallback: %+v", rep)
	}

	// A recorded path that holds a real file (the swap back to local happened) is left alone.
	ep2 := filepath.Join(f.lib, "tv", "Show", "Season 01", "Show - S01E02.mkv")
	writeFile(t, ep2, 2048)
	exec(t, f.s.DB, `INSERT INTO debrid_files (item_id, remote_file_id, path, size) SELECT id, '9', 'Show.S01E02.mkv', 2048 FROM debrid_items WHERE remote_id = '500'`)
	exec(t, f.s.DB, `UPDATE episodes SET has_file = 1, file_path = ?, source = 'debrid', debrid_file_id = (SELECT MAX(id) FROM debrid_files) WHERE id = 22`, ep2)
	writeFile(t, filepath.Join(f.roots.TorBox, "Show.S01E02.mkv"), 2048)
	if _, err := f.s.Repoint(ctx); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(ep2); err != nil || !fi.Mode().IsRegular() || fi.Size() != 2048 {
		t.Fatal("repoint touched a regular file")
	}
}

// A delete of a debrid-backed file removes the link (never into the bin), makes the row
// local, and removes the TorBox item once none of its files is used. Nothing under a mount
// is touched.
func TestDeleteRemovesLinkAndUnusedItem(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	item := Item{ID: "600", Name: "Show.S01"}
	var paths []string
	for i, ep := range []int64{21, 22} {
		p := filepath.Join(f.lib, "tv", "Show", "Season 01", "E"+string(rune('1'+i))+".mkv")
		target := filepath.Join(f.roots.Arrmada, "600", "Show.S01", "e"+string(rune('1'+i))+".mkv")
		writeFile(t, target, 100) // stands in for the mount's file
		if _, err := f.s.LinkFile(ctx, LinkRequest{Kind: RowEpisode, ID: ep, LibraryPath: p, Item: item,
			File: File{ID: string(rune('1' + i)), Name: "Show.S01/e" + string(rune('1'+i)) + ".mkv", Size: 100}}); err != nil {
			t.Fatal(err)
		}
		exec(t, f.s.DB, `UPDATE episodes SET has_file = 1, file_path = ? WHERE id = ?`, p, ep)
		paths = append(paths, p)
	}
	gone, err := debridpath.RemoveLink(paths[0])
	if !gone || err != nil {
		t.Fatalf("remove: %v %v", gone, err)
	}
	f.s.WaitCleanup()
	if d := f.p.deletes(); len(d) != 0 {
		t.Fatalf("the item was deleted while another file still uses it: %v", d)
	}
	var src string
	_ = f.s.DB.QueryRow(`SELECT source FROM episodes WHERE id = 21`).Scan(&src)
	if src != "local" {
		t.Errorf("deleted episode's source = %s", src)
	}
	if _, err := debridpath.RemoveLink(paths[1]); err != nil {
		t.Fatal(err)
	}
	f.s.WaitCleanup() // the account call runs in the background
	if d := f.p.deletes(); len(d) != 1 || d[0] != "600" {
		t.Fatalf("TorBox deletes: %v, want [600]", d)
	}
	var n int
	_ = f.s.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM debrid_items WHERE status <> 'deleted') + (SELECT COUNT(*) FROM debrid_files)`).Scan(&n)
	if n != 0 {
		t.Errorf("%d debrid rows left", n)
	}
	for _, e := range []string{"e1.mkv", "e2.mkv"} {
		if _, err := os.Stat(filepath.Join(f.roots.Arrmada, "600", "Show.S01", e)); err != nil {
			t.Errorf("a file under the mount was touched: %v", err)
		}
	}
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Errorf("off after every link went: %v", err)
	}
}

// The mount login: made once, only while active, and the roots are validated.
func TestMountInfo(t *testing.T) {
	f := newServeFixture(t)
	ctx := context.Background()
	m, err := f.s.MountInfo(ctx)
	if err != nil || m.User != MountUser || len(m.Password) < 32 || m.Path != DAVPath || m.ArrmadaRoot != f.roots.Arrmada {
		t.Fatalf("mount: %+v %v", m, err)
	}
	m2, _ := f.s.MountInfo(ctx)
	if m2.Password != m.Password {
		t.Error("the password changed between reads")
	}
	if u, p := f.s.DAVLogin(ctx); u != MountUser || p != m.Password {
		t.Error("DAVLogin differs from MountInfo")
	}
	for _, bad := range [][2]string{{"relative", "/x"}, {"/a", "/a"}, {"/a", "/a/b"}, {"/", "/x"}} {
		if err := f.s.SetRoots(ctx, bad[0], bad[1]); err == nil {
			t.Errorf("SetRoots%v accepted", bad)
		}
	}
	if _, err := f.s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	if _, p := f.s.DAVLogin(ctx); p != "" {
		t.Error("Off still lets rclone sign in")
	}
	if _, err := f.s.MountInfo(ctx); !errors.Is(err, ErrOff) {
		t.Errorf("mount info while off: %v", err)
	}
	if _, err := f.s.DAVFiles(ctx); !errors.Is(err, ErrOff) {
		t.Errorf("dav files while off: %v", err)
	}
	if _, err := os.Stat(f.roots.Arrmada); errors.Is(err, fs.ErrNotExist) {
		t.Error("the mount folder went")
	}
}

// The repoint task exists exactly while the switch is On or Paused.
func TestRepointTaskFollowsTheSwitch(t *testing.T) {
	ctx := context.Background()
	s, fp, _, _ := newService(t)
	s.Provider = &serveProvider{fakeProvider: fp}
	t.Cleanup(func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil) })
	fsch := &fakeSched{}
	s.AttachServing(ctx, fsch)
	if len(fsch.live) != 0 || debridpath.Active() {
		t.Fatal("Off at boot registered the repoint task or set the paths")
	}
	turnOn(t, s)
	if _, ok := fsch.live[RepointTask]; !ok || !debridpath.Active() {
		t.Fatal("On: no repoint task, or no paths")
	}
	if _, err := s.SetState(ctx, StateOff); err != nil {
		t.Fatal(err)
	}
	if len(fsch.live) != 0 || debridpath.Active() {
		t.Fatal("Off: the repoint task or the paths stayed")
	}
}
