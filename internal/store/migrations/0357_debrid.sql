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
    pinned       INTEGER NOT NULL DEFAULT 0, -- kept in permanent storage (AirLock)
    -- owned: Arrmada added it to the account (createtorrent). An item that was already in
    -- the account (the owner added it on torbox.app) is 0: Arrmada forgets its rows but
    -- never removes it from the account.
    owned        INTEGER NOT NULL DEFAULT 1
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

-- A file replaced while debrid is On or Paused (an upgrade, a Convert, a rename, a delete)
-- loses its cache state until the next check, so a badge never describes a file that's no
-- longer there and Delete (Locally) never acts on a stale "exact". Each trigger reads the
-- switch first: with it Off (no row, or 'off') it writes nothing, so Off still never
-- touches these columns. Only a real change to the path, the size or whether there's a
-- file counts; the cache check's own writes don't fire them.
CREATE TRIGGER debrid_movies_file_changed AFTER UPDATE OF has_file, movie_file_path, media_json ON movies
WHEN COALESCE((SELECT value FROM settings WHERE key = 'debrid.enabled'), '') IN ('on', 'paused')
 AND (OLD.has_file IS NOT NEW.has_file OR OLD.movie_file_path IS NOT NEW.movie_file_path
      OR (CASE WHEN json_valid(OLD.media_json) THEN json_extract(OLD.media_json, '$.size_bytes') END)
         IS NOT (CASE WHEN json_valid(NEW.media_json) THEN json_extract(NEW.media_json, '$.size_bytes') END))
 AND (NEW.cache_state != '' OR NEW.cache_checked_at != 0)
BEGIN
    UPDATE movies SET cache_state = '', cache_checked_at = 0 WHERE id = NEW.id;
END;

CREATE TRIGGER debrid_versions_file_changed AFTER UPDATE OF has_file, file_path, size_bytes ON movie_versions
WHEN COALESCE((SELECT value FROM settings WHERE key = 'debrid.enabled'), '') IN ('on', 'paused')
 AND (OLD.has_file IS NOT NEW.has_file OR OLD.file_path IS NOT NEW.file_path OR OLD.size_bytes IS NOT NEW.size_bytes)
 AND (NEW.cache_state != '' OR NEW.cache_checked_at != 0)
BEGIN
    UPDATE movie_versions SET cache_state = '', cache_checked_at = 0 WHERE id = NEW.id;
END;

CREATE TRIGGER debrid_episodes_file_changed AFTER UPDATE OF has_file, file_path, size_bytes ON episodes
WHEN COALESCE((SELECT value FROM settings WHERE key = 'debrid.enabled'), '') IN ('on', 'paused')
 AND (OLD.has_file IS NOT NEW.has_file OR OLD.file_path IS NOT NEW.file_path OR OLD.size_bytes IS NOT NEW.size_bytes)
 AND (NEW.cache_state != '' OR NEW.cache_checked_at != 0)
BEGIN
    UPDATE episodes SET cache_state = '', cache_checked_at = 0 WHERE id = NEW.id;
END;

-- Requests (Phase 3). Nothing reads these while the switch is Off.
--
-- debrid_policies is a quality profile's TorBox policy, by its reference ('custom:12', a
-- preset's name): 'prefer' (take the best cached release that meets the profile), 'best'
-- (only when the release Arrmada would pick anyway is cached) or 'never'. A profile with
-- no row is 'prefer', the default.
CREATE TABLE debrid_policies (
    profile TEXT PRIMARY KEY,
    policy  TEXT NOT NULL DEFAULT 'prefer'
);

-- debrid_keep_local is a film or show that never goes to TorBox (media 'movie' | 'series').
CREATE TABLE debrid_keep_local (
    media    TEXT NOT NULL,
    title_id INTEGER NOT NULL,
    PRIMARY KEY (media, title_id)
);
