package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/safego"
	"github.com/tristenlammi/arrmada/internal/store"
)

// The keeper (Phase 5): TorBox removes an item from the account when nobody has read from
// it for 30 days, and there's no way to refresh that timer. So the keeper looks: every
// hour, at start, and soon after a debrid file couldn't be read (a dangling link, a link
// TorBox wouldn't give, a read it refused). One complete mylist listing is compared with
// the items films and episodes use; each one gone from the account is added again by its
// info hash (createtorrent), its files matched by name and size, and its links pointed at
// the new torrent id in Arrmada's mount (the repoint sweep moves them to TorBox's own mount
// later).
//
// An item TorBox no longer has cached, one with no info hash, one whose files changed,
// or one whose add keeps failing is marked unavailable ('lost'): the Debrid card lists it,
// and its films and episodes count as wanted (their links stay until something replaces
// them; a dangling link is never read as a deletion). The normal searches find them: from
// TorBox again under the profile's policy while On, or a local download.
//
// It never touches a local file: it only reads the account, adds items, and swaps debrid
// links (debridpath.SwapLink, which never replaces anything but the expected link).
// Paused, it still runs; Off, nothing does.

// KeeperTask is the keeper's task name.
const KeeperTask = "debrid-keeper"

// KeeperPerRun is the most items one run adds again; the rest wait for the next run.
const KeeperPerRun = 25

// keeperMaxAttempts is how many failed adds of one item it takes to call it unavailable.
const keeperMaxAttempts = 3

// keeperKickGap is how soon after one the keeper may be started again by a failed read.
const keeperKickGap = 5 * time.Minute

// Settings keys (no secrets).
const (
	keyKeeper      = "debrid.keeper"       // the last run (KeeperReport)
	keyKeeperItems = "debrid.keeper_items" // per item row: failed adds, and why it's unavailable
)

// Item statuses the keeper uses (the schema's).
const (
	itemOK      = "ok"
	itemMissing = "missing" // gone from the account, being added again
	itemLost    = "lost"    // gone and can't be added again: its files are wanted
)

// Why an item is unavailable, as the Debrid card says it.
const (
	reasonNotCached = "TorBox no longer has it cached"
	reasonNoHash    = "it has no torrent hash, so it can't be added again (a Usenet download, or one Arrmada didn't record)"
	reasonChanged   = "TorBox lists different files for it now"
)

// ErrKeeperBusy is a keeper run asked for while one is running.
var ErrKeeperBusy = errors.New("the TorBox keeper is already running")

// KeeperReport is the keeper's last run, for the Debrid card.
type KeeperReport struct {
	At      int64 `json:"at"`      // unix seconds
	Items   int   `json:"items"`   // TorBox items in use that were looked at
	Missing int   `json:"missing"` // of those, gone from the account
	Readded int   `json:"readded"` // added back this run
	Found   int   `json:"found"`   // found again in the account under another id (someone added it)
	Lost    int   `json:"lost"`    // newly unavailable this run
	Waiting int   `json:"waiting"` // left for the next run (over the per-run limit, or a failed try)
	// Total is how many items the keeper has added back since TorBox was turned on.
	Total int    `json:"readded_total"`
	Error string `json:"error,omitempty"`
}

// Unavailable is a TorBox item films or episodes use that can't be added back.
type Unavailable struct {
	TorrentID string `json:"torrent_id,omitempty"`
	Name      string `json:"name"`
	Files     int    `json:"files"` // films and episodes it served
	Reason    string `json:"reason"`
	Since     int64  `json:"since,omitempty"` // unix seconds
}

// keeperItem is what the keeper remembers about one item row between runs.
type keeperItem struct {
	Attempts int    `json:"attempts,omitempty"`
	Error    string `json:"error,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Since    int64  `json:"since,omitempty"`
}

// keptItem is a TorBox item films or episodes use.
type keptItem struct {
	id                 int64
	remote, hash, name string
	status             string
	owned              bool
	files              []keptFile
}

type keptFile struct {
	id       int64
	remoteID string
	path     string
	size     int64
}

// usedBy is the SQL for "debrid file f.id is used by a film or episode".
const usedBy = `(EXISTS (SELECT 1 FROM movies WHERE source = 'debrid' AND debrid_file_id = f.id)
	OR EXISTS (SELECT 1 FROM movie_versions WHERE source = 'debrid' AND debrid_file_id = f.id)
	OR EXISTS (SELECT 1 FROM episodes WHERE source = 'debrid' AND debrid_file_id = f.id))`

// keptItems is every item a film or episode uses, with its files.
func (s *Service) keptItems(ctx context.Context) ([]keptItem, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT i.id, i.remote_id, i.info_hash, i.name, i.status, i.owned FROM debrid_items i
		WHERE i.provider = 'torbox' AND i.status IN (?, ?, ?)
		  AND EXISTS (SELECT 1 FROM debrid_files f WHERE f.item_id = i.id AND `+usedBy+`)
		ORDER BY i.id`, itemOK, itemMissing, itemLost)
	if err != nil {
		return nil, err
	}
	var out []keptItem
	for rows.Next() {
		var k keptItem
		var owned int
		if err := rows.Scan(&k.id, &k.remote, &k.hash, &k.name, &k.status, &owned); err != nil {
			rows.Close()
			return nil, err
		}
		k.owned = owned == 1
		k.hash = normHash(k.hash)
		out = append(out, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		files, err := s.itemFiles(ctx, s.DB, out[i].id)
		if err != nil {
			return nil, err
		}
		out[i].files = files
	}
	return out, nil
}

