-- 0366_series_folder_picks: the show a person picked for a TV folder the library scan
-- couldn't identify (Settings -> Library, "needs review"). The scan reads folders by name,
-- so without this it asked about the same folder again after every scan (issue #158).
CREATE TABLE series_folder_picks (
    root       TEXT    NOT NULL,
    folder     TEXT    NOT NULL,
    tmdb_id    INTEGER NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (root, folder)
);
