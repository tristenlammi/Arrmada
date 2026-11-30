package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/safego"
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
	// Marked: the bring-back marks and the paced searches are in place.
	Marked bool `json:"marked,omitempty"`
}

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
		_, err := s.SetState(ctx, StateOff)
		return err
	}
	t := turnOff{Mode: mode, StartedAt: s.now().Unix()}
	if cur != nil {
		t.StartedAt, t.Total, t.Marked = cur.StartedAt, cur.Total, cur.Marked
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
	s.turnWG.Add(1)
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
	if !s.Active(ctx) {
		_ = s.saveTurnOff(ctx, nil) // Off already: nothing to finish
		return
	}
	switch t.Mode {
	case TurnOffBringBack:
		if !t.Marked {
			if err := s.markAllBringBack(ctx); err != nil {
				s.log().Warn("debrid: couldn't mark TorBox's files to come back; trying again", "err", err)
				return
			}
			t.Marked = true
			if err := s.saveTurnOff(ctx, t); err != nil {
				s.log().Warn("debrid: couldn't save turning off", "err", err)
			}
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

// servedRows counts films and episodes served from TorBox.
func (s *Service) servedRows(ctx context.Context) int {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM movies WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid') +
		(SELECT COUNT(*) FROM episodes WHERE source = 'debrid')`).Scan(&n)
	return n
}

// markAllBringBack marks every film track and episode served from TorBox to come back
// locally, and their titles to be searched a few per sweep. Nothing touches a file.
func (s *Service) markAllBringBack(ctx context.Context) error {
	now := s.now().Unix()
	for _, q := range []string{
		`INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at)
			SELECT 'movie', id, 'movie', id, ? FROM movies WHERE source = 'debrid' ON CONFLICT (kind, row_id) DO NOTHING`,
		`INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at)
			SELECT 'version', id, 'movie', movie_id, ? FROM movie_versions WHERE source = 'debrid' ON CONFLICT (kind, row_id) DO NOTHING`,
		`INSERT INTO debrid_bring_back (kind, row_id, media, title_id, added_at)
			SELECT 'episode', id, 'series', series_id, ? FROM episodes WHERE source = 'debrid' ON CONFLICT (kind, row_id) DO NOTHING`,
	} {
		if _, err := s.DB.ExecContext(ctx, q, now); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`UPDATE movies SET search_paced = 1 WHERE id IN (SELECT title_id FROM debrid_bring_back WHERE media = 'movie')`,
		`UPDATE series SET search_paced = 1 WHERE id IN (SELECT title_id FROM debrid_bring_back WHERE media = 'series')`,
	} {
		if _, err := s.DB.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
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
		_ = safego.Call(s.log(), "debrid: drop a TorBox file", func() error {
			var err error
			ok, err = s.dropOne(ctx, r)
			if err != nil {
				s.log().Warn("debrid: couldn't drop a file served from TorBox; trying again later", "path", r.Path, "err", err)
			}
			return nil
		})
		if ok {
			dropped++
		}
		if r.Path != "" {
			dirs[filepath.Dir(r.Path)] = true
		}
	}
	// A set-aside link a failed removal left (links only, never a file).
	for d := range dirs {
		debridpath.SweepTemps(d, time.Minute)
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

// settleRow makes a row served from TorBox local, forgetting its TorBox file once unused.
func (s *Service) settleRow(ctx context.Context, table string, r servedRow) error {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	if _, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET source = 'local', debrid_file_id = 0 WHERE id = ? AND source = 'debrid'`, r.ID); err != nil {
		return err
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
	_ = s.saveTurnOff(ctx, nil)
	_ = s.Settings.Set(ctx, keyKeeperItems, "")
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
	return p
}
