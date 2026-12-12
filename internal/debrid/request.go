package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// Requests (Phase 3): a request, a missing sweep or an upgrade whose ranked releases
// include one TorBox has cached takes it from TorBox instead of downloading it.
//
// The grabbing side (internal/automation) ranks the releases as always, resolves their
// info hashes and asks PickCached which of them TorBox has; a pick is added to the account
// (Acquire), its files linked at their library paths (LinkFile) and recorded by the normal
// import bookkeeping. Anything that fails before a file is recorded is undone here: a link
// made is taken back (Unlink) and an item added but never linked is removed from the
// account through the cleanup queue (Acquired.Discard). Every TorBox call is bounded, so
// an outage only ever costs the caller a short wait before it downloads as before.

// RequestsOn reports whether new requests may go to TorBox: the switch is On (not Paused,
// not Off) with a key saved.
func (s *Service) RequestsOn(ctx context.Context) bool {
	return s != nil && s.Provider != nil && s.State(ctx) == StateOn && s.KeySet(ctx)
}

// Release is one ranked release as the grabbing side offers it, best first.
type Release struct {
	Key  string // the caller's name for it (the release title)
	Hash string // its BitTorrent v1 info hash, lower-case
	Size int64  // bytes, as the indexer listed it (0 = unknown)
}

// Pick is a release TorBox has cached.
type Pick struct {
	Release
	Cached Cached
}

// Errors a pick answers with. None is a failure of the request: the caller downloads as
// before.
var (
	ErrNotAvailable = errors.New("TorBox can't take new downloads right now")
	ErrNotCached    = errors.New("TorBox hasn't cached that release")
)

// Time limits for the request path. A TorBox that doesn't answer costs a request at most
// these, then it downloads as before.
const (
	pickTimeout    = 20 * time.Second // the account check and the cache check together
	acquireTimeout = 45 * time.Second // finding or adding the item and waiting for its files
)

// filesWait is how long an added item may take to list its files, and filesPoll how often
// Acquire asks meanwhile (tests shorten both: SetFilesWaitForTest).
var (
	filesWait = 30 * time.Second
	filesPoll = time.Second
)

// SetFilesWaitForTest shortens Acquire's wait for an item's files. Tests only.
func SetFilesWaitForTest(wait, poll time.Duration) (restore func()) {
	w, p := filesWait, filesPoll
	filesWait, filesPoll = wait, poll
	return func() { filesWait, filesPoll = w, p }
}

// PickCached is the cached releases among rels, in rels' order, that the policy allows
// and the plan can take:
//   - PolicyPrefer: every cached release (the caller takes the first that works);
//   - PolicyBest: the first release only, when it's cached;
//   - PolicyNever: none.
//
// A release with no hash is skipped (a usenet release, or one whose hash couldn't be
// read); one bigger than the plan's per-download limit is skipped. The account is asked
// first: a cooling-down or unpaid account answers ErrNotAvailable. Any TorBox error is
// returned as it is; the caller downloads as before.
func (s *Service) PickCached(ctx context.Context, policy Policy, rels []Release) ([]Pick, error) {
	if !s.RequestsOn(ctx) {
		return nil, ErrOff
	}
	switch policy {
	case PolicyPrefer:
	case PolicyBest:
		if len(rels) > 1 {
			rels = rels[:1]
		}
	default:
		return nil, nil
	}
	if s.outage() {
		return nil, ErrNotAvailable
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, pickTimeout)
	defer cancel()
	acct, err := s.Provider.Account(ctx)
	if err != nil {
		s.tripOutage(parent, err)
		return nil, fmt.Errorf("TorBox account check: %w", err)
	}
	if !acct.Paid {
		return nil, ErrNotAvailable
	}
	if s.coolingDown(acct) {
		return nil, ErrNotAvailable
	}
	var hashes []string
	for _, r := range rels {
		if h := normHash(r.Hash); validHash(h) && (acct.MaxDownloadBytes <= 0 || r.Size <= acct.MaxDownloadBytes) {
			hashes = append(hashes, h)
		}
	}
	if len(hashes) == 0 {
		return nil, nil
	}
	cached, err := s.Provider.CheckCached(ctx, hashes)
	if err != nil {
		s.tripOutage(parent, err)
		return nil, fmt.Errorf("TorBox cache check: %w", err)
	}
	var out []Pick
	seen := map[string]bool{}
	for _, r := range rels {
		h := normHash(r.Hash)
		cd, ok := cached[h]
		if !ok || seen[h] || !validHash(h) {
			continue
		}
		// The cache's own size counts too: an indexer's listing can understate it.
		size := max(r.Size, cd.Size)
		if acct.MaxDownloadBytes > 0 && size > acct.MaxDownloadBytes {
			continue
		}
		seen[h] = true
		r.Hash = h
		out = append(out, Pick{Release: r, Cached: cd})
	}
	return out, nil
}

