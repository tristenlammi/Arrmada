package series

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tristenlammi/arrmada/internal/library"
)

// What the library scan knows about a TV folder besides its name (#158). A folder whose
// name says nothing Arrmada can match is settled once a person picks its show, or once
// most of its files are recorded as some show's episodes; the scan then leaves it alone.

// ErrFolderNotAttached is ImportFolderAs for a show already in the library when the
// folder's files weren't given to it. The pick is remembered all the same.
var ErrFolderNotAttached = errors.New("folder not attached")

// folderNotAttached is ErrFolderNotAttached with what to tell the person.
type folderNotAttached struct{ why string }

func (e folderNotAttached) Error() string        { return e.why }
func (e folderNotAttached) Is(target error) bool { return target == ErrFolderNotAttached }

// setFolderPick remembers the show a person picked for a folder.
func (r *Repo) setFolderPick(ctx context.Context, root, folder string, tmdbID int) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO series_folder_picks (root, folder, tmdb_id) VALUES (?, ?, ?)
		ON CONFLICT(root, folder) DO UPDATE SET tmdb_id = excluded.tmdb_id`, filepath.Clean(root), folder, tmdbID)
	return err
}

// folderPicks is every remembered pick, by the folder's full path.
func (r *Repo) folderPicks(ctx context.Context) (map[string]int, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT root, folder, tmdb_id FROM series_folder_picks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var root, folder string
		var id int
		if err := rows.Scan(&root, &folder, &id); err != nil {
			return nil, err
		}
		out[filepath.Join(root, folder)] = id
	}
	return out, rows.Err()
}

// settledFolders is what one scan knows about folders already dealt with.
type settledFolders struct {
	picks    map[string]int  // folder path → the TMDB id picked for it
	recorded map[string]bool // every file recorded as an episode, by any show
}

// readSettledFolders reads both once per scan. A read error leaves that part empty: the
// scan then goes by names alone, as it always did.
func (s *Service) readSettledFolders(ctx context.Context) settledFolders {
	st := settledFolders{recorded: map[string]bool{}}
	var err error
	if st.picks, err = s.repo.folderPicks(ctx); err != nil {
		s.log.Warn("series scan: couldn't read the folders matched by hand", "err", err)
	}
	files, err := s.repo.AllEpisodeFilePaths(ctx)
	if err != nil {
		s.log.Warn("series scan: couldn't read the recorded episode files", "err", err)
	}
	for _, f := range files {
		st.recorded[filepath.Clean(f.Path)] = true
	}
	return st
}

// picked reports whether a person matched folder to a show that is in the library (have,
// by TMDB id). A pick for a show since removed doesn't count.
func (st settledFolders) picked(folder string, have map[int]bool) bool {
	id, ok := st.picks[filepath.Clean(folder)]
	return ok && have[id]
}

// mostlyRecorded reports whether at least half of a folder's videos are recorded already.
// One stray recorded file isn't enough to hide a folder that still needs a person.
func (st settledFolders) mostlyRecorded(videos []library.FoundVideo) bool {
	n := 0
	for _, v := range videos {
		if st.recorded[filepath.Clean(v.Path)] {
			n++
		}
	}
	return n > 0 && n*2 >= len(videos)
}

// attachSeriesFolder gives a folder's episode files to a show already in the library: only
// episodes without a file are filled, and never with a file recorded for another episode
// or show.
//
// A show that keeps files anywhere else gets none: its files recorded in two folders would
// leave Arrmada unable to say which one is the show's, and its imports would stop. Manual
// import on the show's page brings such files into the show's own folder instead.
func (s *Service) attachSeriesFolder(ctx context.Context, sr Series, dir string, videos []library.FoundVideo) error {
	own, err := s.repo.EpisodeFilePaths(ctx, sr.ID)
	if err != nil {
		return err
	}
	inside := filepath.Clean(dir) + string(filepath.Separator)
	for _, p := range own {
		if !strings.HasPrefix(filepath.Clean(p), inside) {
			return folderNotAttached{fmt.Sprintf("%s is already in your library with its files in another folder, so nothing was changed. To bring these files in, use Manual import on the show's page.", sr.Title)}
		}
	}
	fresh, held := videos[:0:0], 0
	for _, v := range videos {
		if s.repo.FileRecorded(ctx, v.Path) {
			held++
			continue
		}
		fresh = append(fresh, v)
	}
	filled := s.markFolderFiles(ctx, sr.ID, dir, fresh, func(ref EpisodeRef, v library.FoundVideo) bool {
		ok, err := s.repo.SetEpisodeFileIfEmpty(ctx, sr.ID, ref.Season, ref.Episode, v.Path, v.Size)
		return err == nil && ok
	})
	s.log.Info("series: matched a folder to a show already in the library", "title", sr.Title, "folder", dir, "filled", filled, "already_recorded", held)
	if filled > 0 {
		s.AddEvent(ctx, sr.ID, "imported", fmt.Sprintf("Attached %d episode files from the library folder %s", filled, filepath.Base(dir)))
	} else if held == 0 {
		return folderNotAttached{fmt.Sprintf("%s is already in your library, and Arrmada couldn't tell which episodes this folder's files are. Manual import on the show's page lets you choose the episode for each file.", sr.Title)}
	}
	return nil
}
