package store

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
)

// 0357 adds the debrid tables and the per-file source and cache columns. Every row from
// before it must read as "a local file, never checked": with the switch off nothing
// reads or writes these columns, so the defaults are the whole story.
func TestDebridMigration(t *testing.T) {
	ctx := context.Background()
	db := testDB(t, 1)
	all := embeddedMigrations()
	names, err := listMigrations(all)
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	for _, n := range names {
		if n >= "0357" {
			break
		}
		body, err := fs.ReadFile(all, n)
		if err != nil {
			t.Fatal(err)
		}
		before[n] = &fstest.MapFile{Data: body}
	}
	if err := runMigrations(ctx, db, before); err != nil {
		t.Fatalf("migrate to 0356: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path) VALUES (1, 949, 'Heat', 1, '/m/Heat.mkv')`,
		`INSERT INTO movie_versions (id, movie_id, label, has_file, file_path) VALUES (3, 1, '4K', 1, '/m/Heat 4K.mkv')`,
		`INSERT INTO series (id, tmdb_id, title) VALUES (1, 1396, 'Breaking Bad')`,
		`INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path) VALUES (1, 1, 1, 1, '/tv/S01E01.mkv')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := runMigrations(ctx, db, all); err != nil {
		t.Fatalf("migrate the rest: %v", err)
	}
	for _, tbl := range []string{"movies", "movie_versions", "episodes"} {
		q := `SELECT COUNT(*) FROM ` + tbl + ` WHERE source = 'local' AND debrid_file_id = 0 AND cache_state = '' AND cache_checked_at = 0`
		if n := count(t, db, q); n != 1 {
			t.Errorf("%s: %d rows read as local and unchecked, want 1", tbl, n)
		}
	}
	// New rows get the same defaults.
	if _, err := db.Exec(`INSERT INTO movies (id, tmdb_id, title) VALUES (2, 1, 'New')`); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM movies WHERE id = 2 AND source = 'local' AND cache_state = ''`); n != 1 {
		t.Errorf("a new movie row isn't local and unchecked")
	}
	// The item and file tables exist, and a file goes with its item.
	if _, err := db.Exec(`INSERT INTO debrid_items (id, remote_id, info_hash, name) VALUES (1, '159523006', 'abc', 'Big Buck Bunny')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO debrid_files (item_id, remote_file_id, path, size) VALUES (1, '0', 'Big Buck Bunny/Big Buck Bunny.mp4', 276000000)`); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM debrid_items WHERE provider = 'torbox' AND status = 'ok' AND pinned = 0`); n != 1 {
		t.Errorf("debrid_items defaults: got %d matching rows, want 1", n)
	}
	if _, err := db.Exec(`DELETE FROM debrid_items WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM debrid_files`); n != 0 {
		t.Errorf("debrid_files kept %d rows after their item went", n)
	}
}
