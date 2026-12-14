package movies

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// The media-info backfill (the Movies grid's EnsureMedia) and every other probe through
// the service never read a film served from TorBox; a local film is still probed.
// Delete (Locally)'s deliberate read (MediaJSONFor) still reads the link.
func TestServedFilmIsNeverProbedByTheBackfill(t *testing.T) {
	svc, ctx := testService(t)
	var fc fileCounter
	fc.install(svc)
	base := t.TempDir()
	mnt := filepath.Join(base, "mnt", "arrmada")
	link := filepath.Join(base, "lib", "Hope (2026)", "Hope.2026.2160p.WEB-DL.mkv")
	local := filepath.Join(base, "lib", "Heat (1995)", "Heat.1995.1080p.BluRay.mkv")
	// The mount's file exists here (a healthy mount), so only the skip keeps it unread.
	target := filepath.Join(mnt, "1", "Hope.mkv")
	for _, d := range []string{filepath.Dir(link), filepath.Dir(local), filepath.Dir(target)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, p := range []string{local, target} {
		if err := os.WriteFile(p, make([]byte, 100), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	debridpath.Set(debridpath.Roots{Arrmada: mnt})
	t.Cleanup(debridpath.Clear)
	if _, err := svc.repo.db.ExecContext(ctx, `INSERT INTO movies (id, tmdb_id, title, monitored, has_file, movie_file_path) VALUES (1, 101, 'Hope', 1, 1, ?), (2, 102, 'Heat', 1, 1, ?)`, link, local); err != nil {
		t.Fatal(err)
	}

	svc.EnsureMedia(ctx, 1)
	if p, s := fc.probes.Load(), fc.stats.Load(); p != 0 || s != 0 {
		t.Fatalf("the backfill probed %d and stat'd %d times for a served film, want 0 and 0", p, s)
	}
	if _, err := svc.probeFile(link); err == nil || fc.probes.Load() != 0 {
		t.Fatal("probeFile read a served film")
	}
	svc.EnsureMedia(ctx, 2)
	if fc.probes.Load() != 1 {
		t.Fatalf("the local film: %d probes, want 1", fc.probes.Load())
	}
	svc.MediaJSONFor(link, link)
	if fc.probes.Load() != 2 {
		t.Fatal("Delete (Locally)'s deliberate read of the link didn't probe it")
	}
}
