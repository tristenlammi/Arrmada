package library

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// RemoveToBinAs (Delete (Locally)): the file set aside under a temp name goes to the bin
// named and recorded as its library path, so the bin lists it as that file and a restore
// puts it back there. Only a regular file beside that path is taken.
func TestRemoveToBinAs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Film (2001)")
	orig := filepath.Join(dir, "Film (2001).mkv")
	aside := filepath.Join(dir, ".arrmada-offload-1-Film (2001).mkv")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aside, []byte("local bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "bin")
	dst, err := RemoveToBinAs(SingleBin(bin), aside, orig)
	if err != nil {
		t.Fatal(err)
	}
	if dst != filepath.Join(bin, "Film (2001)", "Film (2001).mkv") {
		t.Errorf("binned as %s", dst)
	}
	if b, _ := os.ReadFile(dst); string(b) != "local bytes" {
		t.Error("the bin's copy isn't the file")
	}
	if m := ReadRecycleMeta(dst); m.Orig != orig {
		t.Errorf("recorded %q, want %q", m.Orig, orig)
	}
	if _, err := os.Lstat(aside); !errors.Is(err, os.ErrNotExist) {
		t.Error("the file is still beside its path")
	}

	// A link, or a file in another folder, is refused and left.
	link := filepath.Join(dir, ".arrmada-offload-2-Film (2001).mkv")
	if err := os.Symlink(orig, link); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveToBinAs(SingleBin(bin), link, orig); err == nil {
		t.Error("a link was taken")
	}
	other := filepath.Join(t.TempDir(), "x.mkv")
	if err := os.WriteFile(other, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveToBinAs(SingleBin(bin), other, orig); err == nil {
		t.Error("a file from another folder was taken")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error("the refused link went")
	}
	if _, err := os.Lstat(other); err != nil {
		t.Error("the refused file went")
	}

	// A bin that refuses: nothing is deleted.
	if err := os.WriteFile(aside, []byte("again"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveToBinAs(refuse{}, aside, orig); !errors.Is(err, ErrBinRefused) {
		t.Fatalf("refusing bin: %v", err)
	}
	if b, _ := os.ReadFile(aside); string(b) != "again" {
		t.Fatal("a refused file changed")
	}
	// The bin deliberately off: deleted for good, as the normal delete does.
	if _, err := RemoveToBinAs(SingleBin(""), aside, orig); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(aside); !errors.Is(err, os.ErrNotExist) {
		t.Error("bin off: the file stayed")
	}
}

type refuse struct{}

func (refuse) For(string) (string, error) { return "", errors.New("full") }
