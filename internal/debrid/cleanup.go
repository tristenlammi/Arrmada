package debrid

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/tristenlammi/arrmada/internal/safego"
)

// Tidying up after a debrid link is deleted (debridpath's unlink hook): the films and
// episodes recorded at that path become local again (with no file, which the delete itself
// records), a TorBox file nothing uses is forgotten, and its item is removed from the
// TorBox account once none of its files is used. The account call runs in the background,
// never inside the request that deleted the link; until it succeeds the item's row stays
// (so the switch can't be turned Off with an item still in the account) and the next
// repoint sweep tries again (pruneOrphans).

// onUnlinked hears that the debrid link at libPath was deleted for good.
func (s *Service) onUnlinked(libPath, _ string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.forgetLink(ctx, libPath); err != nil {
		s.log().Warn("debrid: couldn't tidy up after a deleted link", "path", libPath, "err", err)
	}
	s.bumpDAV()
}

func (s *Service) forgetLink(ctx context.Context, libPath string) error {
	refs := []struct{ table, col string }{{"movies", "movie_file_path"}, {"movie_versions", "file_path"}, {"episodes", "file_path"}}
	fileIDs := map[int64]bool{}
	for _, r := range refs {
		rows, err := s.DB.QueryContext(ctx, `SELECT debrid_file_id FROM `+r.table+` WHERE source = 'debrid' AND `+r.col+` = ?`, libPath)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil && id > 0 {
				fileIDs[id] = true
			}
		}
		rows.Close()
		if _, err := s.DB.ExecContext(ctx, `UPDATE `+r.table+` SET source = 'local', debrid_file_id = 0 WHERE source = 'debrid' AND `+r.col+` = ?`, libPath); err != nil {
			return err
		}
	}
	for id := range fileIDs {
		if err := s.dropUnusedFile(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// fileInUse reports whether any film or episode still uses debrid file id.
func (s *Service) fileInUse(ctx context.Context, id int64) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM movies WHERE source = 'debrid' AND debrid_file_id = ?) +
		(SELECT COUNT(*) FROM movie_versions WHERE source = 'debrid' AND debrid_file_id = ?) +
		(SELECT COUNT(*) FROM episodes WHERE source = 'debrid' AND debrid_file_id = ?)`, id, id, id).Scan(&n)
	return n > 0, err
}

// dropUnusedFile forgets a debrid file nothing uses, and queues its item's removal from the
// TorBox account once none of the item's files is used.
func (s *Service) dropUnusedFile(ctx context.Context, id int64) error {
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
	s.queueItemDelete(itemID)
	return nil
}

// queueItemDelete removes item row itemID's torrent from the TorBox account in the
// background, then its row, but only while it still has no files (a new link to it in
// between keeps it). A failure leaves the row for the next try.
func (s *Service) queueItemDelete(itemID int64) {
	s.cleanupWG.Add(1)
	go func() {
		defer s.cleanupWG.Done()
		_ = safego.Call(s.log(), "debrid: remove an unused TorBox item", func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s.cleanupMu.Lock() // one at a time, so a relink can't race the row's removal
			defer s.cleanupMu.Unlock()
			var remote string
			var left int
			if err := s.DB.QueryRowContext(ctx, `SELECT remote_id, (SELECT COUNT(*) FROM debrid_files WHERE item_id = ?) FROM debrid_items WHERE id = ?`, itemID, itemID).Scan(&remote, &left); err != nil || left > 0 {
				return nil // gone already, or used again
			}
			if remote != "" && s.Provider != nil {
				if err := s.Provider.Delete(ctx, remote); err != nil {
					s.log().Warn("debrid: couldn't remove an unused item from the TorBox account; trying again later", "torrent_id", remote, "err", err)
					return nil
				}
				s.log().Info("debrid: removed an item no file uses from the TorBox account", "torrent_id", remote)
			}
			_, err := s.DB.ExecContext(ctx, `DELETE FROM debrid_items WHERE id = ? AND NOT EXISTS (SELECT 1 FROM debrid_files WHERE item_id = ?)`, itemID, itemID)
			return err
		})
	}()
}

// WaitCleanup waits for queued TorBox removals (tests, shutdown).
func (s *Service) WaitCleanup() { s.cleanupWG.Wait() }

// pruneOrphans forgets TorBox files no film or episode uses (a title deleted while its
// link wasn't at its recorded path) and queues the removal of items with no files left.
func (s *Service) pruneOrphans(ctx context.Context) {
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
		if err := s.dropUnusedFile(ctx, id); err != nil {
			s.log().Warn("debrid: couldn't forget an unused TorBox file", "err", err)
		}
	}
	irows, err := s.DB.QueryContext(ctx, `SELECT id FROM debrid_items i WHERE NOT EXISTS (SELECT 1 FROM debrid_files WHERE item_id = i.id)`)
	if err != nil {
		return
	}
	var items []int64
	for irows.Next() {
		var id int64
		if irows.Scan(&id) == nil {
			items = append(items, id)
		}
	}
	irows.Close()
	for _, id := range items {
		s.queueItemDelete(id)
	}
	if len(ids) > 0 || len(items) > 0 {
		s.bumpDAV()
	}
}

// bumpDAV tells the WebDAV its listing changed (DAVGen).
func (s *Service) bumpDAV() { s.davGen.Add(1) }

// DAVGen changes whenever a linked file is added or forgotten, so the WebDAV can cache its
// listing until then.
func (s *Service) DAVGen() uint64 { return s.davGen.Load() }
