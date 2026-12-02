-- 0361_debrid_search_activity: what the search for other TorBox releases did, for the
-- Debrid card (docs/roadmap/DEBRID.md, "As built (search info)"). Read only: it records
-- each search, never acts on it. Nothing reads or writes it while the debrid switch is Off.
--
-- debrid_equiv_activity keeps the most recent ~500 searches (older rows are pruned on
-- insert). Titles aren't stored: they're joined at read time, so a rename shows and a
-- deleted title reads as gone.
--   media, title_id, season  the film (season 0) or the season of a show searched; season
--                            0 for a show is the whole show (a title check that didn't
--                            search: Keep local, anime, the pace)
--   at                       unix seconds
--   source                   'library' (the paced search, the daily library check) |
--                            'check' (a title's Check TorBox)
--   outcome                  'found' | 'none' | 'failed' | 'skipped' | 'rechecked'
--   reason                   why skipped or rechecked: 'keep_local' | 'anime' | 'pace' |
--                            'dropped' (TorBox no longer has the release found)
--   releases, in_profile, cached, matched  the search's counts, step by step
--   matched_files, matched_bytes           the local files a cached release would serve
--   error                    a failed search's error, short and redacted
--   next_due                 unix seconds of the next search (0: not known; -1: not
--                            searched again while TorBox has what was found)
--   fresh                    1 while the title is new (searched again daily)
CREATE TABLE debrid_equiv_activity (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media         TEXT NOT NULL,
    title_id      INTEGER NOT NULL,
    season        INTEGER NOT NULL DEFAULT 0,
    at            INTEGER NOT NULL DEFAULT 0,
    source        TEXT NOT NULL DEFAULT 'library',
    outcome       TEXT NOT NULL DEFAULT '',
    reason        TEXT NOT NULL DEFAULT '',
    releases      INTEGER NOT NULL DEFAULT 0,
    in_profile    INTEGER NOT NULL DEFAULT 0,
    cached        INTEGER NOT NULL DEFAULT 0,
    matched       INTEGER NOT NULL DEFAULT 0,
    matched_files INTEGER NOT NULL DEFAULT 0,
    matched_bytes INTEGER NOT NULL DEFAULT 0,
    error         TEXT NOT NULL DEFAULT '',
    next_due      INTEGER NOT NULL DEFAULT 0,
    fresh         INTEGER NOT NULL DEFAULT 0
);
