-- 0365_restore_native_mam: the built-in MyAnonaMouse integration is back, so a row the old
-- 0364 retired (only on a database updated from main between 12 and 21 December 2026) is an
-- ordinary indexer again. Its "(removed)" suffix and the note saying to delete it go. It
-- stays switched off, and its saved session stays deleted (nothing can bring it back): the
-- admin enters a session again and switches it on. Any other row is left as it is.
UPDATE indexers
   SET name         = CASE WHEN name LIKE '% (removed)' THEN substr(name, 1, length(name) - length(' (removed)')) ELSE name END,
       managed_note = ''
 WHERE kind = 'myanonamouse'
   AND managed_note LIKE 'The built-in MyAnonaMouse integration was removed%';
