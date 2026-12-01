package series

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// debridEpisode turns episode e into a link into a temp TorBox mount, dangling when
// reachable is false, with debrid on. The hook records what a delete removed.
func (f *deleteFixture) debridEpisode(t *testing.T, e int, reachable bool) (link, target string, heard *[]string) {
	t.Helper()
	v := f.episode(t, e)
	mnt := filepath.Join(t.TempDir(), "mnt", "torbox")
	target = filepath.Join(mnt, "Item", filepath.Base(v))
	if reachable {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("remote"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(v); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, v); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{TorBox: mnt})
	h := []string{}
	debridpath.SetUnlinkHook(func(p, _ string) { h = append(h, p) })
	t.Cleanup(func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil) })
	return v, target, &h
}

// A dangling TorBox link is in the delete plan (as nothing to free) and its link goes with
// the show, never into the bin.
func TestDeleteShowWithDanglingDebridLink(t *testing.T) {
	f := newDeleteFixture(t)
	ctx := context.Background()
	local := f.episode(t, 1)
	link, _, heard := f.debridEpisode(t, 2, false)
	plan, err := f.svc.DeletePlan(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Files != 2 || plan.Bytes != 5 {
		t.Fatalf("plan: %+v, want both files and only the local one's bytes", plan)
	}
	if _, err := f.svc.Delete(ctx, f.id, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatal("the dangling link stayed")
	}
	if len(*heard) != 1 || (*heard)[0] != link {
		t.Fatalf("hook heard %v", *heard)
	}
	if got := binFiles(t, f.bin); len(got) != 1 || got[0] != filepath.Base(local) {
		t.Fatalf("bin = %v, want only the local file", got)
	}
}

// Deleting a show but keeping its files still removes its TorBox links (they're TorBox's,
// and would point at items nothing keeps); local files stay.
func TestDeleteShowKeepingFilesDropsDebridLinks(t *testing.T) {
	f := newDeleteFixture(t)
	ctx := context.Background()
	local := f.episode(t, 1)
	link, target, heard := f.debridEpisode(t, 2, true)
	if _, err := f.svc.Delete(ctx, f.id, false); err != nil {
		t.Fatal(err)
	}
	if !exists(local) {
		t.Fatal("a kept local file went")
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatal("the TorBox link stayed")
	}
	if !exists(target) {
		t.Fatal("the mount's file was touched")
	}
	if len(*heard) != 1 {
		t.Fatalf("hook heard %v", *heard)
	}
	if len(binFiles(t, f.bin)) != 0 {
		t.Fatal("something went into the bin")
	}
}
