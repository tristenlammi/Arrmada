package automation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// mountFile is a 200 MB (sparse) file under a temp TorBox mount, with debrid on.
func mountFile(t *testing.T, name string) (mnt, target string) {
	t.Helper()
	mnt = filepath.Join(t.TempDir(), "mnt", "torbox")
	target = filepath.Join(mnt, "Item", name)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	episodeSized(t, target)
	debridpath.Set(debridpath.Roots{TorBox: mnt})
	t.Cleanup(debridpath.Clear)
	return mnt, target
}

// A rescan never adopts a TorBox link no episode records, never prefers one over the
// recorded local file, and the duplicates check never offers the local file for the bin.
func TestRescanLeavesDebridLinksAlone(t *testing.T) {
	f := newRenameFixture(t, [2]int{1, 1}, [2]int{1, 2})
	dir := filepath.Join(f.root, f.folder, "Season 1")
	local := filepath.Join(dir, "Show - S01E01.mkv")
	f.place(t, 1, 1, local, "local")
	episodeSized(t, local)
	_, target := mountFile(t, "Show.S01E01.2160p.mkv")
	// A link for E01 beside the recorded local file, and one for E02 (no file recorded).
	for _, name := range []string{"Show - S01E01 - 2160p.mkv", "Show - S01E02.mkv"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.c.RescanSeries(f.ctx, f.id); err != nil {
		t.Fatal(err)
	}
	if p, _ := episodeRow(t, f, 1, 1); p != local {
		t.Fatalf("E01 = %q, want the recorded local file", p)
	}
	if p, _ := episodeRow(t, f, 1, 2); p != "" {
		t.Fatalf("E02 adopted %q, a TorBox link nothing recorded", p)
	}
	dupes, err := f.c.SeriesDuplicates(f.ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dupes {
		for _, x := range d.Extras {
			if x.Path == local {
				t.Fatal("the local file was offered for deletion because TorBox has a copy")
			}
		}
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatal("the local file went")
	}
}

// A misplaced file and a copy in the show's folder, one of them served from TorBox: never
// compared (no reads from TorBox) and neither is binned.
func TestMisplacedCopyWithDebridIsLeft(t *testing.T) {
	_, target := mountFile(t, "e.mkv")
	dir := t.TempDir()
	link := filepath.Join(dir, "Show - S01E01.mkv")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "elsewhere.mkv")
	if err := os.WriteFile(local, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	episodeSized(t, local)
	c := &Coordinator{}
	for _, pair := range [][2]string{{local, link}, {link, local}} {
		if action, _ := c.misplacedCopyVerdict(t.Context(), pair[0], "", 0, pair[1], true); action != MisplacedLeave {
			t.Errorf("%v: %s, want leave", pair, action)
		}
	}
	if sameContent(local, link) {
		t.Error("a TorBox file was compared")
	}
}