// CachedAmong is which of hashes TorBox has cached, for the indicator's equivalents: On or
// Paused (it only reads), bounded like a pick.
func (s *Service) CachedAmong(ctx context.Context, hashes []string) (map[string]Cached, error) {
	if !s.Active(ctx) || s.Provider == nil {
		return nil, ErrOff
	}
	var clean []string
	for _, h := range hashes {
		if h = normHash(h); validHash(h) {
			clean = append(clean, h)
		}
	}
	if len(clean) == 0 {
		return map[string]Cached{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, pickTimeout)
	defer cancel()
	return s.Provider.CheckCached(ctx, clean)
}

// AccountNow is the account as TorBox answers now (On or Paused, bounded like a pick): the
// manual picker reads the plan's per-download limit and whether it may add.
func (s *Service) AccountNow(ctx context.Context) (Account, error) {
	if !s.Active(ctx) || s.Provider == nil {
		return Account{}, ErrOff
	}
	ctx, cancel := context.WithTimeout(ctx, pickTimeout)
	defer cancel()
	return s.Provider.Account(ctx)
}

// CoolingDown reports whether the account says it may not add yet.
func (s *Service) CoolingDown(a Account) bool { return s.coolingDown(a) }

// outagePause is how long the request path leaves TorBox alone after a failed call.
const outagePause = 5 * time.Minute

// outage reports whether a recent failed call pauses the request path.
func (s *Service) outage() bool {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	return s.now().Before(s.pausedUntil)
}

// transient is a provider error that says the provider itself is unwell (TorBox's client:
// a network error, a timeout, a 5xx or 429 answer), as opposed to a refusal about this
// one item or this account.
type transient interface{ Transient() bool }

// tripOutage pauses the request path for outagePause after a TorBox call failed because
// TorBox is unwell: until then every grab downloads as before without asking it. A refusal
// about the item (too large, a duplicate, a limit, any other 4xx) and the caller's own
// cancellation (parent ended) don't pause it; TorBox running out the call's own time
// does. The pause is kept as a time.Time, so it follows the monotonic clock. The cache
// indicator and serving aren't affected.
func (s *Service) tripOutage(parent context.Context, err error) {
	if err == nil || parent.Err() != nil {
		return
	}
	var tr transient
	if !(errors.As(err, &tr) && tr.Transient()) && !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	now := s.now()
	was := func() bool {
		s.pauseMu.Lock()
		defer s.pauseMu.Unlock()
		was := now.Before(s.pausedUntil)
		s.pausedUntil = now.Add(outagePause)
		return was
	}()
	if !was {
		s.log().Warn("debrid: TorBox didn't answer; new downloads skip TorBox for 5 minutes", "err", err)
	}
}

// coolingDown reports whether the account says it may not add yet. TorBox's cooldown is a
// free-plan limit ("upgrade your plan to get unlimited torrents"): user/me still fills in
// cooldown_until on a paid account, so a paid account is never cooling down. An unreadable
// time is no cooldown either. Should TorBox refuse an add anyway (COOLDOWN_LIMIT), the add
// fails and the caller downloads as before.
func (s *Service) coolingDown(a Account) bool {
	if a.Paid {
		return false
	}
	raw := strings.TrimSpace(a.CooldownUntil)
	if raw == "" {
		return false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.After(s.now())
		}
	}
	return false
}

