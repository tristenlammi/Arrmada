package store

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// 0364 retired the old built-in MyAnonaMouse rows: switched off, every stored secret
// wiped, renamed and noted, while every other indexer is left exactly as it was. 0365
// (the integration came back) takes the name and the note off again; the row stays off
// and its secrets stay gone.
func TestRetireNativeMAMMigration(t *testing.T) {
	ctx := context.Background()
	db := testDB(t, 1)
	all := embeddedMigrations()
	names, err := listMigrations(all)
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	for _, n := range names {
		if n >= "0364" {
			break
		}
		body, err := fs.ReadFile(all, n)
		if err != nil {
			t.Fatal(err)
		}
		before[n] = &fstest.MapFile{Data: body}
	}
	if err := runMigrations(ctx, db, before); err != nil {
		t.Fatalf("migrate to 0363: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO indexers (id, name, kind, url, api_key, username, password, categories, enabled, caps_json) VALUES (1, 'MAM', 'myanonamouse', '', 'session-secret', 'u', 'p', '13,14', 1, '{"x":1}')`,
		`INSERT INTO indexers (id, name, kind, url, api_key, enabled) VALUES (2, 'Old MAM', 'myanonamouse', '', 'other-secret', 0)`,
		`INSERT INTO indexers (id, name, kind, url, api_key, enabled) VALUES (3, 'Prowlarr · MyAnonamouse', 'torznab', 'http://prowlarr:9696/2/api', 'prowlarr-key', 1)`,
		`INSERT INTO indexers (id, name, kind, url, username, password, enabled) VALUES (4, 'TL', 'torrentleech', '', 'tl-user', 'tl-pass', 1)`,
		`INSERT INTO indexers (id, name, kind, url, api_key, enabled) VALUES (5, 'Usenet', 'newznab', 'http://nzb', 'nzb-key', 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	type row struct {
		name, kind, key, user, pass, cats, caps, by, note string
		enabled                                           int
	}
	read := func(id int) row {
		t.Helper()
		var r row
		if err := db.QueryRow(`SELECT name, kind, api_key, username, password, categories, caps_json, disabled_by, managed_note, enabled FROM indexers WHERE id = ?`, id).
			Scan(&r.name, &r.kind, &r.key, &r.user, &r.pass, &r.cats, &r.caps, &r.by, &r.note, &r.enabled); err != nil {
			t.Fatal(err)
		}
		return r
	}
	untouched := map[int]row{}
	for _, id := range []int{3, 4, 5} {
		untouched[id] = read(id)
	}

	retire, err := fs.ReadFile(all, names[len(before)])
	if err != nil || !strings.HasPrefix(names[len(before)], "0364") {
		t.Fatalf("0364 isn't next: %q %v", names[len(before)], err)
	}
	before[names[len(before)]] = &fstest.MapFile{Data: retire}
	if err := runMigrations(ctx, db, before); err != nil {
		t.Fatalf("migrate to 0364: %v", err)
	}

	for id, wantName := range map[int]string{1: "MAM (removed)", 2: "Old MAM (removed)"} {
		got := read(id)
		if got.enabled != 0 {
			t.Errorf("indexer %d is still enabled", id)
		}
		if got.key != "" || got.user != "" || got.pass != "" {
			t.Errorf("indexer %d kept a secret: key %q user %q password %q", id, got.key, got.user, got.pass)
		}
		if got.caps != "" {
			t.Errorf("indexer %d kept its caps: %q", id, got.caps)
		}
		if got.name != wantName {
			t.Errorf("indexer %d name = %q, want %q", id, got.name, wantName)
		}
		if !strings.Contains(got.note, "Prowlarr") || !strings.Contains(got.note, "saved session was deleted") {
			t.Errorf("indexer %d note = %q", id, got.note)
		}
	}
	for id, want := range untouched {
		if got := read(id); got != want {
			t.Errorf("indexer %d changed: %+v, want %+v", id, got, want)
		}
	}
	if err := runMigrations(ctx, db, all); err != nil {
		t.Fatalf("migrate the rest: %v", err)
	}
	for id, wantName := range map[int]string{1: "MAM", 2: "Old MAM"} {
		if got := read(id); got.name != wantName || got.note != "" || got.enabled != 0 || got.key != "" {
			t.Errorf("indexer %d after 0365 = %+v, want %q, no note, off, no session", id, got, wantName)
		}
	}
	for id, want := range untouched {
		if got := read(id); got != want {
			t.Errorf("indexer %d changed in 0365: %+v, want %+v", id, got, want)
		}
	}
	var secrets int
	if err := db.QueryRow(`SELECT COUNT(*) FROM indexers WHERE kind = 'myanonamouse' AND (api_key <> '' OR password <> '' OR username <> '' OR enabled <> 0)`).Scan(&secrets); err != nil {
		t.Fatal(err)
	}
	if secrets != 0 {
		t.Errorf("%d old MyAnonaMouse rows still hold a secret or are enabled", secrets)
	}
}
