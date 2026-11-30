package movies

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Deleting a film but keeping its files still removes its TorBox link (it's TorBox's, and
// would point at an item nothing keeps); other films' local files stay.
func TestDeleteFilmKeepingFilesDropsDebridLink(t *testing.T) {
	svc, _, ms := missingFixture(t, 2)
	ctx := context.Background()
	film := ms[0]
	mnt := filepath.Join(t.TempDir(), "mnt", "torbox")
	target := filepath.Join(mnt, "Item", "f.mkv")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("remote"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(film.MovieFilePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, film.MovieFilePath); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{TorBox: mnt})
	var heard []string
	debridpath.SetUnlinkHook(func(p, _ string) { heard = append(heard, p) })
	t.Cleanup(func() { debridpath.Clear(); debridpath.SetUnlinkHook(nil) })

	if err := svc.DeleteWith(ctx, film.ID, DeleteOptions{Files: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(film.MovieFilePath); !os.IsNotExist(err) {
		t.Fatal("the TorBox link stayed")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatal("the mount's file was touched")
	}
	if len(heard) != 1 || heard[0] != film.MovieFilePath {
		t.Fatalf("hook heard %v", heard)
	}
	// The same delete with debrid off keeps every file, as before.
	debridpath.Clear()
	if err := svc.DeleteWith(ctx, ms[1].ID, DeleteOptions{Files: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ms[1].MovieFilePath); err != nil {
		t.Fatal("a kept local file went")
	}
}
