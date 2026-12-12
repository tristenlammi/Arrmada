package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/store"
)

// Delete (Locally) onto another release (an equivalent): an admin frees the disk a film or
// episode uses when TorBox has a different release of it cached, one the title's quality
// profile accepts and ranks at least as high as the local file (the caller's gates, in
// internal/automation). The local file is replaced by a link to that release, named as an
// import of it would be, and its record becomes that release's.
//
// Every Phase 4 rule holds: admin only, the switch On, per-path locks, the journal and its
// recovery, the same-file checks, all the rows at a path or none. Every failure before the
// local file's delete leaves it exactly where and as it was. On top of an exact swap:
//
//   - The rows must read equivalent (not exact) with that release recorded for this file.
//   - Check (the caller's) probes the local file and the link before anything changes: the
//     same content (a video stream, the duration within 2% or 3 minutes, whichever is
//     smaller), a resolution no lower, and the profile's audio language rules. It answers
//     each row's new record: what an import of that release writes.
//   - The rows' old record is kept in the journal (Restore) and put back by any undo.
//   - When the new name is the local file's own, the swap is the exact swap (an atomic
//     exchange at the path). When it isn't (offloadMoved), the link is made at a temp name
//     beside the new path, placed there without replacing anything (a taken name stops it),
//     the rows recorded, and only then is the local file set aside beside its own path and
//     deleted the normal way. A crash anywhere in between is put right by the recovery:
//     while the local file is still at its path or beside it, it stays (or goes back) and
//     the rows and the link are undone.

// EquivalentSwap is the part of an OffloadRequest that makes it a swap onto another release.
type EquivalentSwap struct {
	// NewPath is where the link goes: the library path an import of the release would use.
	// The local file's own path when the name is the same.
	NewPath string
	// Check probes the local file and the link (at a temp name) and answers each row's new
	// record. Any error leaves the local file as it was.
	Check func(ctx context.Context, local, link string) ([]RowValues, error)
	// Manual is an admin's pick in Choose release (TorBox's manual picker): the rows may read
	// any cache state (the release was chosen, not found by the search), and Check runs the
	// picker's gates. Everything else is as for an equivalent: the locks, the journal, the
	// recovery, the normal delete.
	Manual bool
}

// state is the cache state the rows must read: equivalent, or any for a manual pick ("").
func (e *EquivalentSwap) state() string {
	if e.Manual {
		return ""
	}
	return CacheEquivalent
}

// ManualRuntimeTolerance is how far TorBox's copy's running time may be from the local
// file's for a manual pick (Choose release → TorBox), per film or episode. Looser than the
// search for other releases (SameContent: seconds), because the admin chose the release; a
// different episode or a different cut is still minutes off.
const ManualRuntimeTolerance = 2 * time.Minute

// SameRuntime checks a manually picked release's copy against the local file: it has a
// video stream, both lengths can be read, and they're within tol of each other.
func SameRuntime(local, copy Layout, tol time.Duration) error {
	if !copy.HasVideo() {
		return fmt.Errorf("%w: it has no video stream", ErrNotSameContent)
	}
	if local.Seconds <= 0 || copy.Seconds <= 0 {
		return fmt.Errorf("%w: its length can't be read", ErrNotSameContent)
	}
	if math.Abs(local.Seconds-copy.Seconds) > tol.Seconds() {
		return fmt.Errorf("%w: %s long here, %s on TorBox (more than %s apart)", ErrNotSameContent, length(local.Seconds), length(copy.Seconds), tol)
	}
	return nil
}

// RowValues is one row's columns: the new record Check answers, or the old one kept in the
// journal. The path column, has_file, source and debrid_file_id are Delete (Locally)'s to
// set and are left out of a new record.
type RowValues struct {
	Row  RowRef         `json:"row"`
	Cols map[string]any `json:"cols"`
}