// Acquired is a cached torrent in the account, ready to link.
type Acquired struct {
	Item Item
	// Added: Arrmada added it now (it wasn't in the account). Only then may Discard
	// remove it: an item that was already there (one the owner added on torbox.app, or
	// one Arrmada links already) is never removed by a failed request.
	Added bool
}

// itemGetter is a provider that can read one item (TorBox's mylist with an id).
type itemGetter interface {
	Item(ctx context.Context, itemID string) (Item, error)
}

// Acquire makes sure the cached torrent hash is in the account and waits, a bounded time,
// for it to list its files. An item already in the account with that hash is used as it
// is; otherwise it's added (createtorrent). An item that isn't ready (not cached after all)
// or doesn't list its files in time is discarded and ErrNotCached returned. Only while On.
//
// Acquires of one hash run one at a time, and an add is recorded before it's made: an
// "adding" item row keyed by the hash, written before createtorrent and given the torrent
// id once TorBox answers. So an item Arrmada added is always known as Arrmada's, even when
// the answer was lost or Arrmada stopped between the add and the link: the next Acquire of
// that hash takes the listed item as Arrmada's (owned), and the repoint sweep removes a
// stale one from the account (sweepAdding).
func (s *Service) Acquire(ctx context.Context, hash string) (Acquired, error) {
	if !s.RequestsOn(ctx) {
		return Acquired{}, ErrOff
	}
	hash = normHash(hash)
	if !validHash(hash) {
		return Acquired{}, fmt.Errorf("%w: not an info hash", ErrNotCached)
	}
	unlock := s.lockHash(hash)
	defer unlock()
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, acquireTimeout)
	defer cancel()
	if s.outage() {
		return Acquired{}, ErrNotAvailable
	}
	items, err := s.Provider.List(ctx)
	if err != nil {
		s.tripOutage(parent, err)
		return Acquired{}, fmt.Errorf("TorBox list: %w", err)
	}
	var acq Acquired
	listed := map[string]bool{}
	for _, it := range items {
		listed[it.ID] = true
		if acq.Item.ID == "" && normHash(it.Hash) == hash && !s.beingRemoved(ctx, it.ID) {
			acq.Item = it
		}
	}
	if acq.Item.ID != "" {
		// Already in the account. It's Arrmada's only when an add of Arrmada's got that very
		// torrent id back from TorBox (an "adding" row with the id, not linked yet); then this
		// Acquire takes it over, still Arrmada's. A row without an id never claims anything.
		owned, err := s.claimAdding(acq.Item.ID)
		if err != nil {
			return Acquired{}, fmt.Errorf("read what Arrmada added: %w", err)
		}
		acq.Added = owned
	} else {
		// An earlier add of this hash that never got an id back proves nothing and isn't
		// needed: it goes before the new one starts.
		s.dropNoIDAdding(hash)
		row, err := s.startAdding(hash)
		if err != nil {
			return Acquired{}, fmt.Errorf("record the add: %w", err)
		}
		added, err := s.Provider.Add(ctx, "magnet:?xt=urn:btih:"+hash)
		if err != nil || added.ID == "" {
			// No id came back, so Arrmada can't prove what (if anything) it added: the row
			// goes. If the add did land with its answer lost, the item stays in the account
			// as the owner's (a leak, never a removal of someone else's item).
			s.dropAdding(row)
			if err != nil {
				s.tripOutage(parent, err)
				return Acquired{}, fmt.Errorf("TorBox add: %w", err)
			}
			return Acquired{}, errors.New("TorBox add: no torrent id in the answer")
		}
		// An id the account already listed is TorBox answering an add with the item it has:
		// reused, never Arrmada's, never discarded.
		if listed[added.ID] {
			s.finishAdding(row, added.ID, false)
			acq.Item = Item{ID: added.ID, Hash: hash}
		} else {
			// One ever recorded as not Arrmada's isn't Arrmada's either.
			unowned, err := s.everUnowned(added.ID)
			if err != nil {
				// Unreadable: the id TorBox gave this add is Arrmada's new item. It's removed
				// through the cleanup queue (which never removes an item recorded as someone
				// else's), and the request downloads as before.
				s.finishAdding(row, added.ID, true)
				s.Discard(Acquired{Item: Item{ID: added.ID, Hash: hash}, Added: true})
				return Acquired{}, fmt.Errorf("read the item's owner: %w", err)
			}
			s.finishAdding(row, added.ID, !unowned)
			acq.Item, acq.Added = Item{ID: added.ID, Hash: hash}, !unowned
		}
		if acq.Added {
			s.log().Info("debrid: added a cached torrent to the TorBox account", "torrent_id", added.ID, "hash", hash)
		}
	}
	it, err := s.waitFiles(ctx, acq.Item)
	if err != nil {
		s.Discard(acq)
		return Acquired{}, err
	}
	acq.Item = it
	if acq.Item.Hash == "" {
		acq.Item.Hash = hash
	}
	return acq, nil
}

