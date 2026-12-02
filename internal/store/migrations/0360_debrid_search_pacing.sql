-- 0360_debrid_search_pacing: how often the paced search for other TorBox releases looks at
-- a film or season again (docs/roadmap/DEBRID.md, "As built (search pacing + bulk)").
-- Nothing reads or writes these while the debrid switch is Off.
--
--   empty_runs  searches in a row that found nothing (0 after one that found something,
--               and while the title is new: a release in the last 60 days or a file
--               imported in the last 30). One empty search waits 30 days, two 60, then 90.
--   recheck     1 when the daily library check found the release recorded for one of its
--               files no longer cached on TorBox: due for a search again now.
ALTER TABLE debrid_equiv_searches ADD COLUMN empty_runs INTEGER NOT NULL DEFAULT 0;
ALTER TABLE debrid_equiv_searches ADD COLUMN recheck INTEGER NOT NULL DEFAULT 0;
