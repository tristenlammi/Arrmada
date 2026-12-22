package store

import (
	"context"
	"database/sql"
	"io/fs"
	"testing"
	"testing/fstest"
)

type mamRow struct {
	name, kind, key, user, pass, cats, caps, by, note string
	enabled                                           int
}

func readMAMRow(t *testing.T, db *sql.DB, id int) mamRow {
	t.Helper()
	var r mamRow
	if err := db.QueryRow(`SELECT name, kind, api_key, username, password, categories, caps_json, disabled_by, managed_note, enabled FROM indexers WHERE id = ?`, id).
		Scan(&r.name, &r.kind, &r.key, &r.user, &r.pass, &r.cats, &r.caps, &r.by, &r.note, &r.enabled); err != nil {
		t.Fatal(err)
	}
	return r
}

// migrateBelow applies the shipped migrations numbered below limit.
func migrateBelow(t *testing.T, db *sql.DB, limit string) {
	t.Helper()
	all := embeddedMigrations()
	names, err := listMigrations(all)
	if err != nil {
		t.Fatal(err)
	}
	some := fstest.MapFS{}
	for _, n := range names {
		if n >= limit {
			break
		}
		body, err := fs.ReadFile(all, n)
		if err != nil {
			t.Fatal(err)
		}
		some[n] = &fstest.MapFile{Data: body}
	}
	if err := runMigrations(context.Background(), db, some); err != nil {
		t.Fatalf("migrate below %s: %v", limit, err)
	}
}

func execAll(t *testing.T, db *sql.DB, qs ...string) {
	t.Helper()
	for _, q := range qs {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// Someone updating from v0.6.0 (which has the built-in MyAnonaMouse integration) keeps
// their indexer exactly as it was: switched on, session and all. v0.6.0 ends at 0355.
func TestUpdateFromReleaseKeepsNativeMAM(t *testing.T) {
	db := testDB(t, 1)
	migrateBelow(t, db, "0356")
	execAll(t, db,
		`INSERT INTO indexers (id, name, kind, url, api_key, username, password, categories, enabled) VALUES (1, 'MAM', 'myanonamouse', '', 'session-secret', 'u', 'p', '13,14', 1)`,
		`INSERT INTO indexers (id, name, kind, url, api_key, enabled) VALUES (2, 'Off MAM', 'myanonamouse', '', 'other-secret', 0)`,
		// A name someone chose themselves, with no note from 0364, isn't touched either.
		`INSERT INTO indexers (id, name, kind, url, api_key, enabled) VALUES (3, 'Mine (removed)', 'myanonamouse', '', 'third-secret', 1)`,
		`INSERT INTO indexers (id, name, kind, url, api_key, enabled) VALUES (4, 'Usenet', 'newznab', 'http://nzb', 'nzb-key', 1)`,
	)
	before := map[int]mamRow{}
	for id := 1; id <= 4; id++ {
		before[id] = readMAMRow(t, db, id)
	}
	if err := runMigrations(context.Background(), db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	for id, want := range before {
		if got := readMAMRow(t, db, id); got != want {
			t.Errorf("indexer %d changed in the update: %+v, want %+v", id, got, want)
		}
	}
}

// A database updated from main while the integration was gone ran the old 0364, which
// switched the row off, wiped its session and labelled it. 0365 takes the label and the
// note off; the row stays off and its session stays gone.
func TestRestoreRetiredNativeMAM(t *testing.T) {
	db := testDB(t, 1)
	migrateBelow(t, db, "0365")
	execAll(t, db,
		`INSERT INTO indexers (id, name, kind, url, api_key, categories, enabled, disabled_by, managed_note) VALUES (1, 'MAM (removed)', 'myanonamouse', '', '', '13,14', 0, 'user', 'The built-in MyAnonaMouse integration was removed, and this indexer''s saved session was deleted from Arrmada. To keep using MyAnonaMouse, add it in Prowlarr and let Prowlarr sync it to Arrmada, then delete this entry.')`,
		`INSERT INTO indexers (id, name, kind, url, api_key, enabled) VALUES (2, 'Prowlarr · MyAnonamouse', 'torznab', 'http://prowlarr:9696/2/api', 'prowlarr-key', 1)`,
	)
	want := readMAMRow(t, db, 1)
	want.name, want.note = "MAM", ""
	other := readMAMRow(t, db, 2)
	if err := runMigrations(context.Background(), db, embeddedMigrations()); err != nil {
		t.Fatal(err)
	}
	if got := readMAMRow(t, db, 1); got != want {
		t.Errorf("retired indexer after 0365 = %+v, want %+v", got, want)
	}
	if got := readMAMRow(t, db, 2); got != other {
		t.Errorf("the Prowlarr indexer changed: %+v, want %+v", got, other)
	}
}