// equivCols are the columns an equivalent's record may set (an import's), per table.
var equivCols = map[string]map[string]bool{
	"movies": {"media_json": true, "source_release": true, "converted_from_release": true, "converted_from_size": true,
		"upgrade_hold": true, "file_missing_since": true},
	"movie_versions": {"size_bytes": true, "media_json": true, "source_release": true, "converted_from_release": true,
		"converted_from_size": true, "upgrade_hold": true},
	"episodes": {"size_bytes": true, "source_release": true, "converted_from_release": true, "converted_from_size": true,
		"upgrade_hold": true},
}

// ErrPathTaken is an equivalent whose library name is already taken by something else.
var ErrPathTaken = errors.New("the new release's file name is already taken in the library")

// ErrNotSameContent is TorBox's copy failing the content check against the local file.
var ErrNotSameContent = errors.New("TorBox's copy doesn't look like the same film or episode")

// ProbeLayout reads a file's layout the way Delete (Locally) does (ffprobe, or the test's).
func (s *Service) ProbeLayout(ctx context.Context, path string) (Layout, error) {
	return s.probe(ctx, path)
}

// ResolutionRank is the layout's resolution class: 4 for 2160p, 3 for 1080p, 2 for 720p,
// 1 for anything smaller, 0 for no video size.
func (l Layout) ResolutionRank() int {
	w, h := l.Width, l.Height
	switch {
	case w <= 0 && h <= 0:
		return 0
	case w >= 3200 || h >= 2000:
		return 4
	case w >= 1800 || h >= 1000:
		return 3
	case w >= 1200 || h >= 700:
		return 2
	}
	return 1
}

// SameContent checks another release's copy against the local file: it has a video
// stream; its length is within 0.5% of the local file's, or 10 seconds for a film (5 for an
// episode) when that's more (a different cut, or a neighbouring episode, is minutes off);
// when both have more than one chapter, the same number of chapters; and its resolution
// isn't lower.
func SameContent(local, copy Layout, episode bool) error {
	if !copy.HasVideo() {
		return fmt.Errorf("%w: it has no video stream", ErrNotSameContent)
	}
	if local.Seconds <= 0 || copy.Seconds <= 0 {
		return fmt.Errorf("%w: its length can't be read", ErrNotSameContent)
	}
	floor := 10.0
	if episode {
		floor = 5
	}
	tol := math.Max(floor, 0.005*math.Max(local.Seconds, copy.Seconds))
	if math.Abs(local.Seconds-copy.Seconds) > tol {
		return fmt.Errorf("%w: %s long here, %s on TorBox", ErrNotSameContent, length(local.Seconds), length(copy.Seconds))
	}
	if local.Chapters > 1 && copy.Chapters > 1 && local.Chapters != copy.Chapters {
		return fmt.Errorf("%w: %d chapters here, %d on TorBox", ErrNotSameContent, local.Chapters, copy.Chapters)
	}
	if lr, cr := local.ResolutionRank(), copy.ResolutionRank(); cr == 0 || cr < lr {
		return fmt.Errorf("%w: its picture is smaller (%dx%d on TorBox, %dx%d here)", ErrNotSameContent, copy.Width, copy.Height, local.Width, local.Height)
	}
	return nil
}

// length is a duration in seconds as "1h52m3s".
func length(sec float64) string {
	return (time.Duration(sec * float64(time.Second))).Round(time.Second).String()
}

// lockPair takes the locks of two library paths in a fixed order (one lock when they're
// the same), so two swaps of the same pair never wait on each other in a circle.
func lockPair(a, b string) (unlock func()) {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return debridpath.Lock(a)
	}
	ps := []string{a, b}
	sort.Strings(ps)
	u1 := debridpath.Lock(ps[0])
	u2 := debridpath.Lock(ps[1])
	return func() { u2(); u1() }
}