type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func (s *Service) itemFiles(ctx context.Context, q querier, itemID int64) ([]keptFile, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, remote_file_id, path, size FROM debrid_files WHERE item_id = ? ORDER BY id`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []keptFile
	for rows.Next() {
		var f keptFile
		if err := rows.Scan(&f.id, &f.remoteID, &f.path, &f.size); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// KeepIfActive is the task's body: a no-op while Off (the task isn't registered then).
func (s *Service) KeepIfActive(ctx context.Context) error {
	if !s.Active(ctx) {
		return nil
	}
	_, err := s.Keep(ctx)
	if errors.Is(err, ErrKeeperBusy) || errors.Is(err, ErrOff) {
		return nil
	}
	return err
}

// Keep is one keeper run. Only while On or Paused (and not while TorBox is being dropped on
// the way to Off: those items are leaving anyway).
func (s *Service) Keep(ctx context.Context) (KeeperReport, error) {
	var rep KeeperReport
	if !s.Active(ctx) {
		return rep, ErrOff
	}
	if s.Provider == nil || !s.KeySet(ctx) {
		return rep, ErrNoKey
	}
	if s.dropping(ctx) {
		return rep, nil
	}
	if !s.keepMu.TryLock() {
		return rep, ErrKeeperBusy
	}
	defer s.keepMu.Unlock()
	// Tied to the switch: going Off cancels the run, so it makes no TorBox call after Off.
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	stopOnOff := context.AfterFunc(s.keeperCtx(), cancelRun)
	defer stopOnOff()
	if !s.Active(ctx) {
		return rep, ErrOff
	}
	rep.At = s.now().Unix()
	defer s.saveKeeper(&rep)

	recs, err := s.keptItems(ctx)
	if err != nil {
		rep.Error = "couldn't read the TorBox items in use: " + err.Error()
		return rep, err
	}
	rep.Items = len(recs)
	// The links of items that are in the account, pointed at Arrmada's mount under an old
	// torrent id (a run that stopped between recording a re-add and fixing its links).
	defer s.fixLinks(ctx)
	if len(recs) == 0 {
		return rep, nil
	}
	// One complete listing: a failed or partial one says nothing, so nothing counts as gone.
	lctx, cancel := context.WithTimeout(ctx, 2*s.callTimeout())
	items, err := s.Provider.List(lctx)
	cancel()
	if err != nil {
		rep.Error = "TorBox didn't list the account: " + err.Error()
		return rep, nil
	}
	byID := map[string]Item{}
	byHash := map[string]Item{}
	for _, it := range items {
		byID[it.ID] = it
		if h := normHash(it.Hash); h != "" {
			if _, dup := byHash[h]; !dup {
				byHash[h] = it
			}
		}
	}
	notes := s.keeperItems()
	var readd []keptItem
	var lost []int64
	for _, r := range recs {
		if it, ok := byID[r.remote]; ok && r.remote != "" && (r.hash == "" || normHash(it.Hash) == "" || normHash(it.Hash) == r.hash) {
			s.itemSeen(ctx, r, notes)
			continue
		}
		if r.status != itemLost {
			rep.Missing++
		}
		if it, ok := byHash[r.hash]; ok && validHash(r.hash) {
			// In the account under another id (the owner added it again, or a request did):
			// its files move onto that item. It isn't Arrmada's add, so it's never Arrmada's
			// to remove unless Arrmada already records it as its own.
			err := s.adopt(ctx, r, it)
			switch {
			case err == nil:
				delete(notes, r.id)
				rep.Found++
				continue
			case errors.Is(err, errNoMatch) && r.status != itemLost:
				s.markLost(ctx, r, reasonChanged, notes)
				lost = append(lost, r.id)
				rep.Lost++
				continue
			}
		}
		switch {
		case r.status == itemLost:
			continue // reported already; never retried in a loop
		case !validHash(r.hash):
			s.markLost(ctx, r, reasonNoHash, notes)
			lost = append(lost, r.id)
			rep.Lost++
			continue
		}
		s.setItemStatus(ctx, r.id, itemMissing)
		readd = append(readd, r)
	}
	defer func() {
		s.setKeeperItems(notes)
		if len(lost) > 0 {
			s.paceLost(ctx, lost)
		}
	}()
	if len(readd) > KeeperPerRun {
		rep.Waiting += len(readd) - KeeperPerRun
		readd = readd[:KeeperPerRun]
	}
	if len(readd) == 0 {
		return rep, nil
	}
	// The account may not add right now (unpaid, cooling down): they wait for a later run.
	actx, cancel := context.WithTimeout(ctx, s.callTimeout())
	acct, err := s.Provider.Account(actx)
	cancel()
	switch {
	case err != nil:
		rep.Error = "TorBox didn't answer the account check: " + err.Error()
		rep.Waiting += len(readd)
		return rep, nil
	case !acct.Paid:
		rep.Error = ErrFreePlan.Error()
		rep.Waiting += len(readd)
		return rep, nil
	case s.coolingDown(acct):
		rep.Error = "TorBox says the account is cooling down; trying again next run"
		rep.Waiting += len(readd)
		return rep, nil
	}
	hashes := make([]string, 0, len(readd))
	for _, r := range readd {
		hashes = append(hashes, r.hash)
	}
	cctx, cancel := context.WithTimeout(ctx, s.callTimeout())
	cached, err := s.Provider.CheckCached(cctx, hashes)
	cancel()
	if err != nil {
		rep.Error = "TorBox's cache check failed: " + err.Error()
		rep.Waiting += len(readd)
		return rep, nil
	}
	listed := make(map[string]bool, len(byID))
	for id := range byID {
		listed[id] = true
	}
	for _, r := range readd {
		if ctx.Err() != nil {
			rep.Waiting++
			continue
		}
		if _, ok := cached[r.hash]; !ok {
			s.markLost(ctx, r, reasonNotCached, notes)
			lost = append(lost, r.id)
			rep.Lost++
			continue
		}
		var rerr error
		if err := safego.Call(s.log(), "debrid: add a TorBox item back", func() error {
			rerr = s.readd(ctx, r, listed)
			return nil
		}); err != nil {
			rerr = err
		}
		switch {
		case rerr == nil:
			delete(notes, r.id)
			rep.Readded++
		case errors.Is(rerr, errNoMatch):
			s.markLost(ctx, r, reasonChanged, notes)
			lost = append(lost, r.id)
			rep.Lost++
		case errors.Is(rerr, errKeeperSkip):
			// Not in use any more, or being removed: nothing to keep.
		default:
			n := notes[r.id]
			n.Attempts++
			n.Error = rerr.Error()
			notes[r.id] = n
			if n.Attempts >= keeperMaxAttempts {
				s.markLost(ctx, r, "adding it again failed "+strconv.Itoa(n.Attempts)+" times: "+rerr.Error(), notes)
				lost = append(lost, r.id)
				rep.Lost++
			} else {
				rep.Waiting++
				s.log().Warn("debrid: couldn't add a TorBox item back; trying again next run", "torrent", r.name, "attempts", n.Attempts, "err", rerr)
			}
		}
	}
	if rep.Readded > 0 || rep.Found > 0 {
		s.log().Info("debrid: TorBox had removed items; added them back", "readded", rep.Readded, "found", rep.Found)
	}
	return rep, nil
}

// Errors moveItem answers with.
var (
	errNoMatch    = errors.New("none of its files are in the TorBox item any more")
	errKeeperSkip = errors.New("not in use any more")
)

// fullItem is a listed item with its files (mylist lists them; a provider that doesn't is
// asked for the one item).
func (s *Service) fullItem(ctx context.Context, it Item) (Item, error) {
	if len(it.Files) > 0 {
		return it, nil
	}
	rctx, cancel := context.WithTimeout(ctx, s.callTimeout())
	defer cancel()
	got, err := s.readItem(rctx, it.ID)
	if err != nil {
		return Item{}, err
	}
	if got.ID == "" {
		got.ID = it.ID
	}
	if got.Hash == "" {
		got.Hash = it.Hash
	}
	return got, nil
}

// adopt moves item r's files onto it, an item with the same hash in the account under
// another id (one Arrmada didn't add now, so not its to remove unless already recorded so).
func (s *Service) adopt(ctx context.Context, r keptItem, it Item) error {
	unlock := s.lockHash(r.hash) // not while a request is adding this hash
	defer unlock()
	full, err := s.fullItem(ctx, it)
	if err != nil {
		return err
	}
	return s.moveItem(ctx, r, full, false, 0)
}

// readd adds item r back to the account by its hash and moves its files onto the new item.
// Ownership follows Phase 3's rules: the new item is Arrmada's only when TorBox answered
// this add with an id the account didn't list and that was never recorded as someone
// else's.
func (s *Service) readd(ctx context.Context, r keptItem, _ map[string]bool) error {
	unlock := s.lockHash(r.hash)
	defer unlock()
	// Nothing new goes to TorBox once the switch is Off or its files are being dropped.
	if !s.Active(ctx) || s.dropping(ctx) || ctx.Err() != nil {
		return errKeeperSkip
	}
	// A request may have added this hash since the listing (lockHash orders it after that
	// Acquire): use that item rather than adding another.
	if other, ok := s.liveItemByHash(ctx, r.hash, r.id); ok {
		it, err := s.fullItem(ctx, Item{ID: other, Hash: r.hash})
		if err != nil {
			return err
		}
		return s.moveItem(ctx, r, it, false, 0)
	}
	// The run's listing may be many minutes old (or a page may have missed an item): the
	// account is listed again right before the add, as Acquire does. An item of this hash
	// in it now is someone's (the owner added it back): its files move onto it, never as
	// Arrmada's, and nothing is added.
	lctx, lcancel := context.WithTimeout(ctx, 2*s.callTimeout())
	fresh, err := s.Provider.List(lctx)
	lcancel()
	if err != nil {
		return fmt.Errorf("TorBox list: %w", err)
	}
	listed := make(map[string]bool, len(fresh))
	for _, it := range fresh {
		listed[it.ID] = true
	}
	for _, it := range fresh {
		// One Arrmada is removing may vanish any moment: not used (as in Acquire); it still
		// counts as listed, so an add answered with its id is never Arrmada's.
		if normHash(it.Hash) == r.hash && !s.beingRemoved(ctx, it.ID) {
			full, err := s.fullItem(ctx, it)
			if err != nil {
				return err
			}
			return s.moveItem(ctx, r, full, false, 0)
		}
	}
	s.dropNoIDAdding(r.hash)
	row, err := s.startAdding(r.hash)
	if err != nil {
		return fmt.Errorf("record the add: %w", err)
	}
	actx, cancel := context.WithTimeout(ctx, acquireTimeout)
	defer cancel()
	added, err := s.Provider.Add(actx, "magnet:?xt=urn:btih:"+r.hash)
	if err != nil || added.ID == "" {
		s.dropAdding(row)
		if err != nil {
			return fmt.Errorf("TorBox add: %w", err)
		}
		return errors.New("TorBox add: no torrent id in the answer")
	}
	mine := !listed[added.ID]
	if mine {
		unowned, err := s.everUnowned(added.ID)
		if err != nil {
			// The "adding" row keeps the id: the repoint sweep removes it as Arrmada's add
			// if nothing links it, and the next run tries again.
			s.finishAdding(row, added.ID, true)
			return fmt.Errorf("read the item's owner: %w", err)
		}
		mine = !unowned
	}
	s.finishAdding(row, added.ID, mine)
	if !mine {
		row = 0
	}
	discard := func() {
		if mine {
			s.Discard(Acquired{Item: Item{ID: added.ID, Hash: r.hash}, Added: true})
		}
	}
	it, err := s.waitFiles(actx, Item{ID: added.ID})
	if err != nil {
		discard()
		return err
	}
	if it.ID == "" {
		it.ID = added.ID
	}
	if it.Hash == "" {
		it.Hash = r.hash
	}
	if err := s.moveItem(ctx, r, it, mine, row); err != nil {
		discard()
		return err
	}
	s.log().Info("debrid: added an item TorBox had removed back to the account", "torrent", r.name, "old_id", r.remote, "new_id", it.ID)
	return nil
}

// liveItemByHash is another recorded item of hash that's in use or linked now (a request
// added it), by its torrent id.
func (s *Service) liveItemByHash(ctx context.Context, hash string, not int64) (string, bool) {
	var remote string
	err := s.DB.QueryRowContext(ctx, `SELECT remote_id FROM debrid_items WHERE provider = 'torbox' AND info_hash = ? AND id <> ?
		AND remote_id <> '' AND status = ? ORDER BY id DESC LIMIT 1`, hash, not, itemOK).Scan(&remote)
	return remote, err == nil
}

// movedFile is a TorBox file whose links must point at its new place.
type movedFile struct {
	id  int64  // debrid_files.id the rows use now
	rel string // "<torrent id>/<path>" in Arrmada's mount
}

// moveItem moves item row r's files onto it (a torrent in the account): in place when no
// other row records it (the row takes the new id; owned says whether it's Arrmada's add),
// else merged into the row that does. Files are matched by name and size; a file with no
// match moves to an unavailable ('lost') row of its own, so its films and episodes are
// wanted. addingRow, the "adding" row of this add, goes once the move is recorded. Then the
// links are pointed at the new torrent id in Arrmada's mount.
func (s *Service) moveItem(ctx context.Context, r keptItem, it Item, owned bool, addingRow int64) error {
	var moved []movedFile
	err := func() error {
		s.cleanupMu.Lock()
		defer s.cleanupMu.Unlock()
		return store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
			moved = nil
			var status string
			if err := tx.QueryRowContext(ctx, `SELECT status FROM debrid_items WHERE id = ?`, r.id).Scan(&status); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return errKeeperSkip
				}
				return err
			}
			if status != itemOK && status != itemMissing && status != itemLost {
				return errKeeperSkip
			}
			files, err := s.itemFiles(ctx, tx, r.id)
			if err != nil {
				return err
			}
			type pair struct {
				f keptFile
				m File
			}
			var matched []pair
			var unmatched []keptFile
			for _, f := range files {
				if m, ok := matchMoved(it.Files, f.path, f.size); ok {
					matched = append(matched, pair{f, m})
				} else {
					unmatched = append(unmatched, f)
				}
			}
			if len(matched) == 0 {
				return errNoMatch
			}
			now := s.now().Unix()
			// Another row that records this torrent id (a request linked it, or it's the
			// owner's item Arrmada forgot): merge into it. One being removed can't be used.
			var target int64
			var tStatus string
			err = tx.QueryRowContext(ctx, `SELECT id, status FROM debrid_items WHERE provider = 'torbox' AND remote_id = ? AND id <> ? AND status <> ?
				ORDER BY id LIMIT 1`, it.ID, r.id, itemAdding).Scan(&target, &tStatus)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				target = 0
			case err != nil:
				return err
			case tStatus == itemDeleting || tStatus == itemDeleted:
				return ErrItemRemoved
			}
			if target == 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE debrid_items SET remote_id = ?, info_hash = CASE WHEN ? <> '' THEN ? ELSE info_hash END,
					name = CASE WHEN ? <> '' THEN ? ELSE name END, status = ?, owned = ?, added_at = ?, last_seen_at = ? WHERE id = ?`,
					it.ID, normHash(it.Hash), normHash(it.Hash), it.Name, it.Name, itemOK, boolInt(owned), now, now, r.id); err != nil {
					return err
				}
				for _, p := range matched {
					if _, err := tx.ExecContext(ctx, `UPDATE debrid_files SET remote_file_id = ?, path = ?, size = ? WHERE id = ?`, p.m.ID, p.m.Name, p.m.Size, p.f.id); err != nil {
						return err
					}
					moved = append(moved, movedFile{id: p.f.id, rel: it.ID + "/" + p.m.Name})
				}
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE debrid_items SET status = ?, last_seen_at = ? WHERE id = ?`, itemOK, now, target); err != nil {
					return err
				}
				for _, p := range matched {
					var have int64
					err := tx.QueryRowContext(ctx, `SELECT id FROM debrid_files WHERE item_id = ? AND remote_file_id = ?`, target, p.m.ID).Scan(&have)
					switch {
					case err == nil:
						for _, table := range []string{"movies", "movie_versions", "episodes"} {
							if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET debrid_file_id = ? WHERE source = 'debrid' AND debrid_file_id = ?`, have, p.f.id); err != nil {
								return err
							}
						}
						if _, err := tx.ExecContext(ctx, `DELETE FROM debrid_files WHERE id = ?`, p.f.id); err != nil {
							return err
						}
						moved = append(moved, movedFile{id: have, rel: it.ID + "/" + p.m.Name})
					case errors.Is(err, sql.ErrNoRows):
						if _, err := tx.ExecContext(ctx, `UPDATE debrid_files SET item_id = ?, remote_file_id = ?, path = ?, size = ? WHERE id = ?`,
							target, p.m.ID, p.m.Name, p.m.Size, p.f.id); err != nil {
							return err
						}
						moved = append(moved, movedFile{id: p.f.id, rel: it.ID + "/" + p.m.Name})
					default:
						return err
					}
				}
			}
			if len(unmatched) > 0 {
				// The files TorBox doesn't list any more: an unavailable row of their own, never
				// removed from the account (it has no torrent id).
				res, err := tx.ExecContext(ctx, `INSERT INTO debrid_items (provider, remote_id, info_hash, name, added_at, last_seen_at, status, owned)
					VALUES ('torbox', '', ?, ?, ?, ?, ?, 0)`, r.hash, r.name, now, now, itemLost)
				if err != nil {
					return err
				}
				lostRow, _ := res.LastInsertId()
				for _, f := range unmatched {
					if _, err := tx.ExecContext(ctx, `UPDATE debrid_files SET item_id = ? WHERE id = ?`, lostRow, f.id); err != nil {
						return err
					}
				}
			}
			if target != 0 {
				// Merged: the old row is left with no files and goes.
				if _, err := tx.ExecContext(ctx, `DELETE FROM debrid_items WHERE id = ? AND NOT EXISTS (SELECT 1 FROM debrid_files WHERE item_id = ?)`, r.id, r.id); err != nil {
					return err
				}
			}
			if addingRow > 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM debrid_items WHERE id = ? AND status = ?`, addingRow, itemAdding); err != nil {
					return err
				}
			}
			return nil
		})
	}()
	s.bumpDAV()
	if err != nil {
		return err
	}
	roots := s.Roots(ctx)
	for _, m := range moved {
		target := filepath.Join(roots.Arrmada, filepath.FromSlash(m.rel))
		for _, p := range s.pathsOf(ctx, m.id) {
			s.pointAt(p, target)
		}
	}
	return nil
}

// matchMoved finds a recorded file among an item's files: the same name and size, else the
// one file of that size with the same base name.
func matchMoved(files []File, name string, size int64) (File, bool) {
	for _, f := range files {
		if f.Name == name && f.Size == size {
			return f, true
		}
	}
	var found File
	n := 0
	for _, f := range files {
		if f.Size == size && strings.EqualFold(path.Base(strings.ReplaceAll(f.Name, "\\", "/")), path.Base(strings.ReplaceAll(name, "\\", "/"))) {
			found = f
			n++
		}
	}
	return found, n == 1 && size > 0
}

// pathsOf is the library paths of the films and episodes served by debrid file id.
func (s *Service) pathsOf(ctx context.Context, id int64) []string {
	rows, err := s.DB.QueryContext(ctx, `SELECT movie_file_path FROM movies WHERE source = 'debrid' AND debrid_file_id = ? AND movie_file_path <> ''
		UNION SELECT file_path FROM movie_versions WHERE source = 'debrid' AND debrid_file_id = ? AND file_path <> ''
		UNION SELECT file_path FROM episodes WHERE source = 'debrid' AND debrid_file_id = ? AND file_path <> ''`, id, id, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			out = append(out, p)
		}
	}
	return out
}

// pointAt points the debrid link at p at target (in Arrmada's mount), unless it already
// points there or at TorBox's own copy that's readable now. Only a debrid link is changed
// (SwapLink: under the path's lock, and only while it's still the link read here).
func (s *Service) pointAt(p, target string) {
	cur, ok := debridpath.Target(p)
	if !ok || filepath.Clean(cur) == filepath.Clean(target) {
		return // not a debrid link (a local file now, or nothing): left alone
	}
	if debridpath.UnderTorBox(cur) {
		if _, err := os.Stat(cur); err == nil {
			return // TorBox's own mount lists it: nothing depends on Arrmada
		}
	}
	if err := debridpath.SwapLink(p, cur, target); err != nil && !errors.Is(err, debridpath.ErrNotLink) {
		s.log().Warn("debrid: couldn't point a link at the TorBox item added back", "path", p, "err", err)
	}
}

// fixLinks points each link into Arrmada's mount that names an old torrent id at its
// recorded file's current place. Each is looked at under its path's lock (LinkFile holds it
// from making a link to recording it), so a link being made right now is never undone.
func (s *Service) fixLinks(ctx context.Context) {
	if !s.Active(ctx) {
		return
	}
	roots := s.Roots(ctx)
	rows, err := s.DB.QueryContext(ctx, `SELECT t.path, t.debrid_file_id FROM (
		SELECT movie_file_path AS path, debrid_file_id FROM movies WHERE source = 'debrid' AND debrid_file_id > 0 AND movie_file_path <> ''
		UNION SELECT file_path, debrid_file_id FROM movie_versions WHERE source = 'debrid' AND debrid_file_id > 0 AND file_path <> ''
		UNION SELECT file_path, debrid_file_id FROM episodes WHERE source = 'debrid' AND debrid_file_id > 0 AND file_path <> ''
	) t JOIN debrid_files f ON f.id = t.debrid_file_id JOIN debrid_items i ON i.id = f.item_id WHERE i.status = ? AND i.remote_id <> ''`, itemOK)
	if err != nil {
		return
	}
	type link struct {
		path string
		file int64
	}
	var links []link
	for rows.Next() {
		var l link
		if rows.Scan(&l.path, &l.file) == nil {
			links = append(links, l)
		}
	}
	rows.Close()
	for _, l := range links {
		cur, ok := debridpath.Target(l.path)
		if !ok || !debridpath.UnderArrmada(cur) {
			continue
		}
		func() {
			unlock := debridpath.Lock(l.path)
			defer unlock()
			var remote, fp string
			if err := s.DB.QueryRowContext(ctx, `SELECT i.remote_id, f.path FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id
				WHERE f.id = ? AND i.status = ?`, l.file, itemOK).Scan(&remote, &fp); err != nil {
				return
			}
			rel, ok := davRel(remote, fp)
			if !ok {
				return
			}
			want := filepath.Join(roots.Arrmada, filepath.FromSlash(rel))
			now, ok := debridpath.Target(l.path)
			if !ok || !debridpath.UnderArrmada(now) || filepath.Clean(now) == filepath.Clean(want) {
				return
			}
			// Only a link naming another torrent id of the same file is fixed.
			r, err := filepath.Rel(roots.Arrmada, now)
			if err != nil {
				return
			}
			if _, p, cut := strings.Cut(filepath.ToSlash(r), "/"); !cut || p != fp {
				return
			}
			if err := debridpath.SwapLinkLocked(l.path, now, want); err != nil && !errors.Is(err, debridpath.ErrNotLink) {
				s.log().Warn("debrid: couldn't fix a link to a TorBox item added back", "path", l.path, "err", err)
			}
		}()
	}
}

// itemSeen records that item r is in the account: an item the keeper was adding back, or
// called unavailable, is fine again.
func (s *Service) itemSeen(ctx context.Context, r keptItem, notes map[int64]keeperItem) {
	delete(notes, r.id)
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	_, _ = s.DB.ExecContext(ctx, `UPDATE debrid_items SET status = ?, last_seen_at = ? WHERE id = ? AND status IN (?, ?, ?)`,
		itemOK, s.now().Unix(), r.id, itemOK, itemMissing, itemLost)
}

func (s *Service) setItemStatus(ctx context.Context, id int64, status string) {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	_, _ = s.DB.ExecContext(ctx, `UPDATE debrid_items SET status = ? WHERE id = ? AND status IN (?, ?, ?)`, status, id, itemOK, itemMissing, itemLost)
}

// markLost calls item r unavailable: its films and episodes are wanted from now on (their
// links stay until something replaces them).
func (s *Service) markLost(ctx context.Context, r keptItem, reason string, notes map[int64]keeperItem) {
	s.setItemStatus(ctx, r.id, itemLost)
	n := notes[r.id]
	n.Reason, n.Since = reason, s.now().Unix()
	notes[r.id] = n
	s.log().Warn("debrid: a TorBox item can't be added back; its films and episodes are wanted again", "torrent", r.name, "reason", reason)
}

// paceLost marks the films and shows that use unavailable items to be searched a few per
// sweep (search_paced), so a large purge doesn't search every title at once.
func (s *Service) paceLost(ctx context.Context, items []int64) {
	for _, id := range items {
		for _, q := range []string{
			`UPDATE movies SET search_paced = 1 WHERE id IN (SELECT m.id FROM movies m JOIN debrid_files f ON f.id = m.debrid_file_id WHERE m.source = 'debrid' AND f.item_id = ?)`,
			`UPDATE movies SET search_paced = 1 WHERE id IN (SELECT v.movie_id FROM movie_versions v JOIN debrid_files f ON f.id = v.debrid_file_id WHERE v.source = 'debrid' AND f.item_id = ?)`,
			`UPDATE series SET search_paced = 1 WHERE id IN (SELECT e.series_id FROM episodes e JOIN debrid_files f ON f.id = e.debrid_file_id WHERE e.source = 'debrid' AND f.item_id = ?)`,
		} {
			if _, err := s.DB.ExecContext(ctx, q, id); err != nil {
				s.log().Warn("debrid: couldn't queue the search for files TorBox lost", "err", err)
			}
		}
	}
}

func (s *Service) keeperItems() map[int64]keeperItem {
	out := map[int64]keeperItem{}
	ctx, cancel := bookkeeping()
	defer cancel()
	if raw := s.Settings.Get(ctx, keyKeeperItems, ""); raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (s *Service) setKeeperItems(m map[int64]keeperItem) {
	ctx, cancel := bookkeeping()
	defer cancel()
	raw := ""
	if len(m) > 0 {
		b, _ := json.Marshal(m)
		raw = string(b)
	}
	if err := s.Settings.Set(ctx, keyKeeperItems, raw); err != nil {
		s.log().Warn("debrid: couldn't save the keeper's notes", "err", err)
	}
}

// saveKeeper records a run for the Debrid card.
func (s *Service) saveKeeper(rep *KeeperReport) {
	ctx, cancel := bookkeeping()
	defer cancel()
	if prev := s.LastKeeper(ctx); prev != nil {
		rep.Total = prev.Total
	}
	rep.Total += rep.Readded
	b, err := json.Marshal(rep)
	if err != nil {
		return
	}
	if err := s.Settings.Set(ctx, keyKeeper, string(b)); err != nil {
		s.log().Warn("debrid: couldn't save the keeper's run", "err", err)
	}
}

// LastKeeper is the keeper's last run, if any.
func (s *Service) LastKeeper(ctx context.Context) *KeeperReport {
	raw := s.Settings.Get(ctx, keyKeeper, "")
	if raw == "" {
		return nil
	}
	var r KeeperReport
	if json.Unmarshal([]byte(raw), &r) != nil {
		return nil
	}
	return &r
}

// UnavailableItems is the items films or episodes use that TorBox can't give back.
func (s *Service) UnavailableItems(ctx context.Context) []Unavailable {
	rows, err := s.DB.QueryContext(ctx, `SELECT i.id, i.remote_id, i.name, (
			(SELECT COUNT(*) FROM movies m JOIN debrid_files f ON f.id = m.debrid_file_id WHERE m.source = 'debrid' AND f.item_id = i.id) +
			(SELECT COUNT(*) FROM movie_versions v JOIN debrid_files f ON f.id = v.debrid_file_id WHERE v.source = 'debrid' AND f.item_id = i.id) +
			(SELECT COUNT(*) FROM episodes e JOIN debrid_files f ON f.id = e.debrid_file_id WHERE e.source = 'debrid' AND f.item_id = i.id))
		FROM debrid_items i WHERE i.status = ?`, itemLost)
	if err != nil {
		return nil
	}
	notes := s.keeperItems()
	var out []Unavailable
	for rows.Next() {
		var id int64
		var u Unavailable
		if rows.Scan(&id, &u.TorrentID, &u.Name, &u.Files) != nil || u.Files == 0 {
			continue
		}
		n := notes[id]
		u.Reason, u.Since = n.Reason, n.Since
		if u.Reason == "" {
			u.Reason = reasonChanged
		}
		if u.Name == "" {
			u.Name = "TorBox item " + u.TorrentID
		}
		out = append(out, u)
	}
	rows.Close()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// KickKeeper runs the keeper soon, in the background: a debrid file couldn't be read, so
// TorBox may have removed its item. At most once per keeperKickGap; nothing while Off.
func (s *Service) KickKeeper() {
	if s == nil {
		return
	}
	now := time.Now()
	s.kickMu.Lock()
	if !s.kickedAt.IsZero() && now.Sub(s.kickedAt) < keeperKickGap {
		s.kickMu.Unlock()
		return
	}
	s.kickedAt = now
	s.kickMu.Unlock()
	s.keepWG.Add()
	go func() {
		defer s.keepWG.Done()
		// Tied to the switch as well as bounded: going Off cancels it (Keep's own tie).
		ctx, cancel := context.WithTimeout(s.keeperCtx(), 10*time.Minute)
		defer cancel()
		if !s.Active(ctx) {
			return
		}
		_ = safego.Call(s.log(), "debrid: keeper after a failed read", func() error {
			_, err := s.Keep(ctx)
			if errors.Is(err, ErrKeeperBusy) {
				return nil
			}
			return err
		})
	}()
}

// WaitKeeper waits for keeper runs a failed read started (tests, shutdown).
func (s *Service) WaitKeeper() { s.keepWG.Wait() }

// ReadFailed is the WebDAV saying TorBox refused a read: the keeper looks soon.
func (s *Service) ReadFailed() { s.KickKeeper() }
