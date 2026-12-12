package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/safego"
)

// Tidying up after a debrid link is deleted (debridpath's unlink hook): the films and
// episodes recorded at that path become local again (with no file, which the delete itself
// records), a TorBox file nothing uses is forgotten, and its item is removed from the
// TorBox account once none of its files is used.
//
// An item's removal goes: 'ok' -> 'deleting' (marked under cleanupMu, so LinkFile refuses
// it from then on) -> the TorBox call, in the background and without the lock -> 'deleted'
// once TorBox confirms or says it hasn't got it. A 'deleted' row is a tombstone for a day,
// so a LinkFile holding that torrent id from just before can't record it as if it were
// still in the account. A removal that keeps failing is retried by every repoint sweep, and
// after MaxDeleteAttempts (or as soon as the account's list no longer has it) the row is
// dropped anyway; the Debrid card lists those failures so the admin can remove the item on
// torbox.app.

// Item statuses besides the 'ok' | 'missing' | 'lost' of the schema.
const (
	itemDeleting = "deleting"
	itemDeleted  = "deleted"
	// itemForgotten: an item Arrmada didn't add (owned = 0) whose files nothing uses any
	// more. It stays in the account and its row stays too, for good, so Arrmada always
	// knows that torrent id isn't its own: never removed, never a tombstone a request
	// would add around, never counted as Arrmada's (the Off guard ignores it).
	itemForgotten = "forgotten"
)

// MaxDeleteAttempts is how many failed removals of an item it takes to stop tracking it.
const MaxDeleteAttempts = 5

// keyCleanup holds removals that failed (JSON, no secrets).
const keyCleanup = "debrid.cleanup_failures"

// ErrItemRemoved is a link to a TorBox item Arrmada is removing (or just removed) from the
// account: add it to the account again first.
var ErrItemRemoved = errors.New("that TorBox item is being removed from the account; add it again first")

// CleanupFailure is a TorBox item Arrmada couldn't remove from the account.
type CleanupFailure struct {
	TorrentID string `json:"torrent_id"`
	Name      string `json:"name"`
	Attempts  int    `json:"attempts"`
	Error     string `json:"error"`
	At        int64  `json:"at"` // unix seconds of the last try
	// Dropped: Arrmada stopped tracking it (too many tries); it may still be in the account.
	Dropped bool `json:"dropped,omitempty"`
}

// onUnlinked hears that the debrid link at libPath (pointing at target) was deleted for good.
func (s *Service) onUnlinked(libPath, target string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.forgetLink(ctx, libPath, target); err != nil {
		s.log().Warn("debrid: couldn't tidy up after a deleted link", "path", libPath, "err", err)
	}
	s.bumpDAV()
}

