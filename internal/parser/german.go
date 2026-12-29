package parser

import "strings"

var germanVowels = strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "Ä", "Ae", "Ö", "Oe", "Ü", "Ue",
	// The same letters written as a vowel and a combining diaeresis.
	"a\u0308", "ae", "o\u0308", "oe", "u\u0308", "ue", "A\u0308", "Ae", "O\u0308", "Oe", "U\u0308", "Ue")

// GermanSpelling is a title with ä, ö and ü written out as German does without umlauts —
// "Das Mädchen" is "Das Maedchen" — or "" when it has none.
//
// Releases are named in ASCII, and German groups write "Maedchen" where TitleKey's fold
// gives "Madchen" (#157). It is only ever applied to a LIBRARY title, as a second spelling
// next to the first. Folding "ae" back in a release's name would be a guess: "Michael" and
// "Blue" aren't "Michal" and "Blu".
func GermanSpelling(title string) string {
	if out := germanVowels.Replace(title); out != title {
		return out
	}
	return ""
}

// TitleIs reports whether a release whose title key (TitleKey) is key names a library
// title, as it is or in its German spelling.
func TitleIs(library, key string) bool {
	if key == "" {
		return false
	}
	if TitleKey(library) == key {
		return true
	}
	g := GermanSpelling(library)
	return g != "" && TitleKey(g) == key
}
