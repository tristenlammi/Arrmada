package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	ctx, cancel := context.WithTimeout(ctx, pickTimeout)
	defer cancel()
	acct, err := s.Provider.Account(ctx)
	if err != nil {
		s.tripOutage(err)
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
		s.tripOutage(err)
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

// outagePause is how long the request path leaves TorBox alone after a failed call.
const outagePause = 5 * time.Minute

// outage reports whether a recent failed call pauses the request path.
func (s *Service) outage() bool { return s.now().Unix() < s.pausedUntil.Load() }

// tripOutage pauses the request path for outagePause after a failed TorBox call (a
// timeout, a network error, an error answer): until then every grab downloads as before
// without asking TorBox. The cache indicator and serving aren't affected.
func (s *Service) tripOutage(err error) {
	until := s.now().Add(outagePause).Unix()
	if old := s.pausedUntil.Swap(until); old < s.now().Unix() {
		s.log().Warn("debrid: TorBox call failed; new downloads skip TorBox for 5 minutes", "err", err)
	}
}

// coolingDown reports whether the account says it may not add yet. An unreadable time is
// no cooldown (the add itself would then fail, and the caller downloads as before).
func (s *Service) coolingDown(a Account) bool {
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
func (s *Service) Acquire(ctx context.Context, hash string) (Acquired, error) {
	if !s.RequestsOn(ctx) {
		return Acquired{}, ErrOff
	}
	hash = normHash(hash)
	if !validHash(hash) {
		return Acquired{}, fmt.Errorf("%w: not an info hash", ErrNotCached)
	}
	ctx, cancel := context.WithTimeout(ctx, acquireTimeout)
	defer cancel()
	if s.outage() {
		return Acquired{}, ErrNotAvailable
	}
	items, err := s.Provider.List(ctx)
	if err != nil {
		s.tripOutage(err)
		return Acquired{}, fmt.Errorf("TorBox list: %w", err)
	}
	var acq Acquired
	for _, it := range items {
		if normHash(it.Hash) == hash && !s.beingRemoved(ctx, it.ID) {
			acq.Item = it
			break
		}
	}
	if acq.Item.ID == "" {
		added, err := s.Provider.Add(ctx, "magnet:?xt=urn:btih:"+hash)
		if err != nil {
			s.tripOutage(err)
			return Acquired{}, fmt.Errorf("TorBox add: %w", err)
		}
		if added.ID == "" {
			return Acquired{}, errors.New("TorBox add: no torrent id in the answer")
		}
		acq.Item, acq.Added = Item{ID: added.ID, Hash: hash}, true
		s.log().Info("debrid: added a cached torrent to the TorBox account", "torrent_id", added.ID, "hash", hash)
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

// beingRemoved reports whether Arrmada is removing torrent remote from the account: such
// an item may vanish any moment, so a request adds the hash again instead.
func (s *Service) beingRemoved(ctx context.Context, remote string) bool {
	var status string
	err := s.DB.QueryRowContext(ctx, `SELECT status FROM debrid_items WHERE provider = 'torbox' AND remote_id = ?`, remote).Scan(&status)
	return err == nil && (status == itemDeleting || status == itemDeleted)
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
		res, ierr := s.DB.ExecContext(ctx, `INSERT INTO debrid_items (provider, remote_id, info_hash, name, added_at, last_seen_at, status)
			VALUES ('torbox', ?, ?, ?, ?, ?, ?)`, acq.Item.ID, normHash(acq.Item.Hash), acq.Item.Name, now, now, itemDeleting)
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
//     while it's still the link LinkFile made (never anything else at the path);
//   - the row's record: back to the file it was served by, or local;
//   - the TorBox file and item, forgotten once nothing uses them, and the item removed
//     from the account only when Arrmada added it (deleteItem).
func (s *Service) Unlink(ctx context.Context, u UnlinkRequest) {
	table, ok := u.Kind.table()
	if !ok {
		return
	}
	lib := filepath.Clean(u.LibraryPath)
	if u.Target != "" {
		unlock := debridpath.Lock(lib)
		if t, err := os.Readlink(lib); err == nil && t == u.Target {
			var err error
			if u.Previous != "" && u.Previous != u.Target {
				err = debridpath.SwapLinkLocked(lib, u.Target, u.Previous)
			} else if u.Previous == "" {
				err = os.Remove(lib)
			}
			if err != nil {
				s.log().Warn("debrid: couldn't take back a link", "path", lib, "err", err)
			}
		}
		unlock()
	}
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	source := "local"
	if u.PrevFileID > 0 {
		source = "debrid"
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET source = ?, debrid_file_id = ? WHERE id = ? AND debrid_file_id = ?`,
		source, u.PrevFileID, u.ID, u.FileID); err != nil {
		s.log().Warn("debrid: couldn't undo a link's record", "path", lib, "err", err)
	}
	if u.FileID > 0 && u.FileID != u.PrevFileID {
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
