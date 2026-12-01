package library

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// An import replacing a TorBox link that fails to place its file puts the link back, and
// TorBox never hears the file is unused (so its item isn't deleted).
func TestFailedImportRestoresTheLink(t *testing.T) {
	target, link := debridSetup(t)
	var heard []string
	debridpath.SetUnlinkHook(func(p, _ string) { heard = append(heard, p) })
	t.Cleanup(func() { debridpath.SetUnlinkHook(nil) })
	im := NewImporter(filepath.Dir(link), slog.New(slog.NewTextHandler(io.Discard, nil)))
	im.SetBin(SingleBin(filepath.Join(t.TempDir(), "bin")))
	missing := filepath.Join(t.TempDir(), "gone", "Film.mkv") // the copy can't happen
	if _, err := im.linkOrCopy(missing, link); err == nil {
		t.Fatal("an import of a missing file succeeded")
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("the link wasn't put back: %q %v", got, err)
	}
	if len(heard) != 0 {
		t.Fatalf("TorBox heard of a link the import didn't replace: %v", heard)
	}
	// A successful import tells it, once the file is in place.
	src := filepath.Join(t.TempDir(), "Film.mkv")
	if err := os.WriteFile(src, []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := im.linkOrCopy(src, link); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || !fi.Mode().IsRegular() || len(heard) != 1 {
		t.Fatalf("after the import: %v %v, heard %v", fi, err, heard)
	}
}

// A real file that took the link's place in the instant before the import set the link
// aside is a local file: it goes the normal way (into the bin), never overwritten unseen.
func TestImportOverARealFileThatReplacedTheLink(t *testing.T) {
	_, link := debridSetup(t)
	restore := debridpath.SetDetachHookForTest(func(p string) {
		_ = os.Remove(p)
		_ = os.WriteFile(p, []byte("someone's real file"), 0o644)
	})
	defer restore()
	im := NewImporter(filepath.Dir(link), slog.New(slog.NewTextHandler(io.Discard, nil)))
	binDir := filepath.Join(t.TempDir(), "bin")
	im.SetBin(SingleBin(binDir))
	src := filepath.Join(t.TempDir(), "Film.mkv")
	if err := os.WriteFile(src, []byte("the import"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := im.linkOrCopy(src, link); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(link); string(b) != "the import" {
		t.Fatalf("library file = %q", b)
	}
	found := false
	_ = filepath.WalkDir(binDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(p); string(b) == "someone's real file" {
				found = true
			}
		}
		return nil
	})
	if !found {
		t.Fatal("the real file that replaced the link didn't go to the recycle bin")
	}
}

// Samples are never read from a TorBox file to compare it.
func TestSameContentNeverReadsDebrid(t *testing.T) {
	target, link := debridSetup(t)
	si, _ := os.Stat(target)
	di, _ := os.Stat(link)
	// The same inode is still the same file (no read needed).
	if same, err := sameContent(target, link, si, di); err != nil || !same {
		t.Fatalf("same inode: %v %v", same, err)
	}
	copyPath := filepath.Join(t.TempDir(), "copy.mkv")
	f, _ := os.Create(copyPath)
	_ = f.Truncate(60 << 20)
	f.Close()
	ci, _ := os.Stat(copyPath)
	if same, err := sameContent(copyPath, link, ci, di); err != nil || same {
		t.Fatalf("a TorBox link was compared: %v %v", same, err)
	}
}