// itemAdding is an item row written before createtorrent: Arrmada is adding (or added, and
// hasn't linked yet) that hash. remote_id is "" until TorBox answers with the torrent id.
const itemAdding = "adding"

// addingStale is how old an "adding" row must be before the sweep treats it as a leftover.
const addingStale = 15 * time.Minute

// lockHash serializes Acquires of one hash (two passes on one release would otherwise both
// add it, or both take one item).
func (s *Service) lockHash(hash string) (unlock func()) {
	s.hashMu.Lock()
	if s.hashLocks == nil {
		s.hashLocks = map[string]*hashLock{}
	}
	l := s.hashLocks[hash]
	if l == nil {
		l = &hashLock{}
		s.hashLocks[hash] = l
	}
	l.refs++
	s.hashMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.hashMu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.hashLocks, hash)
		}
		s.hashMu.Unlock()
	}
}

type hashLock struct {
	mu   sync.Mutex
	refs int
}

// startAdding writes the "adding" row for hash before the add is made.
func (s *Service) startAdding(hash string) (int64, error) {
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	now := s.now().Unix()
	res, err := s.DB.ExecContext(ctx, `INSERT INTO debrid_items (provider, remote_id, info_hash, name, added_at, last_seen_at, status, owned)
		VALUES ('torbox', '', ?, '', ?, ?, ?, 1)`, hash, now, now, itemAdding)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// finishAdding gives the "adding" row the torrent id TorBox answered with. An item that
// wasn't Arrmada's add after all (mine false) loses its row: it's someone else's.
func (s *Service) finishAdding(row int64, remote string, mine bool) {
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	var err error
	if mine {
		_, err = s.DB.ExecContext(ctx, `UPDATE debrid_items SET remote_id = ? WHERE id = ? AND status = ?`, remote, row, itemAdding)
	} else {
		_, err = s.DB.ExecContext(ctx, `DELETE FROM debrid_items WHERE id = ? AND status = ?`, row, itemAdding)
	}
	if err != nil {
		s.log().Warn("debrid: couldn't record an add", "torrent_id", remote, "err", err)
	}
}

// dropAdding removes an "adding" row whose add got no id back.
func (s *Service) dropAdding(row int64) {
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_items WHERE id = ? AND status = ?`, row, itemAdding); err != nil {
		s.log().Warn("debrid: couldn't forget a refused add", "err", err)
	}
}

// claimAdding reports whether listed item remote was added by Arrmada: an "adding" row
// carries that very id (TorBox gave it to Arrmada's add) and the id was never recorded as
// someone else's. The row's clock starts again (it's in use).
func (s *Service) claimAdding(remote string) (bool, error) {
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	var row int64
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM debrid_items WHERE provider = 'torbox' AND status = ? AND remote_id = ? ORDER BY id LIMIT 1`,
		itemAdding, remote).Scan(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var unowned int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_items WHERE provider = 'torbox' AND remote_id = ? AND owned = 0`, remote).Scan(&unowned); err != nil {
		return false, err
	}
	if unowned > 0 {
		return false, nil
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE debrid_items SET added_at = ? WHERE id = ?`, s.now().Unix(), row)
	return err == nil, err
}

