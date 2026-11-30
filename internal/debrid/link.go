package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/store"
)

// Linking a TorBox file into the library (Phase 2's API for Phases 3 and 4; no UI).
//
// A debrid-backed film or episode is a symlink at its normal library path and name,
// pointing into a mount: at first Arrmada's own (/mnt/debrid/arrmada/<torrent id>/<path>,
// instant), then, once TorBox's WebDAV lists it, TorBox's twin (Repoint). The link is
// recorded in debrid_items / debrid_files, and the film or episode row gets
// source = 'debrid' and its debrid_file_id.
//
// It never replaces a real file: a regular file (or a folder, or a link to anything that
// isn't a debrid mount) at the library path is refused and left exactly as it was. Swapping
// a local file for a link is Phase 4's Delete (Locally), an explicit path of its own.

// RowKind is which table a linked file's row is in.
type RowKind string

// The rows a file can be linked for.
const (
	RowMovie   RowKind = "movie"   // movies (a film's default track)
	RowVersion RowKind = "version" // movie_versions (another track)
	RowEpisode RowKind = "episode" // episodes
)

func (k RowKind) table() (string, bool) {
	switch k {
	case RowMovie:
		return "movies", true
	case RowVersion:
		return "movie_versions", true
	case RowEpisode:
		return "episodes", true
	}
	return "", false
}

// LinkRequest is "link this TorBox file at this library path, for this row".
type LinkRequest struct {
	Kind RowKind
	ID   int64 // the movies / movie_versions / episodes row
	// LibraryPath is the normal library path and name the media server sees.
	LibraryPath string
	// Item is the torrent in the account (ID, Hash, Name as mylist gives them), File the
	// file inside it (ID, Name: its path inside the item as mylist lists it, Size).
	Item Item
	File File
	// Reused: the item was already in the account when a request found it (not added by
	// Arrmada). A new item row records it as not Arrmada's, so nothing ever removes it from
	// the account; an item row that exists keeps what it says.
	Reused bool
}

// LinkResult says what was made.
type LinkResult struct {
	FileID   int64  `json:"file_id"` // debrid_files.id
	Target   string `json:"target"`  // where the link points
	Replaced bool   `json:"replaced"`
	// Previous is where a replaced link pointed, and PrevFileID the debrid_files row the
	// film or episode row was served by before (0: it was local), so a caller whose own
	// record then fails can put both back (Unlink).
	Previous   string `json:"previous,omitempty"`
	PrevFileID int64  `json:"prev_file_id,omitempty"`
}

// Errors linking answers with.
var (
	ErrLocalFile   = errors.New("a real file is at that library path; linking never replaces one")
	ErrForeignLink = errors.New("a link to something other than a TorBox mount is at that library path")
	ErrBadLink     = errors.New("that isn't a file Arrmada can link")
)

