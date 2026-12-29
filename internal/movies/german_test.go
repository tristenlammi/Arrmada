package movies

import "testing"

func TestTitleKeysGermanSpelling(t *testing.T) {
	m := Movie{ID: 1, Title: "Das Mädchen", Year: 2020}
	if !TitleMatches(TitleKeys(m, nil), m, "Das Maedchen", 2020) || !TitleMatches(TitleKeys(m, nil), m, "Das Madchen", 2020) {
		t.Errorf("keys = %v, want both spellings", TitleKeys(m, nil))
	}
	other := Movie{ID: 2, Title: "Das Maedchen", Year: 2021}
	if TitleMatches(TitleKeys(m, NewPrimaryKeys([]Movie{m, other})), m, "Das Maedchen", 2020) {
		t.Error("took another film's own title")
	}
}
