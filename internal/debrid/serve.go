package debrid

import (
	"context"
	"crypto/rand"

	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Serving (Phase 2): where debrid-backed files live and who may read them.
//
//   - Two read-only rclone mounts, at the same paths in Arrmada's and the media server's
//     containers: Arrmada's own WebDAV (internal/debrid/dav, instant, needs Arrmada) and
//     TorBox's (independent of Arrmada, ~15 min behind). Their paths are settings,
//     defaulting to /mnt/debrid/arrmada and /mnt/debrid/torbox.
//   - While the switch is On or Paused those paths are handed to internal/debrid/debridpath,
//     which is how the importer, the scans, Convert and Subtitles recognise a debrid file.
//     Off, they're cleared, so all of that behaves as if debrid didn't exist.
//   - Arrmada's WebDAV signs rclone in with HTTP Basic: user "arrmada" and a random
//     password made the first time the switch goes On or Paused (a hidden provider
//     credential, shown to an admin on the Debrid card only).

// Settings keys for the mounts (no secrets).
const (
	KeyMountArrmada = "debrid.mount_arrmada"
	KeyMountTorBox  = "debrid.mount_torbox"
)

// MountKeyID is the WebDAV password's id among the provider credentials (apikeys).
const MountKeyID = "torbox_mount"

// MountUser is the WebDAV user name.
const MountUser = "arrmada"

// DAVPath is where Arrmada serves its WebDAV (internal/httpapi mounts it there).
const DAVPath = "/dav/debrid/"

// Roots are the mounts as configured (defaults when unset).
func (s *Service) Roots(ctx context.Context) debridpath.Roots {
	r := debridpath.Roots{Arrmada: debridpath.DefaultArrmada, TorBox: debridpath.DefaultTorBox}
	if s.Settings == nil {
		return r
	}
	if v := strings.TrimSpace(s.Settings.Get(ctx, KeyMountArrmada, "")); v != "" {
		r.Arrmada = v
	}
	if v := strings.TrimSpace(s.Settings.Get(ctx, KeyMountTorBox, "")); v != "" {
		r.TorBox = v
	}
	return r
}

// Mount is what the Debrid card shows for setting up rclone.
type Mount struct {
	ArrmadaRoot string `json:"arrmada_root"`
	TorBoxRoot  string `json:"torbox_root"`
	Path        string `json:"path"` // the WebDAV's path on Arrmada's address
	User        string `json:"user"`
	Password    string `json:"password"`
}

// MountInfo is the mounts and the WebDAV login, for an admin setting up rclone. Only while
// the switch is On or Paused.
func (s *Service) MountInfo(ctx context.Context) (Mount, error) {
	if !s.Active(ctx) {
		return Mount{}, ErrOff
	}
	r := s.Roots(ctx)
	return Mount{ArrmadaRoot: r.Arrmada, TorBoxRoot: r.TorBox, Path: DAVPath, User: MountUser, Password: s.ensureMountPassword(ctx)}, nil
}

// SetRoots changes where the mounts are. Both must be absolute, different and not inside
// each other. Links already made keep pointing where they did.
func (s *Service) SetRoots(ctx context.Context, arrmada, torbox string) error {
	if !s.Active(ctx) {
		return ErrOff
	}
	a, t := path.Clean(strings.TrimSpace(arrmada)), path.Clean(strings.TrimSpace(torbox))
	if err := s.validateRoots(ctx, a, t); err != nil {
		return err
	}
	if err := s.Settings.Set(ctx, KeyMountArrmada, a); err != nil {
		return err
	}
	if err := s.Settings.Set(ctx, KeyMountTorBox, t); err != nil {
		return err
	}
	s.syncServing(ctx)
	return nil
}

// validateRoots checks two mount folders: full paths, separate, and never a library
// folder, a downloads folder or the app's data folder, nor inside or around one (everything
// under a mount reads as TorBox's).
func (s *Service) validateRoots(ctx context.Context, a, t string) error {
	if !path.IsAbs(a) || !path.IsAbs(t) || a == "/" || t == "/" {
		return errors.New("both mount folders must be full paths, like /mnt/debrid/arrmada")
	}
	if overlaps(a, t) {
		return errors.New("the two mount folders must be separate")
	}
	if s.Protected == nil {
		return nil
	}
	for _, p := range s.Protected(ctx) {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		p = path.Clean(strings.ReplaceAll(p, "\\", "/"))
		for _, m := range []string{a, t} {
			if overlaps(m, p) {
				return fmt.Errorf("the TorBox mount folder %s overlaps %s, one of Arrmada's library, downloads or data folders: change one of them", m, p)
			}
		}
	}
	return nil
}

// CheckRoots checks the mount folders in use (the defaults included) against the library,
// downloads and data folders as they are now. A problem is flagged (the Debrid card shows
// it, the log says it), never acted on: serving goes on as it was.
func (s *Service) CheckRoots(ctx context.Context) error {
	r := s.Roots(ctx)
	return s.validateRoots(ctx, path.Clean(r.Arrmada), path.Clean(r.TorBox))
}

// overlaps reports whether a and b are the same folder or one is inside the other.
func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/") || b == "/" || a == "/"
}

// DAVLogin is the WebDAV's user and password; the password is "" while the switch is Off
// (so nobody can sign in).
func (s *Service) DAVLogin(ctx context.Context) (string, string) {
	if !s.Active(ctx) || s.Keys == nil {
		return MountUser, ""
	}
	return MountUser, s.Keys.Value(ctx, MountKeyID)
}