// LinkFile links one TorBox file at its library path and records it. Only while the switch
// is On or Paused (callers decide whether something new may go to TorBox: Paused means
// nothing new, but a relink of an existing file is fine).
func (s *Service) LinkFile(ctx context.Context, req LinkRequest) (LinkResult, error) {
	var res LinkResult
	if !s.Active(ctx) {
		return res, ErrOff
	}
	table, ok := req.Kind.table()
	if !ok || req.ID <= 0 {
		return res, fmt.Errorf("%w: no film or episode named", ErrBadLink)
	}
	lib := filepath.Clean(req.LibraryPath)
	if !filepath.IsAbs(lib) || req.LibraryPath == "" {
		return res, fmt.Errorf("%w: the library path must be a full path", ErrBadLink)
	}
	rel, ok := davRel(req.Item.ID, req.File.Name)
	if !ok || req.File.ID == "" {
		return res, fmt.Errorf("%w: TorBox item %q file %q", ErrBadLink, req.Item.ID, req.File.Name)
	}
	roots := s.Roots(ctx)
	if debridpath.Within(lib, roots) {
		return res, fmt.Errorf("%w: the library path is inside a TorBox mount", ErrBadLink)
	}

	// Where the link will point, decided before taking the lock: looking at TorBox's mount
	// can be slow, and nothing else may wait on the path for it.
	target := filepath.Join(roots.Arrmada, filepath.FromSlash(rel))
	if twin, ok := torboxTwin(roots.TorBox, req.Item.Name, req.File.Name, req.File.Size); ok {
		target = twin // TorBox's WebDAV already lists it: no need to depend on Arrmada at all
	}

	// Everything from the look at the library path to the record is done under its lock:
	// no repoint, delete or import changes it in between (debridpath.Lock).
	unlock := debridpath.Lock(lib)
	defer unlock()

	// What's at the library path now: nothing, or a debrid link (relinked). Anything else
	// stays as it is.
	prev := ""
	switch fi, err := os.Lstat(lib); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return res, err
	case fi.Mode()&fs.ModeSymlink == 0:
		return res, fmt.Errorf("%s: %w", filepath.Base(lib), ErrLocalFile)
	default:
		t, rerr := os.Readlink(lib)
		if rerr != nil {
			return res, rerr
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(lib), t)
		}
		if !debridpath.Within(t, roots) {
			return res, fmt.Errorf("%s: %w", filepath.Base(lib), ErrForeignLink)
		}
		prev = t
	}

	// The row must exist before anything is made; what serves it now is kept so a failed
	// record above can be put back.
	var prevSource string
	var prevFile int64
	if err := s.DB.QueryRowContext(ctx, `SELECT source, debrid_file_id FROM `+table+` WHERE id = ?`, req.ID).Scan(&prevSource, &prevFile); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return res, fmt.Errorf("%w: no %s with id %d", ErrBadLink, req.Kind, req.ID)
		}
		return res, err
	}
	if prevSource != "debrid" {
		prevFile = 0
	}

	// The link first, then the record. If the record can't be written the link is taken
	// back (or pointed back where it was), so neither is ever left without the other.
	if err := os.MkdirAll(filepath.Dir(lib), 0o755); err != nil {
		return res, err
	}
	if prev == "" {
		if err := os.Symlink(target, lib); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return res, fmt.Errorf("%s: %w", filepath.Base(lib), ErrLocalFile) // something appeared there meanwhile
			}
			return res, err
		}
	} else if err := debridpath.SwapLinkLocked(lib, prev, target); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return res, fmt.Errorf("%s: %w", filepath.Base(lib), ErrLocalFile)
		}
		return res, err
	}
	var fileRow int64
	err := func() error {
		s.cleanupMu.Lock() // not while a queued removal of this item is deciding (cleanup.go)
		defer s.cleanupMu.Unlock()
		return store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
			var err error
			fileRow, err = recordLink(ctx, tx, table, req, s.now().Unix())
			return err
		})
	}()
	s.bumpDAV()
	if err != nil {
		if prev == "" {
			undoLink(lib, target)
		} else {
			_ = debridpath.SwapLinkLocked(lib, target, prev)
		}
		return res, err
	}
	s.log().Info("debrid: linked a file served from TorBox", "path", lib, "torrent_id", req.Item.ID, "relinked", prev != "")
	return LinkResult{FileID: fileRow, Target: target, Replaced: prev != "", Previous: prev, PrevFileID: prevFile}, nil
}

// recordLink upserts the item and file rows and marks the film or episode row as served
// from TorBox, returning the debrid_files id.
func recordLink(ctx context.Context, tx *sql.Tx, table string, req LinkRequest, now int64) (int64, error) {
	fileRow, err := recordItemFile(ctx, tx, req, now)
	if err != nil {
		return 0, err
	}
	up, err := tx.ExecContext(ctx, `UPDATE `+table+` SET source = 'debrid', debrid_file_id = ? WHERE id = ?`, fileRow, req.ID)
	if err != nil {
		return 0, err
	}
	if n, _ := up.RowsAffected(); n != 1 {
		return 0, fmt.Errorf("%w: no %s with id %d", ErrBadLink, req.Kind, req.ID)
	}
	return fileRow, nil
}

