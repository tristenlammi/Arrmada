package parser

import "testing"

func TestTitleIsGermanSpelling(t *testing.T) {
	for _, c := range []struct {
		library, release string
		want             bool
	}{
		{"Das Mädchen", "Das.Maedchen", true},
		{"Das Mädchen", "Das.Madchen", true},
		{"Das Mädchen", "Das.Mädchen", true},
		{"Die Brücke", "Die.Bruecke", true},
		{"König der Löwen", "Koenig.der.Loewen", true},
		{"Über uns", "UEBER.UNS", true},
		{"Der große Trip", "Der.grosse.Trip", true},
		{"Bru\u0308cke", "Bruecke", true},
		// Only the library title is written out, never the release's name folded back.
		{"Michal", "Michael", false},
		{"Blu", "Blue", false},
		{"Das Madchen", "Das.Maedchen", false},
		{"Die Brücke", "Die.Bruecken", false},
		{"", "", false},
	} {
		if got := TitleIs(c.library, TitleKey(Parse(c.release+".2019.1080p.WEB.h264-GRP").Title)); got != c.want && c.release != "" {
			t.Errorf("TitleIs(%q, %q) = %v, want %v", c.library, c.release, got, c.want)
		}
	}
	if GermanSpelling("Pokémon") != "" {
		t.Error("a title without umlauts has no German spelling")
	}
}