// forgetLink makes the rows recorded at libPath local again and forgets the TorBox file
// the removed link pointed at. When the link's target names a TorBox file Arrmada
// recorded, only rows served by that file are changed: an upgrade that linked a new file
// for the row before the old link at the old path went (Phase 3) keeps its new record.
func (s *Service) forgetLink(ctx context.Context, libPath, target string) error {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	refs := []struct{ table, col string }{{"movies", "movie_file_path"}, {"movie_versions", "file_path"}, {"episodes", "file_path"}}
	fileIDs := map[int64]bool{}
	removed, known := s.fileForTarget(ctx, target)
	if known {
		fileIDs[removed] = true
	}
	for _, r := range refs {
		rows, err := s.DB.QueryContext(ctx, `SELECT debrid_file_id FROM `+r.table+` WHERE source = 'debrid' AND `+r.col+` = ?`, libPath)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil && id > 0 && (!known || id == removed) {
				fileIDs[id] = true
			}
		}
		rows.Close()
		q := `UPDATE ` + r.table + ` SET source = 'local', debrid_file_id = 0 WHERE source = 'debrid' AND ` + r.col + ` = ?`
		args := []any{libPath}
		if known {
			q += ` AND debrid_file_id = ?`
			args = append(args, removed)
		}
		if _, err := s.DB.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	for id := range fileIDs {
		if err := s.dropUnusedFileLocked(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// fileForTarget is the debrid_files row a link's target names: <Arrmada's mount>/<torrent
// id>/<path>, or under TorBox's mount <path> or <item name>/<path>. ok is false when the
// target names none (or isn't known).
func (s *Service) fileForTarget(ctx context.Context, target string) (int64, bool) {
	if target == "" {
		return 0, false
	}
	roots := s.Roots(ctx)
	rel := func(root string) (string, bool) {
		if root == "" {
			return "", false
		}
		r, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
		if err != nil || r == "." || strings.HasPrefix(r, "..") {
			return "", false
		}
		return filepath.ToSlash(r), true
	}
	var id int64
	if r, ok := rel(roots.Arrmada); ok {
		remote, path, cut := strings.Cut(r, "/")
		if !cut {
			return 0, false
		}
		err := s.DB.QueryRowContext(ctx, `SELECT f.id FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id
			WHERE i.provider = 'torbox' AND i.remote_id = ? AND f.path = ?`, remote, path).Scan(&id)
		return id, err == nil
	}
	if r, ok := rel(roots.TorBox); ok {
		// TorBox's mount is by name: two recorded files at one name can't be told apart,
		// and then it's not known which one went.
		rows, err := s.DB.QueryContext(ctx, `SELECT f.id FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id
			WHERE i.provider = 'torbox' AND (f.path = ? OR (i.name || '/' || f.path) = ?) LIMIT 2`, r, r)
		if err != nil {
			return 0, false
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			if rows.Scan(&id) == nil {
				n++
			}
		}
		return id, n == 1
	}
	return 0, false
}

// fileInUse reports whether any film or episode still uses debrid file id.
func (s *Service) fileInUse(ctx context.Context, id int64) (bool, error) {
	if s.isPending(id) {
		return true, nil // a Delete (Locally) is swapping it in right now
	}
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM movies WHERE source = 'debrid' AND debrid_file_id = ?) +
		(SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid' AND debrid_file_id = ?) +
		(SELECT COUNT(*) FROM episodes WHERE source = 'debrid' AND debrid_file_id = ?)`, id, id, id).Scan(&n)
	return n > 0, err
}

// dropUnusedFileLocked forgets a debrid file nothing uses and, once its item has no files
// left, marks the item 'deleting' and queues its removal. The caller holds cleanupMu, which
// LinkFile's record also takes, so a link can't be recorded between the check and the mark.
func (s *Service) dropUnusedFileLocked(ctx context.Context, id int64) error {
	used, err := s.fileInUse(ctx, id)
	if err != nil || used {
		return err
	}
	var itemID int64
	err = s.DB.QueryRowContext(ctx, `SELECT item_id FROM debrid_files WHERE id = ?`, id).Scan(&itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_files WHERE id = ?`, id); err != nil {
		return err
	}
	return s.markForDeleteLocked(ctx, itemID)
}

// HoldItem keeps the TorBox item remote (a torrent id) from being queued for removal while
// it has no files, until release: a manual pick uses one item for a whole season, file by
// file, and a file that stays local mustn't send the item away before the next one is
// tried. After release the item goes the usual way (Discard, the sweep's pruning).
func (s *Service) HoldItem(remote string) (release func()) {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	if s.held == nil {
		s.held = map[string]int{}
	}
	s.held[remote]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.inflightMu.Lock()
			defer s.inflightMu.Unlock()
			if s.held[remote]--; s.held[remote] <= 0 {
				delete(s.held, remote)
			}
		})
	}
}

// itemHeld reports whether item row itemID is held (HoldItem).
func (s *Service) itemHeld(ctx context.Context, itemID int64) bool {
	s.inflightMu.Lock()
	n := len(s.held)
	s.inflightMu.Unlock()
	if n == 0 {
		return false
	}
	var remote string
	if err := s.DB.QueryRowContext(ctx, `SELECT remote_id FROM debrid_items WHERE id = ?`, itemID).Scan(&remote); err != nil {
		return false
	}
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	return remote != "" && s.held[remote] > 0
}