// newRecord is the record vals gives row (an error when it gives none, or a column it may
// not set).
func newRecord(row RowRef, vals []RowValues) (map[string]any, error) {
	table, _, ok := rowTable(row.Kind)
	if !ok {
		return nil, ErrBadLink
	}
	for _, v := range vals {
		if v.Row != row {
			continue
		}
		for c := range v.Cols {
			if !equivCols[table][c] {
				return nil, fmt.Errorf("%w: %s.%s can't be set here", ErrBadLink, table, c)
			}
		}
		return v.Cols, nil
	}
	return nil, fmt.Errorf("%w: no record for %s %d", ErrBadLink, row.Kind, row.ID)
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// snapshotRows reads each row's columns that the record changes (vals' columns, the path,
// has_file, and the cache state the record's triggers reset), to put back on an undo.
func (s *Service) snapshotRows(ctx context.Context, rows []RowRef, vals []RowValues) ([]RowValues, error) {
	var out []RowValues
	for _, r := range rows {
		cols, err := newRecord(r, vals)
		if err != nil {
			return nil, err
		}
		table, pathCol, _ := rowTable(r.Kind)
		names := append(sortedKeys(cols), pathCol, "has_file", "cache_state", "cache_checked_at")
		q := `SELECT `
		for i, n := range names {
			if i > 0 {
				q += ", "
			}
			q += n
		}
		dest := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range dest {
			ptrs[i] = &dest[i]
		}
		if err := s.DB.QueryRowContext(ctx, q+` FROM `+table+` WHERE id = ?`, r.ID).Scan(ptrs...); err != nil {
			return nil, err
		}
		snap := map[string]any{}
		for i, n := range names {
			if b, ok := dest[i].([]byte); ok {
				dest[i] = string(b)
			}
			snap[n] = dest[i]
		}
		out = append(out, RowValues{Row: r, Cols: snap})
	}
	return out, nil
}

// dbValue turns a value read back from the journal's JSON into what it was: whole numbers
// as integers.
func dbValue(v any) any {
	if f, ok := v.(float64); ok && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
		return int64(f)
	}
	return v
}

// recordEquivRows records the rows at newPath, served by fileRow, with the release's record
// (vals), each only while it's still local at lib with size bytes recorded.
//
// state is the cache state each row must still read (equivalent; "" for a manual pick:
// any).
func (s *Service) recordEquivRows(ctx context.Context, rows []RowRef, lib, newPath string, fileRow, size int64, vals []RowValues, state string) error {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	return store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
		for _, r := range rows {
			cols, err := newRecord(r, vals)
			if err != nil {
				return err
			}
			table, pathCol, _ := rowTable(r.Kind)
			q := `UPDATE ` + table + ` SET `
			var args []any
			for _, c := range sortedKeys(cols) {
				q += c + ` = ?, `
				args = append(args, cols[c])
			}
			q += pathCol + ` = ?, has_file = 1, source = 'debrid', debrid_file_id = ?
				WHERE id = ? AND source = 'local' AND has_file = 1 AND ` + pathCol + ` = ? AND ` + sizeExpr(r.Kind) + ` = ?`
			args = append(args, newPath, fileRow, r.ID, lib, size)
			if state != "" {
				q += ` AND cache_state = ?`
				args = append(args, state)
			}
			up, err := tx.ExecContext(ctx, q, args...)
			if err != nil {
				return err
			}
			if n, _ := up.RowsAffected(); n != 1 {
				return fmt.Errorf("%s changed meanwhile: %w", filepath.Base(lib), ErrNotLocal)
			}
		}
		return nil
	})
}