// ensureMountPassword returns the WebDAV password, making one the first time.
func (s *Service) ensureMountPassword(ctx context.Context) string {
	if s.Keys == nil {
		return ""
	}
	if v := s.Keys.Value(ctx, MountKeyID); v != "" {
		return v
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		s.log().Warn("debrid: couldn't make the mount password", "err", err)
		return ""
	}
	pw := hex.EncodeToString(b)
	if err := s.Keys.Set(ctx, MountKeyID, pw); err != nil {
		s.log().Warn("debrid: couldn't save the mount password", "err", err)
		return ""
	}
	return pw
}

// SetPathsEarly tells debridpath the mounts as soon as the service exists at boot, before
// any background work starts, when the switch is On or Paused: a library sweep that starts
// before AttachServing (Convert's warm cache, the subtitle passes) must already see a
// served film as TorBox's and leave it alone. Only the paths are set; the hooks and the
// rest of serving follow in AttachServing. Off, nothing is set (and nothing is read).
func (s *Service) SetPathsEarly(ctx context.Context) {
	if s.Active(ctx) {
		debridpath.Set(s.Roots(ctx))
	}
}

// syncServing makes debridpath match the switch: the mounts and the delete hook while On
// or Paused, nothing while Off.
func (s *Service) syncServing(ctx context.Context) {
	if !s.Active(ctx) {
		debridpath.Clear()
		debridpath.SetUnlinkHook(nil)
		debridpath.SetMissingHook(nil)
		return
	}
	s.ensureMountPassword(ctx)
	if err := s.CheckRoots(ctx); err != nil {
		s.log().Error("debrid: "+err.Error(), "fix", "Settings → Connections → Debrid (TorBox)")
	}
	debridpath.Set(s.Roots(ctx))
	debridpath.SetUnlinkHook(s.onUnlinked)
	// A debrid link found pointing at nothing: TorBox may have removed its item, so the
	// keeper looks soon.
	debridpath.SetMissingHook(func(string) { s.KickKeeper() })
}

// DAVFile is one file Arrmada's WebDAV lists: a TorBox file Arrmada has linked.
type DAVFile struct {
	Key     int64  // debrid_files.id
	Path    string // "<torrent id>/<path inside the item>", as served under the mount
	Size    int64
	ModTime time.Time
	ItemID  string // TorBox's torrent id
	FileID  string // TorBox's file id
}

// DAVFiles is every file Arrmada has linked, for the WebDAV listing. Nothing else in the
// account is listed.
func (s *Service) DAVFiles(ctx context.Context) ([]DAVFile, error) {
	if !s.Active(ctx) {
		return nil, ErrOff
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT f.id, i.remote_id, f.remote_file_id, f.path, f.size, i.added_at
		FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id
		WHERE i.remote_id <> '' AND f.path <> ''
		ORDER BY f.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DAVFile
	for rows.Next() {
		var f DAVFile
		var p string
		var added int64
		if err := rows.Scan(&f.Key, &f.ItemID, &f.FileID, &p, &f.Size, &added); err != nil {
			return nil, err
		}
		rel, ok := davRel(f.ItemID, p)
		if !ok {
			continue
		}
		f.Path, f.ModTime = rel, time.Unix(added, 0).UTC()
		out = append(out, f)
	}
	return out, rows.Err()
}

// DAVLink is a fresh TorBox link for one file (the WebDAV caches it).
func (s *Service) DAVLink(ctx context.Context, itemID, fileID string) (SecretURL, error) {
	if !s.Active(ctx) {
		return SecretURL{}, ErrOff
	}
	if s.Provider == nil {
		return SecretURL{}, ErrNoKey
	}
	u, err := s.Provider.Link(ctx, itemID, fileID)
	if err != nil && ctx.Err() == nil {
		s.KickKeeper() // the item may be gone from the account
	}
	return u, err
}

// davRel is a file's path inside Arrmada's mount: the torrent id, then its path inside the
// item as TorBox lists it. The id keeps two items of the same name apart. Anything that
// isn't a plain relative path is refused.
func davRel(itemID, filePath string) (string, bool) {
	if !safeSegment(itemID) {
		return "", false
	}
	p := strings.ReplaceAll(filePath, "\\", "/")
	if p == "" || strings.HasPrefix(p, "/") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return itemID + "/" + p, true
}

func safeSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00")
}

// ServedFigure is the dashboard's "served from TorBox" line.
type ServedFigure struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// Served counts the films and episodes served from TorBox and their size. Those bytes are
// TorBox's, never local used space.
func (s *Service) Served(ctx context.Context) (ServedFigure, error) {
	var f ServedFigure
	if !s.Active(ctx) {
		return f, ErrOff
	}
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(f.size), 0) FROM (
		SELECT debrid_file_id FROM movies WHERE source = 'debrid' AND debrid_file_id > 0
		UNION ALL SELECT debrid_file_id FROM movie_versions WHERE source = 'debrid' AND debrid_file_id > 0
		UNION ALL SELECT debrid_file_id FROM episodes WHERE source = 'debrid' AND debrid_file_id > 0
	) t JOIN debrid_files f ON f.id = t.debrid_file_id`).Scan(&f.Files, &f.Bytes)
	return f, err
}
