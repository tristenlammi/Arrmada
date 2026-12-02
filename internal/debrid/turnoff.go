package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/safego"
	"github.com/tristenlammi/arrmada/internal/store"
)

// Turning TorBox off with films or episodes still served from it (Phase 5). The admin
// picks one of two ways, and the switch stays Paused ("turning off") until it's done:
//
//   - Bring them back locally: every file served from TorBox is marked to come back
//     (Phase 4's bring-back marks) and its title searched a few per sweep (search_paced).
//     Each link stays until its local file is imported. The switch reaches Off by itself
//     once nothing is served from TorBox; the admin can switch to dropping at any time.
//   - Drop them: each link is removed (only a debrid link, never a file), its film or
//     episode recorded as missing, so monitored titles are searched again once Off. Only
//     the items Arrmada added are removed from the TorBox account. Then Off.
//
// Both are resumable: the choice is saved first, and each step looks at what's there now,
// so a run a crash stopped carries on at start (and every repoint sweep).
//
// Off afterwards is Off as on main: no rows served from TorBox, no TorBox files or items
// recorded (bar the owner's items Arrmada forgot, which it never reads while Off), no
// bring-back marks, no tasks, no mount paths.

// The two ways of turning off.
const (
	TurnOffBringBack = "bring_back"
	TurnOffDrop      = "drop"
)

// keyTurnOff holds the chosen way while turning off (JSON, no secrets).
const keyTurnOff = "debrid.turn_off"

// Errors turning off answers with.
var (
	ErrTurningOff = errors.New("TorBox is turning off; to finish now, choose to drop the rest")
	ErrBadTurnOff = errors.New("choose bring_back or drop")
	ErrDropping   = errors.New("TorBox's files are already being dropped")
	ErrNoRecorder = errors.New("dropping TorBox files isn't available in this build")
)

type turnOff struct {
	Mode      string `json:"mode"`
	StartedAt int64  `json:"started_at"`
	Total     int    `json:"total"`
}

// dropping reports whether TorBox is turning off by dropping its files.
func (s *Service) dropping(ctx context.Context) bool {
	t := s.turnOffState(ctx)
	return t != nil && t.Mode == TurnOffDrop
}

// TurnOffStuck is a step of turning off that keeps failing: a file served from TorBox
// that can't be dropped, or an unfinished Delete (Locally). The admin can fix the cause;
// the next sweep tries again.
type TurnOffStuck struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// UnfinishedDelete is a Delete (Locally) a crash or a failure left unsettled (its journal
// entry). Forgettable means the original can't be found anywhere and the file at the path
// isn't it: only then may the admin forget it (ForgetUnfinishedDelete).
type UnfinishedDelete struct {
	Path        string `json:"path"`
	Error       string `json:"error,omitempty"`
	Forgettable bool   `json:"forgettable,omitempty"`
}

// noteStuck records (err non-nil) or clears a path's stuck step.
func (s *Service) noteStuck(path string, err error) {
	s.stuckMu.Lock()
	defer s.stuckMu.Unlock()
	if err == nil {
		delete(s.stuck, path)
		return
	}
	if s.stuck == nil {
		s.stuck = map[string]string{}
	}
	s.stuck[path] = plainError(err)
}

func (s *Service) stuckErr(path string) string {
	s.stuckMu.Lock()
	defer s.stuckMu.Unlock()
	return s.stuck[path]
}

// plainError is an error in plain words for the card.
func plainError(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "Arrmada isn't allowed to change this file or its folder (check the folder's permissions)"
	case errors.Is(err, errLibraryMissing):
		return "the library folder isn't there (is the drive or share mounted?)"
	}
	return err.Error()
}

// errLibraryMissing is a drop whose library folder itself isn't there: a missing file
// there proves nothing (the share may be unmounted), so it isn't dropped.
var errLibraryMissing = errors.New("the library folder isn't there")

// TurnOffProgress is turning off as the Debrid card shows it.
type TurnOffProgress struct {
	Mode      string `json:"mode"`
	StartedAt int64  `json:"started_at"`
	Total     int    `json:"total"` // films and episodes served from TorBox when it started
	Left      int    `json:"left"`  // still served from TorBox
	// NotSearched is how many of those left won't come back by themselves: they aren't
	// monitored (or their show's searching is off).
	NotSearched int `json:"not_searched,omitempty"`
	// Items is how many TorBox items are still being removed from the account (drop).
	Items int `json:"items,omitempty"`
	// Stuck is the files that keep failing to drop, with the last error.
	Stuck []TurnOffStuck `json:"stuck,omitempty"`
}

