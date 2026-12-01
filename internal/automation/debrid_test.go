package automation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// A library link into a TorBox mount that points at nothing right now is the keeper's
// problem, not a deleted file: a rescan doesn't clear its episode. Off, it's gone as before.
func TestDanglingDebridLinkIsNotGone(t *testing.T) {
	base := t.TempDir()
	mnt := filepath.Join(base, "mnt", "torbox")
	link := filepath.Join(base, "tv", "Show", "Season 01", "Show - S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mnt, "Show.S01", "e01.mkv"), link); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{TorBox: mnt})
	t.Cleanup(debridpath.Clear)
	if fileGone(link) {
		t.Error("a dangling debrid link read as gone")
	}
	plain := filepath.Join(base, "tv", "Show", "Season 01", "Show - S01E02.mkv")
	if !fileGone(plain) {
		t.Error("a missing local file didn't read as gone")
	}
	debridpath.Clear()
	if !fileGone(link) {
		t.Error("off: the dangling link should read as gone, as before debrid")
	}
}
