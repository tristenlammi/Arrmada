package automation

import "testing"

func TestReleaseEdition(t *testing.T) {
	cases := map[string]string{
		"Heat.1995.1080p.BluRay.x264-GRP":                      "",
		"Heat.1995.Theatrical.1080p.BluRay.x264-GRP":           "",
		"Heat.1995.EXTENDED.1080p.BluRay.x264-GRP":             "Extended",
		"Blade.Runner.1982.The.Final.Cut.2160p.UHD.BluRay-GRP": "Final Cut",
		"Apocalypse.Now.1979.Redux.1080p.BluRay-GRP":           "Redux",
		"Aliens.1986.Special.Edition.1080p.BluRay-GRP":         "Special Edition",
		"Batman.v.Superman.2016.Ultimate.Edition.1080p-GRP":    "Ultimate",
		"Watchmen.2009.Ultimate.Cut.1080p.BluRay-GRP":          "Ultimate",
		"Titanic.1997.Open.Matte.1080p.WEB-DL-GRP":             "Open Matte",
		"Seven.Samurai.1954.Criterion.1080p.BluRay-GRP":        "Criterion",
		"Dawn.of.the.Dead.2004.UNCUT.1080p.BluRay-GRP":         "Uncut",
		"Kingdom.of.Heaven.2005.Directors.Cut.1080p-GRP":       "Director's Cut",
		"Dune.2021.IMAX.2160p.WEB-DL-GRP":                      "IMAX",
		"Climax.2018.1080p.BluRay.x264-GRP":                    "",
		"Redux.2019.1080p.WEB-DL-GRP":                          "",
		"Heat (1995) {edition-Extended Cut}.mkv":               "Extended",
		"Heat (1995) {edition-Theatrical}.mkv":                 "",
		"Heat (1995) {edition-Workprint}.mkv":                  "workprint",
		"Alien.1979.Remastered.Directors.Cut.1080p-GRP":        "Director's Cut + Remastered",
	}
	for name, want := range cases {
		if got := releaseEdition(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	// A record and a file name together.
	if got := releaseEdition("Heat.1995.1080p.BluRay.x264-GRP", "/m/Heat (1995) {edition-Extended}.mkv"); got != "Extended" {
		t.Errorf("record + name: %q", got)
	}
}