// DropRow is a film track or episode whose TorBox link turning off dropped: its record
// must say the file is gone (missing, and wanted when monitored).
type DropRow struct {
	Kind    RowKind
	ID      int64 // the movies / movie_versions / episodes row
	TitleID int64 // the film or show
	Season  int   // episodes
	Episode int
	Path    string
}

// SetDropRecorder hands the service what records a dropped file as gone (the coordinator:
// the movie and series services' own "file missing" records).
func (s *Service) SetDropRecorder(fn func(ctx context.Context, r DropRow) error) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	s.dropRecord = fn
}

func (s *Service) recorder() func(ctx context.Context, r DropRow) error {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	return s.dropRecord
}

// turnOffState is the way chosen, or nil when TorBox isn't turning off.
func (s *Service) turnOffState(ctx context.Context) *turnOff {
	if s.Settings == nil {
		return nil
	}
	raw := s.Settings.Get(ctx, keyTurnOff, "")
	if raw == "" {
		return nil
	}
	var t turnOff
	if json.Unmarshal([]byte(raw), &t) != nil || (t.Mode != TurnOffBringBack && t.Mode != TurnOffDrop) {
		return nil
	}
	return &t
}

func (s *Service) saveTurnOff(ctx context.Context, t *turnOff) error {
	raw := ""
	if t != nil {
		b, err := json.Marshal(t)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	return s.Settings.Set(ctx, keyTurnOff, raw)
}

// TurningOff reports whether TorBox is on its way to Off.
func (s *Service) TurningOff(ctx context.Context) bool {
	return s.Active(ctx) && s.turnOffState(ctx) != nil
}

// BeginTurnOff starts turning off the chosen way (bring_back or drop). With nothing served
// from TorBox it's Off at once. While bringing back, choosing drop switches to it; once
// dropping, bringing back isn't offered.
func (s *Service) BeginTurnOff(ctx context.Context, mode string) error {
	if !s.Active(ctx) {
		return ErrOff
	}
	if mode != TurnOffBringBack && mode != TurnOffDrop {
		return ErrBadTurnOff
	}
	if mode == TurnOffDrop && s.recorder() == nil {
		return ErrNoRecorder
	}
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	if !s.Active(ctx) {
		return ErrOff // Off since (finishIfDone): never back to Paused
	}
	cur := s.turnOffState(ctx)
	if cur != nil && cur.Mode == TurnOffDrop && mode == TurnOffBringBack {
		return ErrDropping
	}
	n, err := s.servedFiles(ctx)
	if err != nil {
		return err
	}
	s.RecoverOffloads(ctx)
	if n == 0 && !s.offloadsPending(ctx) {
		_, err := s.setStateLocked(ctx, StateOff)
		return err
	}
	t := turnOff{Mode: mode, StartedAt: s.now().Unix()}
	if cur != nil {
		t.StartedAt, t.Total = cur.StartedAt, cur.Total
	} else {
		t.Total = s.servedRows(ctx)
	}
	if err := s.saveTurnOff(ctx, &t); err != nil {
		return err
	}
	// Turning off is Paused meanwhile: nothing new goes to TorBox, the links keep playing.
	if s.State(ctx) != StatePaused {
		if err := s.Settings.Set(ctx, KeyState, string(StatePaused)); err != nil {
			return err
		}
		s.syncTask(ctx)
	}
	s.log().Info("debrid: turning off", "way", mode, "files", t.Total)
	s.continueSoon()
	return nil
}

// continueSoon runs the chosen way in the background.
func (s *Service) continueSoon() {
	s.turnWG.Add()
	go func() {
		defer s.turnWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		_ = safego.Call(s.log(), "debrid: turning off", func() error { s.ContinueTurnOff(ctx); return nil })
	}()
}

// WaitTurnOff waits for a background turn-off run (tests, shutdown).
func (s *Service) WaitTurnOff() { s.turnWG.Wait() }

// ContinueTurnOff does the chosen way's next step and reaches Off when nothing is left.
// It's what start-up and every repoint sweep call; one run at a time.
func (s *Service) ContinueTurnOff(ctx context.Context) {
	if !s.turnRun.CompareAndSwap(false, true) {
		return
	}
	defer s.turnRun.Store(false)
	t := s.turnOffState(ctx)
	if t == nil {
		return
	}
	if !s.ensurePausedForTurnOff(ctx) {
		return
	}
	switch t.Mode {
	case TurnOffBringBack:
		// Every pass: a row served since the last one (a request or a Delete (Locally) in
		// flight when turning off began) is marked too. Marking is idempotent.
		if err := s.markAllBringBack(ctx); err != nil {
			s.log().Warn("debrid: couldn't mark TorBox's files to come back; trying again", "err", err)
			return
		}
	case TurnOffDrop:
		s.dropAll(ctx)
		// The TorBox files nothing uses now are forgotten, and only Arrmada's own items are
		// removed from the account (deleteItem never removes one it didn't add).
		s.pruneOrphans(ctx)
		s.WaitCleanup()
	}
	s.finishIfDone(ctx)
}

// ensurePausedForTurnOff keeps the switch Paused while a turn-off is recorded: a crash or a
// race that left it On is put right. Off (reached meanwhile) drops the stale record. It
// reports whether turning off should carry on.
func (s *Service) ensurePausedForTurnOff(ctx context.Context) bool {
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	switch s.State(ctx) {
	case StateOff:
		if s.turnOffState(ctx) != nil {
			_ = s.saveTurnOff(ctx, nil)
		}
		return false
	case StateOn:
		if err := s.Settings.Set(ctx, KeyState, string(StatePaused)); err != nil {
			s.log().Warn("debrid: couldn't keep TorBox paused while turning off", "err", err)
			return false
		}
		s.syncTask(ctx)
		s.log().Warn("debrid: TorBox was on while turning off; paused it again")
	}
	return true
}

// servedRows counts films and episodes served from TorBox.
func (s *Service) servedRows(ctx context.Context) int {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM movies WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM episodes WHERE source = 'debrid')`).Scan(&n)
	return n
}

// markPacePending is a turn-off bring-back mark whose title isn't paced yet (added_at, a
// unix time for every other mark). A pass that stops before pacing leaves it pending, and
// the next pass paces it: no title is ever marked but left unsearched.
const markPacePending = -1

// markAllBringBack marks every film track and episode served from TorBox to come back
// locally, and their titles to be searched a few per sweep. Nothing touches a file. In one
// transaction: new marks are written pending, their titles paced, then the marks stamped.
// Only titles with new marks are paced, so a title already searched isn't put back in the
// queue every sweep.
func (s *Service) markAllBringBack(ctx context.Context) error {
	return store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at)
				SELECT 'movie', id, 'movie', id, ? FROM movies WHERE source = 'debrid' ON CONFLICT (kind, row_id) DO NOTHING`,
			`INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at)
				SELECT 'version', id, 'movie', movie_id, ? FROM movie_versions WHERE source = 'debrid' ON CONFLICT (kind, row_id) DO NOTHING`,
			`INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at)
				SELECT 'episode', id, 'series', series_id, ? FROM episodes WHERE source = 'debrid' ON CONFLICT (kind, row_id) DO NOTHING`,
		} {
			if _, err := tx.ExecContext(ctx, q, markPacePending); err != nil {
				return err
			}
		}
		for _, q := range []string{
			`UPDATE movies SET search_paced = 1 WHERE id IN (SELECT title_id FROM debrid_bring_back WHERE media = 'movie' AND added_at = ?)`,
			`UPDATE series SET search_paced = 1 WHERE id IN (SELECT title_id FROM debrid_bring_back WHERE media = 'series' AND added_at = ?)`,
		} {
			if _, err := tx.ExecContext(ctx, q, markPacePending); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE debrid_bring_back SET added_at = ? WHERE added_at = ?`, s.now().Unix(), markPacePending)
		return err
	})
}

// servedRow is a film track or episode served from TorBox.
type servedRow struct {
	DropRow
	file int64
}

func (s *Service) servedList(ctx context.Context) ([]servedRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT 'movie', id, id, 0, 0, movie_file_path, debrid_file_id FROM movies WHERE source = 'debrid'
		UNION ALL SELECT 'version', id, movie_id, 0, 0, file_path, debrid_file_id FROM movie_versions WHERE source = 'debrid'
		UNION ALL SELECT 'episode', id, series_id, season_number, episode_number, file_path, debrid_file_id FROM episodes WHERE source = 'debrid'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []servedRow
	for rows.Next() {
		var r servedRow
		var kind string
		if err := rows.Scan(&kind, &r.ID, &r.TitleID, &r.Season, &r.Episode, &r.Path, &r.file); err != nil {
			return nil, err
		}
		r.Kind = RowKind(kind)
		out = append(out, r)
	}
	return out, rows.Err()
}

// dropAll drops every film track and episode served from TorBox (dropOne).
func (s *Service) dropAll(ctx context.Context) {
	list, err := s.servedList(ctx)
	if err != nil {
		s.log().Warn("debrid: couldn't list the files served from TorBox; trying again", "err", err)
		return
	}
	dirs := map[string]bool{}
	dropped := 0
	for _, r := range list {
		if ctx.Err() != nil {
			return
		}
		var ok bool
		var derr error
		if perr := safego.Call(s.log(), "debrid: drop a TorBox file", func() error {
			ok, derr = s.dropOne(ctx, r)
			return nil
		}); perr != nil {
			derr = perr
		}
		if derr != nil {
			s.log().Warn("debrid: couldn't drop a file served from TorBox; trying again later", "path", r.Path, "err", derr)
		}
		if r.Path != "" {
			s.noteStuck(r.Path, derr)
		}
		if ok {
			dropped++
		}
		if r.Path != "" {
			dirs[filepath.Dir(r.Path)] = true
		}
	}
	// A set-aside link a failed removal left (links only, never a file; each under its
	// path's lock, so a link an import has set aside right now is never taken). No age
	// limit: nothing of TorBox's may be left beside a library file once Off.
	for d := range dirs {
		debridpath.SweepTemps(d, 0)
	}
	if dropped > 0 {
		s.log().Info("debrid: dropped files served from TorBox", "files", dropped)
	}
}

// dropOne drops one film track or episode served from TorBox, under its path's lock:
//  1. the debrid link at its path is removed (DropLinkLocked: only that link; a regular
//     file there means a local copy arrived, and the row just becomes local, the file
//     untouched; any other link or folder is left alone too);
//  2. the record says the file is gone (the drop recorder), so it's missing and wanted;
//  3. the row is local, and its TorBox file forgotten once unused (its item removed from
//     the account later, and only if Arrmada added it).
//
// A crash after 1 leaves the row served from TorBox with nothing at its path, and the next
// run carries on from 2; after 2, from 3.
func (s *Service) dropOne(ctx context.Context, r servedRow) (bool, error) {
	table, _, ok := rowTable(r.Kind)
	if !ok {
		return false, nil
	}
	if r.Path != "" {
		unlock := debridpath.Lock(r.Path)
		defer unlock()
		fi, err := os.Lstat(r.Path)
		switch {
		case err == nil && fi.Mode()&fs.ModeSymlink != 0:
			if _, isDebrid := debridpath.Target(r.Path); !isDebrid {
				// A link to something that isn't TorBox's: not Arrmada's to remove.
				return false, s.settleRow(ctx, table, r)
			}
			if _, err := debridpath.DropLinkLocked(r.Path); err != nil {
				return false, err
			}
			if fi2, err := os.Lstat(r.Path); err == nil && fi2.Mode()&fs.ModeSymlink == 0 {
				// A real file took the link's place meanwhile (Detach put it back): local now.
				return false, s.settleRow(ctx, table, r)
			}
		case err == nil:
			// A local file (or a folder) is at the path: the row is local now. Never touched.
			return false, s.settleRow(ctx, table, r)
		case !errors.Is(err, fs.ErrNotExist):
			return false, err
		case s.libraryMissing(ctx, r.Path):
			// Nothing at the path because the library itself isn't there (an unmounted
			// share): that proves nothing, so the row isn't dropped.
			return false, errLibraryMissing
		}
		rec := s.recorder()
		if rec == nil {
			return false, ErrNoRecorder
		}
		if err := rec(ctx, r.DropRow); err != nil {
			return false, err
		}
	}
	return true, s.settleRow(ctx, table, r)
}

// libraryMissing reports whether p's library looks unmounted: the library folder holding
// p (one of Protected's) is missing or empty, or p's own folder (the title's or season's)
// is missing. Then a missing file there proves nothing. A path under no known library
// folder isn't judged (false).
func (s *Service) libraryMissing(ctx context.Context, p string) bool {
	root := ""
	if s.Protected != nil {
		for _, c := range s.Protected(ctx) {
			c = filepath.Clean(strings.TrimSpace(c))
			if c == "" || c == "." || c == string(filepath.Separator) {
				continue
			}
			if strings.HasPrefix(p, c+string(filepath.Separator)) && len(c) > len(root) {
				root = c
			}
		}
	}
	if root == "" {
		return false
	}
	es, err := os.ReadDir(root)
	if err != nil || len(es) == 0 {
		return true // gone, unreadable, or an empty mount point
	}
	_, err = os.Stat(filepath.Dir(p))
	return err != nil
}

// settleRow makes a row served from TorBox local, forgetting its TorBox file once unused.
// Only while the row still records the path that was looked at (and is still served from
// TorBox): a row an import moved elsewhere meanwhile is left to its own record.
func (s *Service) settleRow(ctx context.Context, table string, r servedRow) error {
	_, col, _ := rowTable(r.Kind)
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	q := `UPDATE ` + table + ` SET source = 'local', debrid_file_id = 0 WHERE id = ? AND source = 'debrid'`
	args := []any{r.ID}
	if col != "" {
		// The path looked at, or none (the drop recorder cleared it just now).
		q += ` AND (` + col + ` = ? OR ` + col + ` = '')`
		args = append(args, r.Path)
	}
	res, err := s.DB.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_bring_back WHERE kind = ? AND row_id = ?`, string(r.Kind), r.ID); err != nil {
		return err
	}
	if r.file > 0 {
		return s.dropUnusedFileLocked(ctx, r.file)
	}
	return nil
}

