package automation

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/tristenlammi/arrmada/internal/parser"
)

// The cut a release or a file names, for TorBox's swap onto another release
// (debrid_equiv.go): a swap never crosses cuts. Wider than the parser's editions (which
// route a film to its track and must stay as they are): it also knows Uncut, Special
// Edition, Ultimate Edition or Cut, Redux, Open Matte, Criterion and Plex's
// {edition-…} tag, and it matches whole words after the title, so "Climax" is no IMAX and
// a film called "Redux" isn't a Redux cut. A theatrical cut counts as none.

var cutPhrases = []struct {
	label string
	words [][]string
}{
	{"Director's Cut", [][]string{{"directors", "cut"}, {"director", "s", "cut"}, {"director", "cut"}}},
	{"Extended", [][]string{{"extended"}}},
	{"Unrated", [][]string{{"unrated"}}},
	{"Uncut", [][]string{{"uncut"}}},
	{"IMAX", [][]string{{"imax"}}},
	{"Remastered", [][]string{{"remastered"}, {"remaster"}}},
	{"Special Edition", [][]string{{"special", "edition"}}},
	{"Ultimate", [][]string{{"ultimate", "edition"}, {"ultimate", "cut"}}},
	{"Redux", [][]string{{"redux"}}},
	{"Open Matte", [][]string{{"open", "matte"}}},
	{"Criterion", [][]string{{"criterion"}}},
	{"Final Cut", [][]string{{"final", "cut"}}},
}

var (
	reEditionTag = regexp.MustCompile(`(?i)\{edition-([^}]*)\}`)
	reNonWord    = regexp.MustCompile(`[^a-z0-9]+`)
)

func cutWords(s string) []string {
	return strings.Fields(reNonWord.ReplaceAllString(strings.ToLower(s), " "))
}

// cutsIn adds to set the cuts words names (whole words).
func cutsIn(words []string, set map[string]bool) {
	for _, c := range cutPhrases {
		for _, phrase := range c.words {
			for i := 0; i+len(phrase) <= len(words); i++ {
				match := true
				for j, w := range phrase {
					if words[i+j] != w {
						match = false
						break
					}
				}
				if match {
					set[c.label] = true
				}
			}
		}
	}
}

// releaseEdition is the cuts the names say together ("" for none or a theatrical cut),
// written the same way whatever the spelling, so two can be compared.
func releaseEdition(names ...string) string {
	set := map[string]bool{}
	for _, n := range names {
		if n == "" {
			continue
		}
		base := filepath.Base(filepath.FromSlash(n))
		for _, m := range reEditionTag.FindAllStringSubmatch(base, -1) {
			words := cutWords(m[1])
			before := len(set)
			cutsIn(words, set)
			if len(set) == before && len(words) > 0 && strings.Join(words, " ") != "theatrical" {
				set[strings.Join(words, " ")] = true // an edition Plex was told about by name
			}
		}
		base = reEditionTag.ReplaceAllString(base, " ")
		words := cutWords(base)
		// Only after the title: a film called "Climax" or "Redux" names no cut.
		if title := cutWords(parser.Parse(base).Title); len(title) > 0 && len(words) >= len(title) {
			same := true
			for i, w := range title {
				if words[i] != w {
					same = false
					break
				}
			}
			if same {
				words = words[len(title):]
			}
		}
		cutsIn(words, set)
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, " + ")
}