// restoreRowsLocked puts back an equivalent's rows (e.Restore) that are still recorded as
// the swap left them (served by e.FileID). The caller holds cleanupMu.
func (s *Service) restoreRowsLocked(ctx context.Context, e journalEntry) error {
	var failed error
	for _, rv := range e.Restore {
		table, _, ok := rowTable(rv.Row.Kind)
		if !ok {
			continue
		}
		var cache []any
		q := `UPDATE ` + table + ` SET `
		var args []any
		for _, c := range sortedKeys(rv.Cols) {
			if c == "cache_state" || c == "cache_checked_at" {
				continue
			}
			if !equivCols[table][c] && c != "file_path" && c != "movie_file_path" && c != "has_file" {
				continue
			}
			q += c + ` = ?, `
			args = append(args, dbValue(rv.Cols[c]))
		}
		q += `source = 'local', debrid_file_id = 0 WHERE id = ? AND source = 'debrid' AND debrid_file_id = ?`
		args = append(args, rv.Row.ID, e.FileID)
		if restoreFault != nil {
			if err := restoreFault(); err != nil {
				failed = err
				continue
			}
		}
		up, err := s.DB.ExecContext(ctx, q, args...)
		if err != nil {
			s.log().Warn("debrid: couldn't put a row's record back", "path", e.Path, "err", err)
			failed = err
			continue
		}
		if n, _ := up.RowsAffected(); n != 1 {
			continue
		}
		// The record's triggers reset the cache state; it's what it was again, unless the
		// release it was found with has gone meanwhile (the daily prune): then unchecked.
		state, checked := rv.Cols["cache_state"], dbValue(rv.Cols["cache_checked_at"])
		if state == CacheEquivalent {
			var one int
			if err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM debrid_equivalents WHERE kind = ? AND row_id = ?`, string(rv.Row.Kind), rv.Row.ID).Scan(&one); err != nil {
				state, checked = CacheUnchecked, int64(0)
			}
		}
		cache = append(cache, state, checked, rv.Row.ID)
		if _, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET cache_state = ?, cache_checked_at = ? WHERE id = ?`, cache...); err != nil {
			s.log().Warn("debrid: couldn't put a row's cache state back", "path", e.Path, "err", err)
		}
	}
	return failed
}

// restoreFault, ourLinkFault and recordedFault are nil in the app: tests set them (through
// setRecoveryFaults in a _test.go file) to fail the record's restore, the recovery's look at
// the new path's link, or its look at the rows, as a database error would.
var restoreFault, ourLinkFault, recordedFault func() error