// finishIfDone switches TorBox Off once nothing is left of it: no file served from it, no
// TorBox file or item recorded (bar removals done and the owner's items it forgot).
func (s *Service) finishIfDone(ctx context.Context) bool {
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	if !s.Active(ctx) || s.turnOffState(ctx) == nil {
		return false
	}
	// No keeper run may be going across the Off write; one that is waits for the next sweep.
	if !s.keepMu.TryLock() {
		return false
	}
	defer s.keepMu.Unlock()
	n, err := s.servedFiles(ctx)
	if err != nil || n > 0 {
		return false
	}
	// An interrupted Delete (Locally) is put right first: its local file must be back (or
	// gone the normal way) before Off, which never looks at the journal again.
	s.RecoverOffloads(ctx)
	if s.offloadsPending(ctx) {
		return false
	}
	for _, q := range []string{
		`DELETE FROM debrid_bring_back`,
		`DELETE FROM debrid_items WHERE status = 'deleted'`,
	} {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			s.log().Warn("debrid: couldn't tidy up on the way to Off", "err", err)
			return false
		}
	}
	if err := s.Settings.Set(ctx, KeyState, string(StateOff)); err != nil {
		s.log().Warn("debrid: couldn't switch TorBox off", "err", err)
		return false
	}
	s.clearOffNotes(ctx)
	s.keepCtxMu.Lock()
	if s.keepCancel != nil {
		s.keepCancel() // a run that starts after this sees Off at once
		s.keepCtx, s.keepCancel = nil, nil
	}
	s.keepCtxMu.Unlock()
	s.syncTask(ctx)
	s.log().Info("debrid: switch changed", "from", string(StatePaused), "to", string(StateOff), "after", "turning off")
	return true
}

