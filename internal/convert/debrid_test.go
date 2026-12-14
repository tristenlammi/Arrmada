package convert

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/movies"
)

// servedFixture is a library with one film served from TorBox (a link into a debrid mount
// whose target doesn't exist: a read through it would fail, a stat inside it hang on a
// real stalled mount) and one local film.
type servedFixture struct {
	mnt, link, local string
}

func newServedFixture(t *testing.T, s *Service) servedFixture {
	t.Helper()
	base := t.TempDir()
	f := servedFixture{
		mnt:   filepath.Join(base, "mnt", "arrmada"),
		link:  filepath.Join(base, "lib", "Hope (2026)", "Hope (2026) - 2160p WEB-DL.mkv"),
		local: filepath.Join(base, "lib", "Heat (1995)", "Heat (1995).mkv"),
	}
	for _, d := range []string{f.mnt, filepath.Dir(f.link), filepath.Dir(f.local)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(f.mnt, "1", "Hope.mkv"), f.link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.WriteFile(f.local, []byte("local film"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO movies (id, tmdb_id, title, monitored, has_file, movie_file_path) VALUES (5, 500, 'Hope', 1, 1, ?), (6, 600, 'Heat', 1, 1, ?)`, f.link, f.local); err != nil {
		t.Fatal(err)
	}
	return f
}

// A film served from TorBox never enters Convert's index, so it's never a candidate and
// never read. The local film beside it is indexed as before.
func TestDebridFileIsNeverIndexed(t *testing.T) {
	s := newTestService(t)
	ctx := context.Background()
	s.movies = movies.NewService(s.db, nil, nil, t.TempDir(), "", nil, s.log)
	f := newServedFixture(t, s)
	debridpath.Set(debridpath.Roots{Arrmada: f.mnt})
	t.Cleanup(debridpath.Clear)
	for _, id := range []int64{5, 6} {
		if err := s.IndexMovie(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := movieRows(t, s, 5); len(got) != 0 {
		t.Fatalf("a debrid file was indexed: %v", got)
	}
	if got := movieRows(t, s, 6); len(got) != 1 {
		t.Fatalf("local film: %v, want it indexed", got)
	}
}

// fakeFFprobe is a script standing in for ffprobe that records every file it was asked
// to read and fails (so nothing is cached and every call shows).
func fakeFFprobe(t *testing.T) (bin, calls string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script for ffprobe")
	}
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	bin = filepath.Join(dir, "ffprobe")
	script := "#!/bin/sh\nfor a in \"$@\"; do last=\"$a\"; done\necho \"$last\" >> " + calls + "\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func probedFiles(t *testing.T, calls string) string {
	t.Helper()
	b, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// The 2026-12-14 incident: "convert: warm cache and index" ffprobed a film served from
// TorBox at boot, the read stalled in the rclone mount, and the container couldn't stop.
// The warm cache and the index skip a served film — with the roots set, and at boot before
// the debrid service has set them (a link into the default mount base) — and still probe
// the local one.
func TestWarmCacheAndIndexNeverProbeAServedFilm(t *testing.T) {
	for _, tc := range []struct {
		name  string
		roots bool
	}{{"roots set", true}, {"boot, before the roots are set", false}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestService(t)
			ctx := context.Background()
			s.movies = movies.NewService(s.db, nil, nil, t.TempDir(), "", nil, s.log)
			bin, calls := fakeFFprobe(t)
			s.ffprobe = bin
			f := newServedFixture(t, s)
			debridpath.Clear()
			if tc.roots {
				debridpath.Set(debridpath.Roots{Arrmada: f.mnt})
				t.Cleanup(debridpath.Clear)
			} else {
				// The mount sits at the default base and nothing has been Set yet.
				restore := debridpath.SetFallbackForTest(filepath.Dir(f.mnt))
				t.Cleanup(restore)
			}

			s.WarmCache(ctx)
			s.IndexAll(ctx)
			if _, err := s.MediaInfoFor(ctx, f.link); err == nil {
				t.Fatal("MediaInfoFor read a served film")
			}

			got := probedFiles(t, calls)
			if strings.Contains(got, "Hope") {
				t.Fatalf("a served film was probed:\n%s", got)
			}
			if !strings.Contains(got, f.local) {
				t.Fatalf("the local film wasn't probed:\n%s", got)
			}
		})
	}
}
