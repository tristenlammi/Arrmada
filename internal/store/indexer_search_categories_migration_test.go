package store

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
)

// 0363 moves a Torznab/Newznab indexer's one list of categories into the same choice for
// each kind of search, so every search asks what it asked before; the native trackers'
// own category numbers, rows without a list and a list it can't read stay as they were.
func TestIndexerSearchCategoriesMigration(t *testing.T) {
	ctx := context.Background()
	db := testDB(t, 1)
	all := embeddedMigrations()
	names, err := listMigrations(all)
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	for _, n := range names {
		if n >= "0363" {
			break
		}
		body, err := fs.ReadFile(all, n)
		if err != nil {
			t.Fatal(err)
		}
		before[n] = &fstest.MapFile{Data: body}
	}
	if err := runMigrations(ctx, db, before); err != nil {
		t.Fatalf("migrate to 0362: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO indexers (id, name, kind, url, categories) VALUES (1, 'Torznab list', 'torznab', 'http://a', '2000,5000')`,
		`INSERT INTO indexers (id, name, kind, url, categories) VALUES (2, 'Usenet custom', 'newznab', 'http://b', ' 100001 ')`,
		`INSERT INTO indexers (id, name, kind, url, categories) VALUES (3, 'TL', 'torrentleech', '', '14,12')`,
		`INSERT INTO indexers (id, name, kind, url, categories) VALUES (4, 'None', 'torznab', 'http://c', '')`,
		`INSERT INTO indexers (id, name, kind, url, categories) VALUES (5, 'Garbled', 'torznab', 'http://d', '2000,x')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := runMigrations(ctx, db, all); err != nil {
		t.Fatalf("migrate the rest: %v", err)
	}
	want := map[int][2]string{
		1: {"", `{"movie":[2000,5000],"series":[2000,5000],"music":[2000,5000],"book":[2000,5000]}`},
		2: {"", `{"movie":[100001],"series":[100001],"music":[100001],"book":[100001]}`},
		3: {"14,12", ""},
		4: {"", ""},
		5: {"2000,x", ""},
	}
	for id, w := range want {
		var cats, search string
		if err := db.QueryRow(`SELECT categories, search_categories FROM indexers WHERE id = ?`, id).Scan(&cats, &search); err != nil {
			t.Fatal(err)
		}
		if cats != w[0] || search != w[1] {
			t.Errorf("indexer %d: categories %q, search_categories %q; want %q, %q", id, cats, search, w[0], w[1])
		}
	}
}
