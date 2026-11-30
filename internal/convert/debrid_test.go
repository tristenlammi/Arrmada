package convert

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/movies"
)

// A film served from TorBox (a library link into a debrid mount) never enters Convert's
// index, so it's never a candidate and never read. Off, the same film is indexed as before.
func TestDebridFileIsNeverIndexed(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()
	s.movies = movies.NewService(s.db, nil, nil, t.TempDir(), "", nil, s.log)
	base := t.TempDir()
	mnt := filepath.Join(base, "mnt", "arrmada")
	target := filepath.Join(mnt, "1", "Heat.mkv")
	link := filepath.Join(base, "lib", "Heat (1995)", "Heat (1995).mkv")
	for _, d := range []string{filepath.Dir(target), filepath.Dir(link)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(target, []byte("remote"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO movies (id, tmdb_id, title, monitored, has_file, movie_file_path) VALUES (5, 500, 'Heat', 1, 1, ?)`, link); err != nil {
		t.Fatal(err)
	}
	debridpath.Set(debridpath.Roots{Arrmada: mnt})
	t.Cleanup(debridpath.Clear)
	if err := s.IndexMovie(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if got := movieRows(t, s, 5); len(got) != 0 {
		t.Fatalf("a debrid file was indexed: %v", got)
	}
	debridpath.Clear()
	if err := s.IndexMovie(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if got := movieRows(t, s, 5); len(got) != 1 {
		t.Fatalf("off: %v, want the film indexed as before", got)
	}
}
