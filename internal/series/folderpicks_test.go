package series

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/tristenlammi/arrmada/internal/metadata"
	"github.com/tristenlammi/arrmada/internal/store"
)

// #158: a folder matched by hand came back as "needs review" after the next scan, and
// matching it again failed because the show was already in the library.
func pickFixture(t *testing.T) (*Service, string) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tv := t.TempDir()
	meta := shelfMeta{shows: map[int]metadata.SeriesDetails{
		1: {SeriesResult: metadata.SeriesResult{TMDBID: 1, Title: "Delta Show", Year: 2015}, Seasons: listing(4)},
	}}
	return NewService(st.DB(), meta, tv, slog.New(slog.NewTextHandler(io.Discard, nil))), tv
}

func scanReview(t *testing.T, svc *Service) int {
	t.Helper()
	res, err := svc.ScanLibrary(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return len(res.Unmatched)
}

func TestPickedFolderIsNotAskedAboutAgain(t *testing.T) {
	svc, tv := pickFixture(t)
	ctx := context.Background()
	first := filepath.Join(tv, "Odd Name", "Season 01", "S01E01.mkv")
	touchEpisode(t, first)
	if n := scanReview(t, svc); n != 1 {
		t.Fatalf("first scan left %d folders to review, want 1", n)
	}
	if err := svc.ImportFolderAs(ctx, "", "Odd Name", 1); err != nil {
		t.Fatal(err)
	}
	if n := scanReview(t, svc); n != 0 {
		t.Fatalf("the matched folder came back: %d to review", n)
	}

	// Picking the show again attaches what's new and replaces nothing.
	touchEpisode(t, filepath.Join(tv, "Odd Name", "Season 01", "S01E02.mkv"))
	if err := svc.ImportFolderAs(ctx, "", "Odd Name", 1); err != nil {
		t.Fatalf("matching it again: %v", err)
	}
	s, _ := svc.GetByTMDB(ctx, 1)
	if cur := svc.CurrentEpisodeFile(ctx, s.ID, 1, 1); cur.Path != first {
		t.Errorf("S01E01 = %q, want it left at %q", cur.Path, first)
	}
}

// A folder matched before picks were remembered is known by its recorded files.
func TestFolderOfRecordedFilesIsNotReviewed(t *testing.T) {
	svc, tv := pickFixture(t)
	ctx := context.Background()
	touchEpisode(t, filepath.Join(tv, "Odd Name", "S01E01.mkv"))
	if err := svc.ImportFolderAs(ctx, "", "Odd Name", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.repo.db.Exec(`DELETE FROM series_folder_picks`); err != nil {
		t.Fatal(err)
	}
	if n := scanReview(t, svc); n != 0 {
		t.Fatalf("%d folders to review, want 0", n)
	}
	// Mostly unknown files: still a person's call.
	touchEpisode(t, filepath.Join(tv, "Odd Name", "S01E02.mkv"))
	touchEpisode(t, filepath.Join(tv, "Odd Name", "S01E03.mkv"))
	if n := scanReview(t, svc); n != 1 {
		t.Fatalf("%d folders to review, want 1", n)
	}
}

// A second folder for a show that keeps its files elsewhere is never mixed in, and isn't
// asked about again; a show with no files yet takes the folder.
func TestSecondFolderIsNotMixedIn(t *testing.T) {
	svc, tv := pickFixture(t)
	ctx := context.Background()
	own := filepath.Join(tv, "Delta Show", "Season 01", "Delta Show - S01E01.mkv")
	touchEpisode(t, own)
	if n := scanReview(t, svc); n != 0 {
		t.Fatalf("%d to review", n)
	}
	touchEpisode(t, filepath.Join(tv, "Odd Name", "Season 01", "S01E01.mkv"))
	touchEpisode(t, filepath.Join(tv, "Odd Name", "Season 01", "Delta Show - S01E02.mkv"))
	if err := svc.ImportFolderAs(ctx, "", "Odd Name", 1); !errors.Is(err, ErrFolderNotAttached) {
		t.Fatalf("a second folder = %v, want ErrFolderNotAttached", err)
	}
	s, _ := svc.GetByTMDB(ctx, 1)
	if cur := svc.CurrentEpisodeFile(ctx, s.ID, 1, 1); cur.Path != own {
		t.Errorf("S01E01 = %q, want the show's own", cur.Path)
	}
	if n := scanReview(t, svc); n != 0 {
		t.Errorf("asked about it again: %d", n)
	}
	if cur := svc.CurrentEpisodeFile(ctx, s.ID, 1, 2); cur.Path != "" {
		t.Errorf("S01E02 = %q: taken from a second folder", cur.Path)
	}
}

// A show added but without files yet takes a folder picked for it.
func TestPickAttachesToAShowWithoutFiles(t *testing.T) {
	svc, tv := pickFixture(t)
	ctx := context.Background()
	s, err := svc.AddWith(ctx, 1, "n/a", AddOptions{Preset: PresetNone})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(tv, "Odd Name", "Season 01", "S01E02.mkv")
	touchEpisode(t, file)
	if err := svc.ImportFolderAs(ctx, "", "Odd Name", 1); err != nil {
		t.Fatal(err)
	}
	if cur := svc.CurrentEpisodeFile(ctx, s.ID, 1, 2); cur.Path != file {
		t.Errorf("S01E02 = %q, want %q", cur.Path, file)
	}
}
