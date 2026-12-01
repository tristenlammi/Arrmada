-- 0359_debrid_equivalents: TorBox copies of other releases (docs/roadmap/DEBRID.md, "As
-- built (equivalents)"). Nothing reads or writes these while the debrid switch is Off.
--
-- debrid_equivalents is the cached release found for a film track or episode whose own
-- torrent isn't cached (cache_state 'equivalent'): the one Delete (Locally) would swap the
-- local file for. It describes the local file it was found for (local_path, local_size):
-- a row whose file changed since is stale and never used.
--   kind          'movie' (a film's default track) | 'version' | 'episode'
--   row_id        the movies / movie_versions / episodes id
--   info_hash     the cached torrent
--   release_title the indexer's name for it; indexer where it was found
--   file_name     the matching file inside the torrent, as TorBox lists it ('' when TorBox
--                 didn't list the files: found when the torrent is added)
--   file_size     its size (0 when unknown)
--   quality       e.g. "1080p WEB-DL"; resolution e.g. "1080p"
CREATE TABLE debrid_equivalents (
    kind          TEXT NOT NULL,
    row_id        INTEGER NOT NULL,
    info_hash     TEXT NOT NULL,
    release_title TEXT NOT NULL DEFAULT '',
    indexer       TEXT NOT NULL DEFAULT '',
    file_name     TEXT NOT NULL DEFAULT '',
    file_size     INTEGER NOT NULL DEFAULT 0,
    quality       TEXT NOT NULL DEFAULT '',
    resolution    TEXT NOT NULL DEFAULT '',
    local_path    TEXT NOT NULL DEFAULT '',
    local_size    INTEGER NOT NULL DEFAULT 0,
    found_at      INTEGER NOT NULL DEFAULT 0, -- unix seconds
    PRIMARY KEY (kind, row_id)
);

-- debrid_equiv_searches is the paced library search for those copies: one row per film
-- (season 0) or per season of a show, with when it was last searched. A film or season
-- searched less than 14 days ago isn't searched again.
CREATE TABLE debrid_equiv_searches (
    media       TEXT NOT NULL,              -- 'movie' | 'series'
    title_id    INTEGER NOT NULL,
    season      INTEGER NOT NULL DEFAULT 0, -- 0 for a film
    searched_at INTEGER NOT NULL DEFAULT 0, -- unix seconds
    found       INTEGER NOT NULL DEFAULT 0, -- files a cached copy was found for
    error       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (media, title_id, season)
);