// dropNoIDAdding forgets earlier adds of hash that never got an id back.
func (s *Service) dropNoIDAdding(hash string) {
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_items WHERE status = ? AND remote_id = '' AND info_hash = ?`, itemAdding, hash); err != nil {
		s.log().Warn("debrid: couldn't forget an unfinished add", "err", err)
	}
}

// sweepAdding tidies "adding" rows older than addingStale (an Acquire that ended without a
// link or a discard: a crash, a panic). Arrmada removes an item only by the id TorBox gave
// its own add:
//   - a row with that id is removed from the account as Arrmada's (the cleanup queue, which
//     never removes an id ever recorded as someone else's). When another row records the
//     same id (it's linked, or reused) only the stale row goes;
//   - a row with no id is simply dropped. It's never matched by hash to anything listed: if
//     the add did land with its answer lost, the item stays in the account as the owner's.
func (s *Service) sweepAdding(ctx context.Context) {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	cut := s.now().Add(-addingStale).Unix()
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_items WHERE status = ? AND remote_id = '' AND added_at < ?`, itemAdding, cut); err != nil {
		return
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_items WHERE status = ? AND added_at < ?
		AND EXISTS (SELECT 1 FROM debrid_items o WHERE o.provider = debrid_items.provider AND o.remote_id = debrid_items.remote_id AND o.id <> debrid_items.id)`,
		itemAdding, cut); err != nil {
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, remote_id FROM debrid_items WHERE status = ? AND remote_id <> '' AND added_at < ?`, itemAdding, cut)
	if err != nil {
		return
	}
	type row struct {
		id     int64
		remote string
	}
	var stale []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.remote) == nil {
			stale = append(stale, r)
		}
	}
	rows.Close()
	for _, r := range stale {
		s.log().Info("debrid: removing a TorBox item Arrmada added but never used", "torrent_id", r.remote)
		if err := s.markForDeleteLocked(ctx, r.id); err != nil {
			s.log().Warn("debrid: couldn't queue an unused TorBox item's removal", "torrent_id", r.remote, "err", err)
		}
	}
}

// beingRemoved reports whether Arrmada is removing torrent remote from the account: such
// an item may vanish any moment, so a request adds the hash again instead. An item Arrmada
// didn't add is never removed, so it never is.
func (s *Service) beingRemoved(ctx context.Context, remote string) bool {
	var status string
	err := s.DB.QueryRowContext(ctx, `SELECT status FROM debrid_items WHERE provider = 'torbox' AND remote_id = ? AND owned = 1`, remote).Scan(&status)
	return err == nil && (status == itemDeleting || status == itemDeleted)
}

