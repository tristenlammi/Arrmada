-- 0364_retire_native_mam: the built-in MyAnonaMouse integration was removed; MyAnonaMouse
-- is reached through Prowlarr now (a synced row is an ordinary Torznab indexer).
--
-- A row of the old kind is kept, not deleted: nothing references indexers by id, but the
-- row is how the admin finds out (its card on Connections carries the note below, and the
-- health check for indexers Arrmada can no longer use repeats it) and it goes when they
-- delete it. It is made inert here:
--   - switched off, and its kind has no searcher, so nothing searches, tests or grabs
--     through it, and an edit that keeps the kind is refused;
--   - its saved session and any other stored secret are wiped, so no credential for the
--     site stays in Arrmada's database;
--   - its name says it was removed, and managed_note says what to do instead.
UPDATE indexers
   SET enabled      = 0,
       disabled_by  = 'user',
       api_key      = '',
       username     = '',
       password     = '',
       caps_json    = '',
       caps_at      = NULL,
       name         = CASE WHEN name LIKE '% (removed)' THEN name ELSE name || ' (removed)' END,
       managed_note = 'The built-in MyAnonaMouse integration was removed, and this indexer''s saved session was deleted from Arrmada. To keep using MyAnonaMouse, add it in Prowlarr and let Prowlarr sync it to Arrmada, then delete this entry.'
 WHERE kind = 'myanonamouse';