// offloadMoved is Offload for another release whose library name (newPath) isn't the local
// file's (lib): link placed at newPath, rows recorded, then the local file set aside and
// deleted the normal way.
func (s *Service) offloadMoved(ctx context.Context, req OffloadRequest, lib, newPath, target string) (res OffloadResult, err error) {
	eq := req.Equivalent
	roots := s.Roots(ctx)
	if debridpath.Within(newPath, roots) {
		return res, fmt.Errorf("%w: the new library path is inside a TorBox mount", ErrBadLink)
	}
	unlock := lockPair(lib, newPath)
	defer unlock()
	s.setRunning(lib, true)
	defer s.setRunning(lib, false)

	want, err := os.Lstat(lib)
	if err != nil || !want.Mode().IsRegular() {
		return res, fmt.Errorf("%s: %w", filepath.Base(lib), ErrNotLocal)
	}
	if req.Checked != nil && !debridpath.SameFile(want, req.Checked) {
		return res, fmt.Errorf("%s changed since it was checked: %w", filepath.Base(lib), ErrNotLocal)
	}
	if err := s.rowsLocalAt(ctx, req.Rows, lib, want.Size(), eq.state()); err != nil {
		return res, err
	}
	if _, err := os.Lstat(newPath); err == nil {
		return res, fmt.Errorf("%s: %w", filepath.Base(newPath), ErrPathTaken)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return res, err
	}
	// Another row recording the new name (even one whose file is missing) would end up on
	// this link.
	if taken, err := s.pathRecordedByOthers(ctx, newPath, req.Rows); err != nil {
		return res, err
	} else if taken {
		return res, fmt.Errorf("%s is recorded for another film or episode: %w", filepath.Base(newPath), ErrPathTaken)
	}

	fileRow, err := s.recordPending(ctx, req)
	if err != nil {
		return res, err
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { s.markPending(fileRow, false) }) }
	defer release()
	forget := func() {
		release()
		s.dropFile(fileRow)
	}
	// The new name's folder, made only now (after the cheap checks). It's never removed
	// again, even by an undo: an import may be about to use it, and an empty folder is
	// harmless.
	if err := os.MkdirAll(filepath.Dir(newPath), 0o755); err != nil {
		forget()
		return res, err
	}
	tmp, err := debridpath.MakeOffloadLink(newPath, target)
	if err != nil {
		forget()
		return res, err
	}
	pre := func(e error) (OffloadResult, error) {
		_ = debridpath.RemoveOffloadLink(tmp)
		forget()
		return OffloadResult{}, e
	}
	step("linked")
	if err := s.waitLink(ctx, tmp, req.File.Size); err != nil {
		return pre(err)
	}
	vals, err := eq.Check(ctx, lib, tmp)
	if err != nil {
		return pre(err)
	}
	step("probed")

	ctx = context.WithoutCancel(ctx)
	snap, err := s.snapshotRows(ctx, req.Rows, vals)
	if err != nil {
		return pre(err)
	}
	entry := journalEntry{Path: lib, Aside: tmp, NewPath: newPath, OldAside: debridpath.AsideName(lib), Target: target,
		Size: want.Size(), FileID: fileRow, Rows: req.Rows, Restore: snap, At: s.now().Unix()}
	if err := s.journal(ctx, &entry); err != nil {
		return pre(fmt.Errorf("write the journal: %w", err))
	}
	// The link is placed from here on, or may be (a fallback rename that failed part way
	// can leave it at the new path too). Anything that fails, panics included, goes through
	// the recovery: it takes back only our link, puts the rows and the local file back, and
	// keeps the journal entry when it can't finish.
	undo := true
	defer func() {
		r := recover()
		if !undo {
			if r != nil {
				panic(r)
			}
			return
		}
		if r != nil {
			s.log().Error("debrid: Delete (Locally) failed part way; putting the local file back", "path", lib, "panic", fmt.Sprint(r))
			err = fmt.Errorf("Delete (Locally) failed part way: %v", r)
		}
		release()
		if !s.recoverMovedLocked(ctx, entry) {
			s.log().Error("debrid: couldn't put things back after a failed Delete (Locally); the next sweep tries again", "path", lib)
			if fi, lerr := os.Lstat(lib); lerr == nil && debridpath.SameFile(fi, want) {
				err = fmt.Errorf("%w (the local file is at its path; its record is fixed on the next sweep)", err)
			} else {
				err = fmt.Errorf("%w (the local file is safe beside its path and will be put back)", err)
			}
		}
		res = OffloadResult{}
	}()
	if err = debridpath.PlaceLink(newPath, tmp, target); err != nil {
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("%s: %w", filepath.Base(newPath), ErrPathTaken)
		}
		return res, err
	}
	step("placed")
	if err = s.recordEquivRows(ctx, req.Rows, lib, newPath, fileRow, want.Size(), vals, eq.state()); err != nil {
		return res, err
	}
	step("recorded")
	if err = debridpath.SetAside(lib, entry.OldAside, want); err != nil {
		return res, err
	}
	step("aside")
	if err = req.Remove(entry.OldAside, lib); err != nil {
		return res, fmt.Errorf("the normal delete refused the local file: %w", err)
	}
	if fi, lerr := os.Lstat(entry.OldAside); lerr == nil && fi.Mode().IsRegular() {
		err = errors.New("the normal delete left the local file in place")
		return res, err
	}
	undo = false
	step("deleted")
	if jerr := s.journal(ctx, nil, lib); jerr != nil {
		// The swap is done; the entry left behind settles as done on the next sweep (the
		// original is gone and the rows are recorded at the new path).
		s.log().Warn("debrid: a finished Delete (Locally) is still in the journal; the next sweep clears it", "path", lib, "err", jerr)
	}
	s.bumpDAV()
	s.log().Info("debrid: deleted a local file; another release is served from TorBox now", "path", lib, "new_path", newPath,
		"torrent_id", req.Item.ID, "bytes", want.Size())
	return OffloadResult{FileID: fileRow, Target: target, Freed: want.Size(), Shared: debridpath.LinkCount(want) > 1}, nil
}