// recordItemFile upserts req's item and file rows, returning the debrid_files id.
func recordItemFile(ctx context.Context, tx *sql.Tx, req LinkRequest, now int64) (int64, error) {
	var itemRow int64
	var status string
	var owned int
	err := tx.QueryRowContext(ctx, `SELECT id, status, owned FROM debrid_items WHERE provider = 'torbox' AND remote_id = ?`, req.Item.ID).Scan(&itemRow, &status, &owned)
	switch {
	// An item Arrmada didn't add is never removed from the account, so it's linked again
	// whatever its row says.
	case err == nil && owned == 1 && (status == itemDeleting || status == itemDeleted):
		// Being removed from the account (or just removed): this torrent id may be gone
		// any moment. The caller adds it again and links the new one.
		return 0, ErrItemRemoved
	case err == nil:
		_, err = tx.ExecContext(ctx, `UPDATE debrid_items SET info_hash = CASE WHEN ? <> '' THEN ? ELSE info_hash END,
			name = CASE WHEN ? <> '' THEN ? ELSE name END, last_seen_at = ?, status = 'ok' WHERE id = ?`,
			req.Item.Hash, normHash(req.Item.Hash), req.Item.Name, req.Item.Name, now, itemRow)
	case errors.Is(err, sql.ErrNoRows):
		var r sql.Result
		r, err = tx.ExecContext(ctx, `INSERT INTO debrid_items (provider, remote_id, info_hash, name, added_at, last_seen_at, status, owned)
			VALUES ('torbox', ?, ?, ?, ?, ?, 'ok', ?)`, req.Item.ID, normHash(req.Item.Hash), req.Item.Name, now, now, boolInt(!req.Reused))
		if err == nil {
			itemRow, err = r.LastInsertId()
		}
	}
	if err != nil {
		return 0, err
	}
	var fileRow int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM debrid_files WHERE item_id = ? AND remote_file_id = ?`, itemRow, req.File.ID).Scan(&fileRow)
	switch {
	case err == nil:
		_, err = tx.ExecContext(ctx, `UPDATE debrid_files SET path = ?, size = ? WHERE id = ?`, req.File.Name, req.File.Size, fileRow)
	case errors.Is(err, sql.ErrNoRows):
		var r sql.Result
		r, err = tx.ExecContext(ctx, `INSERT INTO debrid_files (item_id, remote_file_id, path, size) VALUES (?, ?, ?, ?)`,
			itemRow, req.File.ID, req.File.Name, req.File.Size)
		if err == nil {
			fileRow, err = r.LastInsertId()
		}
	}
	if err != nil {
		return 0, err
	}
	return fileRow, nil
}

// undoLink removes the link LinkFile just made at p, and only that.
func undoLink(p, target string) {
	if t, err := os.Readlink(p); err == nil && t == target {
		_ = os.Remove(p)
	}
}

// torboxTwin is the file's path under TorBox's own mount, when it's there with the right
// size. The path is mylist's files[].name; for a single file with no folder in its name it
// may also be under the item's name.
func torboxTwin(root, itemName, fileName string, size int64) (string, bool) {
	for _, c := range twinCandidates(root, itemName, fileName) {
		fi, err := os.Stat(c)
		if err == nil && fi.Mode().IsRegular() && size > 0 && fi.Size() == size {
			return c, true
		}
	}
	return "", false
}

func twinCandidates(root, itemName, fileName string) []string {
	if root == "" {
		return nil
	}
	name := strings.ReplaceAll(fileName, "\\", "/")
	if _, ok := davRel("x", name); !ok {
		return nil
	}
	out := []string{filepath.Join(root, filepath.FromSlash(name))}
	if !strings.Contains(name, "/") && safeSegment(itemName) {
		out = append(out, filepath.Join(root, itemName, name))
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