// TurnOffProgress is how far turning off has got, or nil when it isn't.
func (s *Service) TurnOffProgress(ctx context.Context) *TurnOffProgress {
	t := s.turnOffState(ctx)
	if t == nil || !s.Active(ctx) {
		return nil
	}
	p := &TurnOffProgress{Mode: t.Mode, StartedAt: t.StartedAt, Total: t.Total, Left: s.servedRows(ctx)}
	if p.Left > p.Total {
		p.Total = p.Left
	}
	if t.Mode == TurnOffBringBack {
		_ = s.DB.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM movies WHERE source = 'debrid' AND monitored = 0) +
			(SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid' AND monitored = 0) +
			(SELECT COUNT(*) FROM episodes e JOIN series sr ON sr.id = e.series_id
				LEFT JOIN seasons sn ON sn.series_id = e.series_id AND sn.season_number = e.season_number
				WHERE e.source = 'debrid' AND (e.monitored = 0 OR sr.monitored = 0 OR COALESCE(sn.monitored, 1) = 0))`).Scan(&p.NotSearched)
	} else {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_items WHERE status NOT IN ('deleted', 'forgotten')`).Scan(&p.Items)
	}
	if list, err := s.servedList(ctx); err == nil {
		for _, r := range list {
			if e := s.stuckErr(r.Path); e != "" && r.Path != "" {
				p.Stuck = append(p.Stuck, TurnOffStuck{Path: r.Path, Error: e})
			}
		}
	}
	return p
}