// everUnowned reports whether torrent remote was ever recorded as not Arrmada's. It reads
// on its own short context, so the caller's deadline running out can't read as "unowned";
// a real error is returned, never guessed either way.
func (s *Service) everUnowned(remote string) (bool, error) {
	ctx, cancel := bookkeeping()
	defer cancel()
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_items WHERE provider = 'torbox' AND remote_id = ? AND owned = 0`, remote).Scan(&n)
	return n > 0, err
}

// waitFiles asks for the item until it lists its files, ready, or the wait runs out.
func (s *Service) waitFiles(ctx context.Context, it Item) (Item, error) {
	deadline := time.NewTimer(filesWait)
	defer deadline.Stop()
	for {
		got, err := s.readItem(ctx, it.ID)
		switch {
		case err == nil && len(got.Files) > 0 && ready(got.State):
			if got.ID == "" {
				got.ID = it.ID
			}
			return got, nil
		case err == nil && failedState(got.State):
			return Item{}, fmt.Errorf("%w: TorBox says %q", ErrNotCached, got.State)
		}
		t := time.NewTimer(filesPoll)
		select {
		case <-ctx.Done():
			t.Stop()
			return Item{}, fmt.Errorf("%w: TorBox didn't list the files in time", ErrNotCached)
		case <-deadline.C:
			t.Stop()
			return Item{}, fmt.Errorf("%w: TorBox didn't list the files in time", ErrNotCached)
		case <-t.C:
		}
	}
}

// readItem is one item with its files.
func (s *Service) readItem(ctx context.Context, id string) (Item, error) {
	if g, ok := s.Provider.(itemGetter); ok {
		return g.Item(ctx, id)
	}
	items, err := s.Provider.List(ctx)
	if err != nil {
		return Item{}, err
	}
	for _, it := range items {
		if it.ID == id {
			return it, nil
		}
	}
	return Item{}, fmt.Errorf("TorBox item %s isn't in the account", id)
}

// ready reports whether a TorBox download state means the files can be read now. An empty
// state (a provider that doesn't say) counts as ready once files are listed.
func ready(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "cached", "completed", "uploading", "seeding", "stalled (no seeds)", "paused":
		return true
	}
	return strings.HasPrefix(strings.ToLower(state), "complete")
}

// failedState reports a state that will never become ready by waiting.
func failedState(state string) bool {
	st := strings.ToLower(state)
	return strings.Contains(st, "error") || strings.Contains(st, "fail")
}

// Discard removes an item a request added but never linked, through the cleanup queue
// (so a failure is retried and shown on the Debrid card). An item that was already in the
// account, or one any file uses, is left alone.
func (s *Service) Discard(acq Acquired) {
	if !acq.Added || acq.Item.ID == "" {
		return
	}
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	var id int64
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM debrid_items WHERE provider = 'torbox' AND remote_id = ?`, acq.Item.ID).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		now := s.now().Unix()
		// Only reached for an item Acquire added itself (acq.Added): it's Arrmada's.
		res, ierr := s.DB.ExecContext(ctx, `INSERT INTO debrid_items (provider, remote_id, info_hash, name, added_at, last_seen_at, status, owned)
			VALUES ('torbox', ?, ?, ?, ?, ?, ?, 1)`, acq.Item.ID, normHash(acq.Item.Hash), acq.Item.Name, now, now, itemDeleting)
		if ierr != nil {
			s.log().Warn("debrid: couldn't queue an unused TorBox item's removal", "torrent_id", acq.Item.ID, "err", ierr)
			return
		}
		id, _ = res.LastInsertId()
		s.queueItemDelete(id)
	case err == nil:
		if merr := s.markForDeleteLocked(ctx, id); merr != nil {
			s.log().Warn("debrid: couldn't queue an unused TorBox item's removal", "torrent_id", acq.Item.ID, "err", merr)
		}
	default:
		s.log().Warn("debrid: couldn't queue an unused TorBox item's removal", "torrent_id", acq.Item.ID, "err", err)
	}
}

// UnlinkRequest names a link a request made (LinkFile) whose import then failed.
type UnlinkRequest struct {
	Kind        RowKind
	ID          int64
	LibraryPath string
	// Target is where LinkFile pointed the link ("" leaves the link alone: another row
	// still uses it, and only this row's record is put back).
	Target string
	FileID int64 // the debrid_files row LinkFile recorded
	// Previous and PrevFileID are LinkResult's: where a replaced link pointed, and the file
	// the row was served by before (0: it was local).
	Previous   string
	PrevFileID int64
}

