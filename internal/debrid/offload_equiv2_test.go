package debrid

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Review fixes for the swap to a new name (offload_equiv.go): what a fallback rename leaves
// part way, links that aren't ours, folders the swap made, and names other rows record.

// A placement that fails after the fallback's hard link (link made, temp name not removed)
// leaves no link at the new path: the recovery takes ours back.
func TestEquivalentPlaceFailsPartWayFallback(t *testing.T) {
	defer debridpath.ForceFallbackForTest()()
	e := newEquivFixture(t, true)
	defer debridpath.SetFallbackFaultForTest("remove-after-link")()
	if _, err := e.s.Offload(context.Background(), e.req()); err == nil {
		t.Fatal("Offload succeeded")
	}
	e.s.WaitCleanup()
	e.assertIntact(t)
}

// Setting the file aside fails after the fallback's hard link: the original is at its path
// and a second name of it beside it. The recovery removes that name, never the file.
func TestEquivalentSetAsideFailsPartWayFallback(t *testing.T) {
	defer debridpath.ForceFallbackForTest()()
	e := newEquivFixture(t, true)
	defer SetOffloadStepForTest(func(step string) {
		if step == "recorded" {
			debridpath.SetFallbackFaultForTest("remove-after-link")
		}
	})()
	defer debridpath.SetFallbackFaultForTest("")()
	if _, err := e.s.Offload(context.Background(), e.req()); err == nil {
		t.Fatal("Offload succeeded")
	}
	e.s.WaitCleanup()
	e.assertIntact(t) // nothing beside the file: the hidden second name went
}

// The recovery only takes back the link this swap placed: a TorBox link at the new path
// that another row records (another file) stays.
func TestEquivalentRecoveryLeavesOthersLinks(t *testing.T) {
	e := newEquivFixture(t, true)
	ctx := context.Background()
	req := e.req()
	target := filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv")
	want, _ := os.Lstat(e.lib)
	fileRow, _ := e.s.recordPending(ctx, req)
	tmp, _ := debridpath.MakeOffloadLink(e.newPath, target)
	vals, _ := e.check(ctx, e.lib, tmp)
	snap, _ := e.s.snapshotRows(ctx, req.Rows, vals)
	entry := journalEntry{Path: e.lib, Aside: tmp, NewPath: e.newPath, OldAside: debridpath.AsideName(e.lib), Target: target,
		Size: want.Size(), FileID: fileRow, Rows: req.Rows, Restore: snap}
	_ = e.s.journal(ctx, &entry)
	if err := debridpath.PlaceLink(e.newPath, tmp, target); err != nil {
		t.Fatal(err)
	}
	// Another film records that path, served by another TorBox file.
	exec(t, e.s.DB, `INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, source, debrid_file_id) VALUES (7, 7, 'Other', 1, ?, 'debrid', 999)`, e.newPath)
	e.s.markPending(fileRow, false)
	e.s.RecoverOffloads(ctx)
	if !debridpath.IsLink(e.newPath) {
		t.Fatal("a link another row records was removed")
	}
	exec(t, e.s.DB, `DELETE FROM movies WHERE id = 7`)
	_ = os.Remove(e.newPath)
	e.assertIntact(t)
}

// The new name's folders are made only for the swap, after the cheap checks, and never
// removed again (an import may be about to use them; an empty folder is harmless): a
// refusal leaves an empty folder and the file as it was.
func TestEquivalentNewFolderLeft(t *testing.T) {
	e := newEquivFixture(t, true)
	folder := filepath.Join(filepath.Dir(e.lib), "Sintel (2010) {edition}", "deeper")
	e.newPath = filepath.Join(folder, "Sintel (2010).mkv")
	writeBytes(t, filepath.Join(e.roots.Arrmada, "501", "Sintel", "Sintel.WEB.mkv"), synthetic(len(e.copy), 30)) // another length
	if _, err := e.s.Offload(context.Background(), e.req()); err == nil {
		t.Fatal("Offload succeeded")
	}
	e.s.WaitCleanup()
	if es, err := os.ReadDir(folder); err != nil || len(es) != 0 {
		t.Fatalf("the swap's folder: %v %v", es, err)
	}
	_ = os.RemoveAll(filepath.Dir(folder))
	e.assertIntact(t)
	// Refused before the folder is needed: none is made.
	exec(t, e.s.DB, `INSERT INTO movie_versions (id, movie_id, label, has_file, file_path, size_bytes) VALUES (41, 1, 'x', 0, ?, 0)`, e.newPath)
	if _, err := e.s.Offload(context.Background(), e.req()); !errors.Is(err, ErrPathTaken) {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Lstat(folder); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a folder was made for a refused swap")
	}
}

// A new name another row records (even one whose file is missing) is refused before
// anything is made.
func TestEquivalentNewPathRecordedByAnother(t *testing.T) {
	e := newEquivFixture(t, true)
	exec(t, e.s.DB, `INSERT INTO movie_versions (id, movie_id, label, has_file, file_path, size_bytes) VALUES (40, 1, '4K', 0, ?, 0)`, e.newPath)
	if _, err := e.s.Offload(context.Background(), e.req()); !errors.Is(err, ErrPathTaken) {
		t.Fatalf("err %v, want ErrPathTaken", err)
	}
	e.assertIntact(t)
}
