package series

import (
	"testing"

	"github.com/tristenlammi/arrmada/internal/parser"
)

// #157: German releases write ä, ö and ü as ae, oe and ue.
func TestGermanSpellingFits(t *testing.T) {
	show := Series{ID: 1, Title: "Das Mädchen", Year: 2020, Extra: &SeriesExtra{OriginCountry: []string{"DE"}}}
	fit := func(name string, s Series) ReleaseFit { return FitRelease(parser.Parse(name), s) }
	for name, want := range map[string]bool{
		"Das.Maedchen.S01E02.German.1080p.WEB.h264-GRP":      true,
		"Das.Madchen.S01E02.German.1080p.WEB.h264-GRP":       true,
		"Das.Maedchen.2020.S01E02.German.1080p.WEB.h264-GRP": true,
		"Das.Maedchen.1999.S01E02.German.1080p.WEB.h264-GRP": false, // another year's show
		"Das.Maedchen.Extra.S01E02.German.1080p.WEB-GRP":     false,
	} {
		if got := fit(name, show).OK; got != want {
			t.Errorf("%s fits = %v, want %v", name, got, want)
		}
	}
	if fit("Michael.S01E01.1080p.WEB-GRP", Series{ID: 2, Title: "Michal"}).OK {
		t.Error("a release's ae was folded back")
	}
	if !fit("Boese.Maedchen.Staffel.S01E01.1080p.WEB-GRP", Series{ID: 3, Title: "X", Aliases: []Alias{{Title: "Böse Mädchen", Source: AliasUser}}}).OK {
		t.Error("the owner's alias doesn't fit in its German spelling")
	}
	// A show really called so is told apart, never guessed between.
	other := Series{ID: 4, Title: "Das Maedchen", Year: 2020}
	if _, ok, cands := matchRelease([]Series{show, other}, parser.Parse("Das.Maedchen.S01E02.1080p.WEB-GRP"), nil); ok || len(cands) != 2 {
		t.Errorf("two shows by one spelling: ok=%v candidates=%d, want a person to choose", ok, len(cands))
	}
	if n := len(SameNamed(show, []Series{show, other})); n != 1 {
		t.Errorf("SameNamed = %d shows, want 1", n)
	}
}
