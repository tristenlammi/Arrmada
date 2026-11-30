package store

import (
	"context"
	"io/fs"
	"strconv"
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

// A file that changes while debrid is On or Paused loses its cache state; with it Off
// nothing is written, and the check's own writes and a re-probe that keeps the size
// don't count as a change.
func TestDebridFileChangeResetsCacheState(t *testing.T) {
	db := testDB(t, 1)
	if err := runMigrations(context.Background(), db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO movies (id, tmdb_id, title, has_file, movie_file_path, media_json, cache_state, cache_checked_at) VALUES (1, 1, 'A', 1, '/m/A.mkv', '{"size_bytes":10}', 'exact', 5)`,
		`INSERT INTO movie_versions (id, movie_id, label, has_file, file_path, size_bytes, cache_state, cache_checked_at) VALUES (2, 1, '4K', 1, '/m/A 4K.mkv', 20, 'exact', 5)`,
		`INSERT INTO series (id, tmdb_id, title) VALUES (1, 2, 'S')`,
		`INSERT INTO episodes (id, series_id, season_number, episode_number, has_file, file_path, size_bytes, cache_state, cache_checked_at) VALUES (3, 1, 1, 1, 1, '/tv/e1.mkv', 30, 'exact', 5)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exact := func(tbl string, id int) bool {
		return count(t, db, `SELECT COUNT(*) FROM `+tbl+` WHERE id = `+strconv.Itoa(id)+` AND cache_state = 'exact' AND cache_checked_at = 5`) == 1
	}
	all := func(want bool, why string) {
		t.Helper()
		for _, c := range []struct {
			tbl string
			id  int
		}{{"movies", 1}, {"movie_versions", 2}, {"episodes", 3}} {
			if exact(c.tbl, c.id) != want {
				t.Errorf("%s: %s %d exact = %v, want %v", why, c.tbl, c.id, !want, want)
			}
		}
	}
	change := func() {
		exec(`UPDATE movies SET movie_file_path = movie_file_path || 'x', media_json = '{"size_bytes":11}' WHERE id = 1`)
		exec(`UPDATE movie_versions SET size_bytes = size_bytes + 1 WHERE id = 2`)
		exec(`UPDATE episodes SET file_path = file_path || 'x' WHERE id = 3`)
	}
	restore := func() {
		exec(`UPDATE movies SET cache_state = 'exact', cache_checked_at = 5 WHERE id = 1`)
		exec(`UPDATE movie_versions SET cache_state = 'exact', cache_checked_at = 5 WHERE id = 2`)
		exec(`UPDATE episodes SET cache_state = 'exact', cache_checked_at = 5 WHERE id = 3`)
	}

	// Off (no setting, then 'off'): files change, nothing is written.
	change()
	all(true, "off, no setting")
	exec(`INSERT INTO settings (key, value) VALUES ('debrid.enabled', 'off')`)
	change()
	all(true, "off")

	// On: the check's own writes and a same-size re-probe keep the state.
	exec(`UPDATE settings SET value = 'on' WHERE key = 'debrid.enabled'`)
	restore()
	all(true, "the check's own write")
	exec(`UPDATE movies SET media_json = '{"size_bytes":11,"codec":"hevc"}' WHERE id = 1`)
	exec(`UPDATE episodes SET monitored = 0 WHERE id = 3`)
	all(true, "a re-probe or an unrelated edit")
	change()
	all(false, "on, files changed")
	if n := count(t, db, `SELECT COUNT(*) FROM episodes WHERE id = 3 AND cache_state = '' AND cache_checked_at = 0`); n != 1 {
		t.Error("the reset isn't to unchecked")
	}

	// Paused counts as on; a deleted file (has_file 0) resets too.
	exec(`UPDATE settings SET value = 'paused' WHERE key = 'debrid.enabled'`)
	restore()
	exec(`UPDATE episodes SET has_file = 0, file_path = '', size_bytes = 0 WHERE id = 3`)
	if exact("episodes", 3) {
		t.Error("paused: a deleted episode file kept its state")
	}
}
