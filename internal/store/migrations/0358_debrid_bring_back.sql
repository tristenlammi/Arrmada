-- 0358_debrid_bring_back: "Bring back locally" for files served from TorBox (Phase 4 of
-- docs/roadmap/DEBRID.md). Nothing reads or writes it while the debrid switch is Off.
--
-- A row is a film track or episode served from TorBox that an admin asked to have on local
-- disk again: the grabbing treats it as wanted (without TorBox), and the import of the
-- local file replaces its link the normal way. A row whose file is no longer served from
-- TorBox (the local file landed, or it was deleted) is dropped by the repoint sweep.
--   kind     'movie' (a film's default track) | 'version' | 'episode'
--   row_id   the movies / movie_versions / episodes id
--   media    'movie' | 'series', title_id the film or show (for the searches)
CREATE TABLE debrid_bring_back (
    kind     TEXT NOT NULL,
    row_id   INTEGER NOT NULL,
    media    TEXT NOT NULL,
    title_id INTEGER NOT NULL,
    added_at INTEGER NOT NULL DEFAULT 0, -- unix seconds
    PRIMARY KEY (kind, row_id)
);
CREATE INDEX idx_debrid_bring_back_title ON debrid_bring_back(media, title_id);