// Unlink takes back what LinkFile did for a request whose import failed:
//   - the link: a new one is removed, a relinked one pointed back at Previous, and only
//     while it's still the link LinkFile made (never anything else at the path). A link
//     replaced over a recorded TorBox file that's gone or going away is removed; one
//     Arrmada had no record of is always pointed back, never deleted;
//   - the row's record: back to the file it was served by while that file is still
//     recorded and its item isn't being removed (else local). A record that can't be read
//     leaves everything as it is;
//   - the TorBox file and item, forgotten once nothing uses them, and the item removed
//     from the account only when Arrmada added it (deleteItem).
func (s *Service) Unlink(_ context.Context, u UnlinkRequest) {
	table, ok := u.Kind.table()
	if !ok {
		return
	}
	lib := filepath.Clean(u.LibraryPath)
	// The path's lock first, then cleanupMu: LinkFile's order. cleanupMu isn't held while
	// the link is put back or removed below; it's taken again for the record (and for the
	// one removal a late re-check needs, still under the path's lock).
	if u.Target != "" {
		unlock := debridpath.Lock(lib)
		defer unlock()
	}
	ctx, cancel := bookkeeping()
	defer cancel()

	// The earlier file is put back only while it's still recorded and its item isn't being
	// removed; otherwise the row is local. Only "no such row" says it's gone: any other
	// error leaves everything as it is (never a guess that makes a row local or removes a
	// link).
	prevOK := func() (bool, error) {
		if u.PrevFileID <= 0 {
			return false, nil
		}
		var status string
		var owned int
		err := s.DB.QueryRowContext(ctx, `SELECT i.status, i.owned FROM debrid_files f JOIN debrid_items i ON i.id = f.item_id WHERE f.id = ?`, u.PrevFileID).Scan(&status, &owned)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return !(owned == 1 && (status == itemDeleting || status == itemDeleted)), nil
	}
	ok, err := func() (bool, error) {
		s.cleanupMu.Lock()
		defer s.cleanupMu.Unlock()
		return prevOK()
	}()
	if err != nil {
		s.log().Warn("debrid: couldn't undo a link: its earlier record can't be read; leaving it as it is", "path", lib, "err", err)
		return
	}

	// The link. Only while it's still the one LinkFile made:
	//   - it replaced nothing (Previous ""): removed;
	//   - it replaced the same target: left;
	//   - it replaced another link: pointed back at it, unless that link's TorBox file is
	//     recorded (PrevFileID) and gone or going away, when it's removed. A link Arrmada had
	//     no record of (PrevFileID 0: a library from another tool, a row made local while
	//     its link stayed) is always pointed back, never deleted.
	restored := false
	if u.Target != "" {
		if t, err := os.Readlink(lib); err == nil && t == u.Target {
			var err error
			switch {
			case u.Previous == "":
				err = os.Remove(lib)
			case u.PrevFileID > 0 && !ok:
				// The earlier file is gone or going away: whatever the target, the link
				// would point at an item that's leaving, and the row becomes local.
				err = os.Remove(lib)
			case u.Previous == u.Target:
				restored = true // it's the earlier link already (looked at again below)
			default:
				err = debridpath.SwapLinkLocked(lib, u.Target, u.Previous)
				restored = err == nil
			}
			if err != nil {
				s.log().Warn("debrid: couldn't take back a link", "path", lib, "err", err)
			}
		}
	}

	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	prev := int64(0)
	if u.PrevFileID > 0 {
		// Looked at again: the item may have started going away while the link was put back.
		again, err := prevOK()
		switch {
		case err != nil:
			s.log().Warn("debrid: couldn't undo a link's record: its earlier record can't be read", "path", lib, "err", err)
			return
		case again:
			prev = u.PrevFileID
		case restored:
			// Pointed back at a file that's going away after all: the link goes, as above.
			if t, err := os.Readlink(lib); err == nil && t == u.Previous {
				_ = os.Remove(lib)
			}
		}
	}
	source := "local"
	if prev > 0 {
		source = "debrid"
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET source = ?, debrid_file_id = ? WHERE id = ? AND debrid_file_id = ?`,
		source, prev, u.ID, u.FileID); err != nil {
		s.log().Warn("debrid: couldn't undo a link's record", "path", lib, "err", err)
	}
	if u.FileID > 0 && u.FileID != prev {
		if err := s.dropUnusedFileLocked(ctx, u.FileID); err != nil {
			s.log().Warn("debrid: couldn't forget an unused TorBox file", "err", err)
		}
	}
	s.bumpDAV()
}

// RowServed reports whether a film track or episode row is served from TorBox: recorded
// so, and its file a debrid link. Off, it's false and nothing is read.
func (s *Service) RowServed(ctx context.Context, kind RowKind, id int64, path string) bool {
	table, ok := kind.table()
	if !ok || !s.Active(ctx) || path == "" {
		return false
	}
	var source string
	if err := s.DB.QueryRowContext(ctx, `SELECT source FROM `+table+` WHERE id = ?`, id).Scan(&source); err != nil {
		return false
	}
	return source == "debrid" && debridpath.IsLink(path)
}