// markForDeleteLocked marks an item with no files 'deleting' and queues its removal. A
// held item (HoldItem) is left for its holder.
func (s *Service) markForDeleteLocked(ctx context.Context, itemID int64) error {
	if s.itemHeld(ctx, itemID) {
		return nil
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE debrid_items SET status = ? WHERE id = ? AND status NOT IN (?, ?)
		AND NOT EXISTS (SELECT 1 FROM debrid_files WHERE item_id = ?)`, itemDeleting, itemID, itemDeleted, itemForgotten, itemID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.queueItemDelete(itemID)
	}
	return nil
}

// queueItemDelete removes item row itemID's torrent from the TorBox account in the
// background.
// An item already being removed isn't queued again, so one attempt is never counted twice.
func (s *Service) queueItemDelete(itemID int64) {
	if !s.claimInflight(itemID) {
		return
	}
	s.cleanupWG.Add(1)
	go func() {
		defer s.cleanupWG.Done()
		defer s.releaseInflight(itemID)
		_ = safego.Call(s.log(), "debrid: remove an unused TorBox item", func() error { return s.deleteItem(itemID) })
	}()
}

// claimInflight marks itemID's removal as running; false when it already is.
func (s *Service) claimInflight(itemID int64) bool {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	if s.inflight == nil {
		s.inflight = map[int64]bool{}
	}
	if s.inflight[itemID] {
		return false
	}
	s.inflight[itemID] = true
	return true
}

func (s *Service) releaseInflight(itemID int64) {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	delete(s.inflight, itemID)
}

// callTimeout bounds each call to TorBox during a removal (the delete, the list).
func (s *Service) callTimeout() time.Duration {
	if s.CallTimeout > 0 {
		return s.CallTimeout
	}
	return 60 * time.Second
}

// bookkeeping is a fresh short context for writing a removal's outcome, so a TorBox call
// that ran out its time can't leave the attempt unrecorded.
func bookkeeping() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 15*time.Second)
}

// deleteItem is one removal attempt. The lock is held only to read and write the row,
// never across the call to TorBox.
func (s *Service) deleteItem(itemID int64) error {
	var remote, name, status string
	var left, owned, unowned int
	err := func() error {
		ctx, cancel := bookkeeping()
		defer cancel()
		s.cleanupMu.Lock()
		defer s.cleanupMu.Unlock()
		return s.DB.QueryRowContext(ctx, `SELECT remote_id, name, status, owned, (SELECT COUNT(*) FROM debrid_files WHERE item_id = i.id),
			(SELECT COUNT(*) FROM debrid_items o WHERE o.provider = i.provider AND o.remote_id = i.remote_id AND o.owned = 0)
			FROM debrid_items i WHERE id = ?`, itemID).Scan(&remote, &name, &status, &owned, &left, &unowned)
	}()
	if err != nil || status != itemDeleting || left > 0 {
		return nil // gone, done, or used again
	}
	if owned == 0 || unowned > 0 {
		// Not Arrmada's (it was in the account before a request used it), or a torrent id
		// that was ever recorded as not Arrmada's: its rows are forgotten and the item stays
		// in the account, whatever path got here.
		ctx, cancel := bookkeeping()
		defer cancel()
		s.cleanupMu.Lock()
		defer s.cleanupMu.Unlock()
		s.log().Info("debrid: forgot a TorBox item Arrmada didn't add; it stays in the account", "torrent_id", remote)
		_, err := s.DB.ExecContext(ctx, `UPDATE debrid_items SET status = ?, owned = 0, last_seen_at = ? WHERE id = ? AND status = ?`, itemForgotten, s.now().Unix(), itemID, itemDeleting)
		return err
	}

	// Each TorBox call has its own deadline.
	var derr error
	if remote != "" && s.Provider != nil {
		dctx, dcancel := context.WithTimeout(context.Background(), s.callTimeout())
		derr = s.Provider.Delete(dctx, remote)
		dcancel()
		if derr != nil && s.notInAccount(remote) {
			derr = nil // it isn't in the account anyway
		}
	}

	// The outcome is written on a fresh context, whatever the calls above used up.
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	now := s.now().Unix()
	if derr == nil {
		s.log().Info("debrid: removed an item no file uses from the TorBox account", "torrent_id", remote)
		s.setFailure(ctx, itemID, nil)
		_, err := s.DB.ExecContext(ctx, `UPDATE debrid_items SET status = ?, last_seen_at = ? WHERE id = ? AND status = ?`, itemDeleted, now, itemID, itemDeleting)
		return err
	}
	f := s.failure(ctx, itemID)
	f.TorrentID, f.Name, f.Error, f.At = remote, name, derr.Error(), now
	f.Attempts++
	if f.Attempts >= MaxDeleteAttempts {
		f.Dropped = true
		_, _ = s.DB.ExecContext(ctx, `UPDATE debrid_items SET status = ?, last_seen_at = ? WHERE id = ? AND status = ?`, itemDeleted, now, itemID, itemDeleting)
		s.log().Warn("debrid: gave up removing an item from the TorBox account; remove it on torbox.app", "torrent_id", remote, "attempts", f.Attempts, "err", derr)
	} else {
		s.log().Warn("debrid: couldn't remove an unused item from the TorBox account; trying again later", "torrent_id", remote, "attempts", f.Attempts, "err", derr)
	}
	s.setFailure(ctx, itemID, &f)
	return nil
}

// notInAccount reports whether the account's complete list doesn't have torrent remote.
// Provider.List answers the whole account or an error, never part of it; an error (or a
// timeout) says nothing: false.
func (s *Service) notInAccount(remote string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*s.callTimeout())
	defer cancel()
	items, err := s.Provider.List(ctx)
	if err != nil {
		return false
	}
	for _, it := range items {
		if it.ID == remote {
			return false
		}
	}
	return true
}

func (s *Service) failures(ctx context.Context) map[string]CleanupFailure {
	out := map[string]CleanupFailure{}
	if s.Settings == nil {
		return out
	}
	if raw := s.Settings.Get(ctx, keyCleanup, ""); raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (s *Service) failure(ctx context.Context, itemID int64) CleanupFailure {
	return s.failures(ctx)[strconv.FormatInt(itemID, 10)]
}

// setFailure records (or, with nil, clears) an item's failed removals.
func (s *Service) setFailure(ctx context.Context, itemID int64, f *CleanupFailure) {
	m := s.failures(ctx)
	k := strconv.FormatInt(itemID, 10)
	if f == nil {
		if _, ok := m[k]; !ok {
			return
		}
		delete(m, k)
	} else {
		m[k] = *f
	}
	raw := ""
	if len(m) > 0 {
		b, _ := json.Marshal(m)
		raw = string(b)
	}
	if err := s.Settings.Set(ctx, keyCleanup, raw); err != nil {
		s.log().Warn("debrid: couldn't save a failed removal", "err", err)
	}
}

// DismissCleanupFailure removes a failed removal from the Debrid card (the admin dealt with
// it). An item Arrmada still tracks shows again if its next try fails too.
func (s *Service) DismissCleanupFailure(ctx context.Context, torrentID string) error {
	if !s.Active(ctx) {
		return ErrOff
	}
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	m := s.failures(ctx)
	found := false
	for k, f := range m {
		if f.TorrentID == torrentID {
			delete(m, k)
			found = true
		}
	}
	if !found {
		return ErrNotFound
	}
	raw := ""
	if len(m) > 0 {
		b, _ := json.Marshal(m)
		raw = string(b)
	}
	return s.Settings.Set(ctx, keyCleanup, raw)
}

// CleanupFailures is the failed removals for the Debrid card, newest first.
func (s *Service) CleanupFailures(ctx context.Context) []CleanupFailure {
	m := s.failures(ctx)
	out := make([]CleanupFailure, 0, len(m))
	for _, f := range m {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At > out[j].At })
	return out
}

// WaitCleanup waits for queued TorBox removals (tests, shutdown).
func (s *Service) WaitCleanup() { s.cleanupWG.Wait() }

// pruneOrphans forgets TorBox files no film or episode uses (a title deleted while its
// link wasn't at its recorded path), retries removals of items with no files left, and
// clears day-old tombstones.
func (s *Service) pruneOrphans(ctx context.Context) {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	rows, err := s.DB.QueryContext(ctx, `SELECT f.id FROM debrid_files f WHERE
		NOT EXISTS (SELECT 1 FROM movies WHERE source = 'debrid' AND debrid_file_id = f.id) AND
		NOT EXISTS (SELECT 1 FROM movie_versions WHERE source = 'debrid' AND debrid_file_id = f.id) AND
		NOT EXISTS (SELECT 1 FROM episodes WHERE source = 'debrid' AND debrid_file_id = f.id)`)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if err := s.dropUnusedFileLocked(ctx, id); err != nil {
			s.log().Warn("debrid: couldn't forget an unused TorBox file", "err", err)
		}
	}
	// An item being added (Acquire, not linked yet) is left to sweepAdding.
	irows, err := s.DB.QueryContext(ctx, `SELECT id, status FROM debrid_items i WHERE status NOT IN (?, ?, ?) AND NOT EXISTS (SELECT 1 FROM debrid_files WHERE item_id = i.id)`, itemDeleted, itemForgotten, itemAdding)
	if err != nil {
		return
	}
	type it struct {
		id     int64
		status string
	}
	var items []it
	for irows.Next() {
		var x it
		if irows.Scan(&x.id, &x.status) == nil {
			items = append(items, x)
		}
	}
	irows.Close()
	for _, x := range items {
		if x.status == itemDeleting {
			s.queueItemDelete(x.id) // a retry
		} else if err := s.markForDeleteLocked(ctx, x.id); err != nil {
			s.log().Warn("debrid: couldn't queue an unused TorBox item's removal", "err", err)
		}
	}
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM debrid_items WHERE status = ? AND last_seen_at < ?`, itemDeleted, s.now().Add(-24*time.Hour).Unix())
	if len(ids) > 0 || len(items) > 0 {
		s.bumpDAV()
	}
}

// bumpDAV tells the WebDAV its listing changed (DAVGen).
func (s *Service) bumpDAV() { s.davGen.Add(1) }

// DAVGen changes whenever a linked file is added or forgotten, so the WebDAV can cache its
// listing until then.
func (s *Service) DAVGen() uint64 { return s.davGen.Load() }
