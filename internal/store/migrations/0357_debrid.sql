-- 0357_debrid: TorBox (debrid) as an optional second source (docs/roadmap/DEBRID.md).
--
-- Off by default. With the switch off nothing reads or writes any of this: every default
-- below means "a local file, never checked against TorBox", which is what every row from
-- before this migration is.
--
-- debrid_items is a torrent in the TorBox account (remote_id is TorBox's torrent id);
-- debrid_files is one file inside it. Nothing uses them before Phase 2 (serving).
CREATE TABLE debrid_items (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    provider     TEXT NOT NULL DEFAULT 'torbox',
    remote_id    TEXT NOT NULL DEFAULT '',
    info_hash    TEXT NOT NULL DEFAULT '',
    name         TEXT NOT NULL DEFAULT '',
    added_at     INTEGER NOT NULL DEFAULT 0, -- unix seconds
    last_seen_at INTEGER NOT NULL DEFAULT 0, -- unix seconds
    status       TEXT NOT NULL DEFAULT 'ok', -- ok | missing | lost
    pinned       INTEGER NOT NULL DEFAULT 0  -- kept in permanent storage (AirLock)
);
CREATE INDEX idx_debrid_items_hash ON debrid_items(info_hash);

CREATE TABLE debrid_files (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    item_id        INTEGER NOT NULL REFERENCES debrid_items(id) ON DELETE CASCADE,
    remote_file_id TEXT NOT NULL DEFAULT '',
    path           TEXT NOT NULL DEFAULT '', -- inside the item, as TorBox lists it
    size           INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_debrid_files_item ON debrid_files(item_id);

-- Per file: where it comes from and whether TorBox has it cached.
--   source           'local' | 'debrid'
--   debrid_file_id   debrid_files.id when source = 'debrid', else 0
--   cache_state      'exact' | 'equivalent' | 'none' | '' (unchecked, or no recorded hash)
--   cache_checked_at unix seconds of the last check, 0 = never
-- A film's default track is the movies row itself; every other track is a movie_versions
-- row (the same split as lang_escaped in 0356), so movies gets the columns too.
ALTER TABLE movies ADD COLUMN source TEXT NOT NULL DEFAULT 'local';
ALTER TABLE movies ADD COLUMN debrid_file_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE movies ADD COLUMN cache_state TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN cache_checked_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE movie_versions ADD COLUMN source TEXT NOT NULL DEFAULT 'local';
ALTER TABLE movie_versions ADD COLUMN debrid_file_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE movie_versions ADD COLUMN cache_state TEXT NOT NULL DEFAULT '';
ALTER TABLE movie_versions ADD COLUMN cache_checked_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE episodes ADD COLUMN source TEXT NOT NULL DEFAULT 'local';
ALTER TABLE episodes ADD COLUMN debrid_file_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE episodes ADD COLUMN cache_state TEXT NOT NULL DEFAULT '';
ALTER TABLE episodes ADD COLUMN cache_checked_at INTEGER NOT NULL DEFAULT 0;