// pathRecordedByOthers reports whether a film track or episode other than rows records a
// file at p (has_file or not).
func (s *Service) pathRecordedByOthers(ctx context.Context, p string, rows []RowRef) (bool, error) {
	mine := map[RowRef]bool{}
	for _, r := range rows {
		mine[r] = true
	}
	for _, k := range []RowKind{RowMovie, RowVersion, RowEpisode} {
		table, col, _ := rowTable(k)
		q, err := s.DB.QueryContext(ctx, `SELECT id FROM `+table+` WHERE `+col+` = ?`, p)
		if err != nil {
			return false, err
		}
		for q.Next() {
			var id int64
			if err := q.Scan(&id); err != nil {
				q.Close()
				return false, err
			}
			if !mine[RowRef{Kind: k, ID: id}] {
				q.Close()
				return true, nil
			}
		}
		q.Close()
		if err := q.Err(); err != nil {
			return false, err
		}
	}
	return false, nil
}

// ourLinkAt reports whether p is the link a moved swap placed: a symlink to e.Target, or to
// a file of the same name under TorBox's own mount (the repoint moved it), and no row other
// than one this swap recorded (served by e.FileID) records p. A database error is an error,
// never a "no": the caller keeps the entry and looks again.
func (s *Service) ourLinkAt(ctx context.Context, e journalEntry, p string) (bool, error) {
	t, ok := debridpath.Target(p)
	if !ok {
		return false, nil
	}
	if ourLinkFault != nil {
		if err := ourLinkFault(); err != nil {
			return false, err
		}
	}
	twin := false
	if r, ok := debridpath.Current(); ok && r.TorBox != "" {
		twin = debridpath.Within(t, debridpath.Roots{TorBox: r.TorBox}) && filepath.Base(t) == filepath.Base(e.Target)
	}
	if filepath.Clean(t) != filepath.Clean(e.Target) && !twin {
		return false, nil
	}
	for _, k := range []RowKind{RowMovie, RowVersion, RowEpisode} {
		table, col, _ := rowTable(k)
		var n int
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE `+col+` = ? AND NOT (source = 'debrid' AND debrid_file_id = ?)`,
			p, e.FileID).Scan(&n); err != nil {
			return false, err
		} else if n > 0 {
			return false, nil
		}
	}
	return true, nil
}

// recoverMovedLocked puts right an equivalent's swap to another path that didn't finish
// (the caller holds both paths' locks). While the local file is at its path, or beside it
// (it goes back), everything is undone: the rows get their old record, our link at the new
// path and the temp link go, and the folders the swap made (while empty). With the local
// file gone and the rows recorded, the delete finished. It reports whether the entry is
// settled (and cleared).
func (s *Service) recoverMovedLocked(ctx context.Context, e journalEntry) bool {
	if !filepath.IsAbs(e.Path) || !filepath.IsAbs(e.NewPath) ||
		filepath.Dir(e.Aside) != filepath.Dir(e.NewPath) || !debridpath.IsAsideName(filepath.Base(e.Aside)) ||
		filepath.Dir(e.OldAside) != filepath.Dir(e.Path) || !debridpath.IsAsideName(filepath.Base(e.OldAside)) {
		s.log().Warn("debrid: ignored a Delete (Locally) journal entry that doesn't name its own temp files", "path", e.Path)
		s.journal(ctx, nil, e.Path)
		return true
	}
	li, lerr := os.Lstat(e.Path)
	if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
		s.noteStuck(e.Path, lerr)
		return false
	}
	atPath := lerr == nil && li.Mode().IsRegular() && li.Size() == e.Size
	if atPath {
		// A fallback rename that stopped after linking the file aside leaves a second name of
		// the very file beside it: that name goes, never the file.
		if ai, err := os.Lstat(e.OldAside); err == nil && ai.Mode().IsRegular() && os.SameFile(li, ai) {
			if err := os.Remove(e.OldAside); err != nil {
				s.noteStuck(e.Path, err)
				return false
			}
		}
	} else {
		aside, ferr := debridpath.FindAsideChecked(e.Path, e.OldAside, e.Size)
		switch {
		case ferr != nil:
			s.noteStuck(e.Path, ferr)
			return false
		case aside != "" && lerr == nil:
			s.log().Error("debrid: an interrupted Delete (Locally) left a local file beside its path, and another file is at the path now; it stays",
				"path", e.Path, "file", aside)
			s.noteStuck(e.Path, errors.New("the local file set aside is beside its path, and another file is at the path now"))
			return false
		case aside != "":
			if err := debridpath.PutBack(e.Path, aside, e.Size); err != nil {
				s.noteStuck(e.Path, fmt.Errorf("the local file is safe at %s but couldn't be put back: %w", filepath.Base(aside), err))
				return false
			}
			atPath = true
		case lerr == nil:
			s.log().Error("debrid: an interrupted Delete (Locally) left another file at its path and the original can't be found beside it; leaving both as they are",
				"path", e.Path)
			s.noteStuck(e.Path, errOriginalNotFound)
			return false
		}
	}
	recorded, err := s.movedRecorded(ctx, e)
	if err != nil {
		// Can't tell whether the rows moved: never settled on a guess.
		s.noteStuck(e.Path, fmt.Errorf("couldn't read the record: %w", err))
		return false
	}
	if !atPath && recorded {
		// The local file went the normal way after the rows were recorded: done.
		_ = debridpath.RemoveOffloadLink(e.Aside)
		if err := s.journal(ctx, nil, e.Path); err != nil {
			return false
		}
		s.noteStuck(e.Path, nil)
		return true
	}
	// The local file is at its path (or was never recorded away): undo the rest. Whose link
	// is at the new path is decided first, while the rows still say whether it's theirs; then
	// the rows get their old record, and only then does the link go, so a failure never
	// leaves a row on a removed link. Any failure keeps the entry for the next sweep.
	ours, err := s.ourLinkAt(ctx, e, e.NewPath)
	if err != nil {
		s.noteStuck(e.Path, fmt.Errorf("couldn't tell whose link is at the new path: %w", err))
		return false
	}
	if recorded {
		var rerr error
		func() {
			s.cleanupMu.Lock()
			defer s.cleanupMu.Unlock()
			rerr = s.restoreRowsLocked(ctx, e)
		}()
		if rerr != nil {
			s.noteStuck(e.Path, fmt.Errorf("the record couldn't be put back: %w", rerr))
			return false
		}
	}
	if ours {
		if err := debridpath.RemovePlacedLink(e.NewPath); err != nil {
			s.log().Warn("debrid: couldn't take back a Delete (Locally)'s link at its new path", "path", e.NewPath, "err", err)
			s.noteStuck(e.Path, err)
			return false
		}
	} else if _, ok := debridpath.Target(e.NewPath); ok {
		s.log().Warn("debrid: left a TorBox link at a Delete (Locally)'s new path that isn't this swap's", "path", e.NewPath)
	}
	s.dropFile(e.FileID)
	_ = debridpath.RemoveOffloadLink(e.Aside)
	if err := s.journal(ctx, nil, e.Path); err != nil {
		return false
	}
	s.noteStuck(e.Path, nil)
	if atPath {
		s.log().Warn("debrid: put back a local file a Delete (Locally) left unfinished", "path", e.Path)
	}
	return true
}

// movedRecorded reports whether any of a moved swap's rows is recorded at its new path,
// served by its TorBox file.
// A database error is an error, never a "no".
func (s *Service) movedRecorded(ctx context.Context, e journalEntry) (bool, error) {
	if recordedFault != nil {
		if err := recordedFault(); err != nil {
			return false, err
		}
	}
	for _, r := range e.Rows {
		table, col, ok := rowTable(r.Kind)
		if !ok {
			continue
		}
		var one int
		err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE id = ? AND source = 'debrid' AND debrid_file_id = ? AND `+col+` = ?`,
			r.ID, e.FileID, e.NewPath).Scan(&one)
		switch {
		case err == nil:
			return true, nil
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
	}
	return false, nil
}
