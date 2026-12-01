package library

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// debridSetup is a temp TorBox mount holding one 60 MB (sparse) file, a library folder with
// a link to it, and debrid on.
func debridSetup(t *testing.T) (target, link string) {
	t.Helper()
	base := t.TempDir()
	mnt := filepath.Join(base, "mnt", "arrmada")
	target = filepath.Join(mnt, "1", "Film", "Film.mkv")
	link = filepath.Join(base, "lib", "Film (2000)", "Film (2000).mkv")
	for _, d := range []string{filepath.Dir(target), filepath.Dir(link)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Create(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(60 << 20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{Arrmada: mnt})
	t.Cleanup(debridpath.Clear)
	return target, link
}

// A library link into a debrid mount reads as the file it serves (not a tiny "sample"),
// one pointing at nothing is neither found nor an error, and Off is as before: the link
// is a few bytes and skipped.
func TestWalksFollowDebridLinks(t *testing.T) {
	target, link := debridSetup(t)
	dir := filepath.Dir(link)
	got, err := FindVideos(dir)
	if err != nil || len(got) != 1 || got[0].Path != link || got[0].Size != 60<<20 {
		t.Fatalf("FindVideos: %+v %v", got, err)
	}
	if p, size, err := FindVideo(dir); err != nil || p != link || size != 60<<20 {
		t.Fatalf("FindVideo: %s %d %v", p, size, err)
	}
	// The mount's file out of reach.
	if err := os.Rename(target, target+".away"); err != nil {
		t.Fatal(err)
	}
	got, err = FindVideos(dir)
	if err != nil || len(got) != 0 {
		t.Fatalf("dangling: %+v %v, want nothing and no error", got, err)
	}
	if err := os.Rename(target+".away", target); err != nil {
		t.Fatal(err)
	}
	debridpath.Clear()
	got, err = FindVideos(dir)
	if err != nil || len(got) != 0 {
		t.Fatalf("off: %+v %v, want the link skipped as before", got, err)
	}
}

// A file on TorBox is never hardlinked or copied into the library.
func TestNeverCopiesFromDebrid(t *testing.T) {
	target, link := debridSetup(t)
	dst := filepath.Join(t.TempDir(), "out.mkv")
	im := NewImporter(filepath.Dir(dst), slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, src := range []string{target, link} {
		if _, err := linkOrCopyReport(src, dst, nil); !errors.Is(err, debridpath.ErrSource) {
			t.Errorf("linkOrCopy from %s: %v", src, err)
		}
		if _, err := im.linkOrCopy(src, dst); !errors.Is(err, debridpath.ErrSource) {
			t.Errorf("importer linkOrCopy from %s: %v", src, err)
		}
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Error("something was written")
	}
}

// Removing a debrid link to the bin removes the link only, bin on or off.
func TestRemoveToBinTakesOnlyTheLink(t *testing.T) {
	for _, binOn := range []bool{true, false} {
		target, link := debridSetup(t)
		bin := SingleBin("")
		binDir := filepath.Join(t.TempDir(), "bin")
		if binOn {
			bin = SingleBin(binDir)
		}
		dst, err := RemoveToBin(bin, link)
		if err != nil || dst != "" {
			t.Fatalf("bin on=%v: %q %v", binOn, dst, err)
		}
		if _, err := os.Lstat(link); !os.IsNotExist(err) {
			t.Fatal("link still there")
		}
		if fi, err := os.Stat(target); err != nil || fi.Size() != 60<<20 {
			t.Fatal("the mount's file was touched")
		}
		if es, _ := os.ReadDir(binDir); len(es) != 0 {
			t.Errorf("bin on=%v: %d entries in the bin", binOn, len(es))
		}
	}
}

// Replacing a debrid link with a local import doesn't read the link (no network copy to
// compare) and doesn't send it to the bin.
func TestImportReplacesDebridLink(t *testing.T) {
	target, link := debridSetup(t)
	src := filepath.Join(t.TempDir(), "dl", "Film.mkv")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("local bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	im := NewImporter(filepath.Dir(link), slog.New(slog.NewTextHandler(io.Discard, nil)))
	binDir := filepath.Join(t.TempDir(), "bin")
	im.SetBin(SingleBin(binDir))
	if _, err := im.linkOrCopy(src, link); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || !fi.Mode().IsRegular() {
		t.Fatal("the library path isn't the local file now")
	}
	if fi, err := os.Stat(target); err != nil || fi.Size() != 60<<20 {
		t.Fatal("the mount's file was touched")
	}
	if es, _ := os.ReadDir(binDir); len(es) != 0 {
		t.Errorf("%d entries in the bin", len(es))
	}
}
