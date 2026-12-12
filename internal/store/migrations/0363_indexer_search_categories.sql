-- 0363_indexer_search_categories: which of a Torznab/Newznab indexer's categories each kind
-- of search asks for (issue #139; internal/indexer/categories.go).
--
-- search_categories is JSON, one entry per kind of search (movie, series, music, book):
--   no entry   Automatic: the kind's standard category, its subcategories and the
--              indexer's own categories that hold it, read from its caps
--   []         every category (no cat sent)
--   [ids]      exactly those
-- '' is every kind on Automatic.
--
-- The older categories column was one list for every kind. A Torznab/Newznab row that has
-- one gets the same list for each kind here, so every search asks exactly what it asked
-- before and the editor shows it per kind, and the old column is cleared. Rows of the
-- native trackers (TorrentLeech, MyAnonaMouse, 1337x) keep categories as it is: there it
-- holds the site's own category numbers, not Newznab ones.
ALTER TABLE indexers ADD COLUMN search_categories TEXT NOT NULL DEFAULT '';

UPDATE indexers
   SET search_categories = '{"movie":[' || trim(categories) || '],"series":[' || trim(categories)
                        || '],"music":[' || trim(categories) || '],"book":[' || trim(categories) || ']}',
       categories = ''
 WHERE kind IN ('torznab', 'newznab')
   AND trim(categories) <> ''
   AND trim(categories) NOT GLOB '*[^0-9, ]*'
   AND json_valid('[' || trim(categories) || ']');
