package movies

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/library"
)

// debridFilm turns a fixture film into a link into a temp TorBox mount that points at
// nothing (the mount is down, or TorBox lost it), with debrid on.
func debridFilm(t *testing.T, m Movie) {
	t.Helper()
	mnt := filepath.Join(t.TempDir(), "mnt", "torbox")
	if err := os.Remove(m.MovieFilePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mnt, "Item", filepath.Base(m.MovieFilePath)), m.MovieFilePath); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{TorBox: mnt})
	t.Cleanup(debridpath.Clear)
}

// A dangling debrid link is "TorBox's file is out of reach", never "file deleted": the
// missing-file sweep doesn't flag it and a rescan keeps the record. Off, the same link is
// missing, as it always was.
func TestDanglingDebridLinkIsNotADeletion(t *testing.T) {
	svc, _, ms := missingFixture(t, 3)
	ctx := context.Background()
	film := ms[1]
	debridFilm(t, film)

	if _, err := svc.CheckMissingFiles(ctx); err != nil {
		t.Fatal(err)
	}
	if missingFlag(t, svc, film.ID) {
		t.Fatal("the missing-file sweep flagged a debrid file")
	}
	m, err := svc.repo.Get(ctx, film.ID)
	if err != nil {
		t.Fatal(err)
	}
	svc.rescan(ctx, &m)
	if m, _ = svc.repo.Get(ctx, film.ID); !m.HasFile || m.MovieFilePath != film.MovieFilePath {
		t.Fatalf("rescan cleared a debrid file: has_file=%v path=%q", m.HasFile, m.MovieFilePath)
	}
	if _, err := os.Lstat(film.MovieFilePath); err != nil {
		t.Fatal("the link went")
	}

	debridpath.Clear()
	if _, err := svc.CheckMissingFiles(ctx); err != nil {
		t.Fatal(err)
	}
	if !missingFlag(t, svc, film.ID) {
		t.Error("off: the dangling link wasn't flagged missing as before")
	}
}

// Deleting a film served from TorBox removes the link only: nothing goes into the recycle
// bin, and the file under the mount is untouched.
func TestDeleteDebridFileSkipsTheBin(t *testing.T) {
	svc, _, ms := missingFixture(t, 2)
	ctx := context.Background()
	bin := filepath.Join(t.TempDir(), "bin")
	svc.SetBin(library.SingleBin(bin))
	film := ms[0]
	mnt := filepath.Join(t.TempDir(), "mnt", "arrmada")
	target := filepath.Join(mnt, "1", "Item", "f.mkv")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("remote bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(film.MovieFilePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, film.MovieFilePath); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{Arrmada: mnt})
	t.Cleanup(debridpath.Clear)
	var heard []string
	debridpath.SetUnlinkHook(func(p, _ string) { heard = append(heard, p) })
	t.Cleanup(func() { debridpath.SetUnlinkHook(nil) })

	if err := svc.DeleteFile(ctx, film.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(film.MovieFilePath); !os.IsNotExist(err) {
		t.Fatal("the link is still there")
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "remote bytes" {
		t.Fatal("the file under the mount was touched")
	}
	if n := countOnDisk(t, bin); n != 0 {
		t.Errorf("%d files went into the recycle bin", n)
	}
	if len(heard) != 1 || heard[0] != film.MovieFilePath {
		t.Errorf("unlink hook heard %v", heard)
	}
	if _, err := os.Stat(ms[1].MovieFilePath); err != nil {
		t.Error("another film's file went")
	}
}
