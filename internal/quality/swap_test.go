package quality

import (
	"strconv"
	"strings"
	"testing"
)

// Swapping a file for another release TorBox has cached (swap.go): only a release the
// profile takes, at no lower resolution, adding nothing avoided, and ranked no lower than
// the file. In both rankings.
func TestSwapAcceptable(t *testing.T) {
	file := func(rel string) CurrentFile {
		return CurrentFile{Release: rel, SizeGB: 10, RuntimeMin: 120, OrigLanguage: "en"}
	}
	cases := []struct {
		name string
		cur  CurrentFile
		cand string
		gb   float64
		want bool
		why  string
	}{
		{"same quality, another group", file("Film.2021.1080p.WEB-DL.x264-OLD"), "Film.2021.1080p.WEB-DL.x264-NEW", 8, true, ""},
		{"better", file("Film.2021.1080p.WEB-DL.x264-OLD"), "Film.2021.2160p.WEB-DL.x265-NEW", 20, true, ""},
		{"lower resolution", file("Film.2021.1080p.WEB-DL.x264-OLD"), "Film.2021.720p.WEB-DL.x264-NEW", 4, false, "resolution"},
		{"a step down in source", file("Film.2021.1080p.BluRay.x264-OLD"), "Film.2021.1080p.HDTV.x264-NEW", 8, false, "ranks below"},
		{"not taken by the profile", file("Film.2021.1080p.WEB-DL.x264-OLD"), "Film.2021.480p.DVDRip.x264-NEW", 1, false, "profile"},
		{"the local file unknown", CurrentFile{}, "Film.2021.1080p.WEB-DL.x264-NEW", 8, false, "isn't known"},
		{"the local resolution unknown", file("Film.mkv"), "Film.2021.1080p.WEB-DL.x264-NEW", 8, false, "resolution isn't known"},
	}
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		ref := upgradeProfile(t, s, StoredProfile{Name: "swap " + mode, AllowedResolutions: []string{"720p", "1080p", "2160p"}, UpgradeTrigger: TriggerAny})
		for _, c := range cases {
			ok, why := s.SwapAcceptable(ctx, ref, c.cand, c.gb, 0, c.cur)
			if ok != c.want || (!ok && !strings.Contains(why, c.why)) {
				t.Errorf("%s: %v %q", c.name, ok, why)
			}
		}
		// Upgrades off makes no difference: a swap isn't an upgrade.
		saved, err := s.Create(ctx, StoredProfile{Name: "swap off " + mode, MediaType: MediaMovie, AllowedResolutions: []string{"720p", "1080p", "2160p"}})
		if err != nil {
			t.Fatal(err)
		}
		off := "custom:" + strconv.FormatInt(saved.ID, 10)
		if ok, why := s.SwapAcceptable(ctx, off, "Film.2021.1080p.WEB-DL.x264-NEW", 8, 0, file("Film.2021.1080p.WEB-DL.x264-OLD")); !ok {
			t.Errorf("upgrades off: %s", why)
		}
	})
}

// The language rules: a file whose audio the profile avoids is never swapped for one in a
// lower resolution (the upgrade's language escape isn't taken), and a release whose name
// says it carries only avoided languages never replaces one that doesn't.
func TestSwapAcceptableLanguages(t *testing.T) {
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		ref := escapeProfile(t, s, itaWantEngAvoid, TriggerAny)
		if ok, _ := s.SwapAcceptable(ctx, ref, escITA1080, 8, 0, escapeFile("2160p", "eng")); ok {
			t.Error("the language escape's lower resolution was taken")
		}
		if ok, why := s.SwapAcceptable(ctx, ref, escITA2160, 20, 0, escapeFile("2160p", "eng")); !ok {
			t.Errorf("ITA 2160p over ENG 2160p: %s", why)
		}
		if ok, _ := s.SwapAcceptable(ctx, ref, escENG2160, 20, 0, escapeFile("1080p", "ita")); ok {
			t.Error("an English-only release replaced an Italian file")
		}
	})
}

func TestSwapAudioFits(t *testing.T) {
	s, ctx := testService(t)
	ref := upgradeProfile(t, s, StoredProfile{Name: "audio", AllowedResolutions: []string{"1080p"},
		Ideal: &IdealFile{Language: map[string]string{"en": PrefMust, "ru": PrefAvoid}}})
	cases := []struct {
		local, copy []string
		ok          bool
	}{
		{[]string{"eng"}, []string{"eng"}, true},
		{[]string{"eng"}, []string{"eng", "fre"}, true},
		{[]string{"eng"}, []string{"fre"}, false},        // the Must is lost
		{[]string{"eng"}, []string{""}, false},           // untagged: can't tell it's still there
		{[]string{"eng"}, []string{"eng", "rus"}, false}, // an avoided language added
		{[]string{"eng", "rus"}, []string{"eng", "rus"}, true},
		{[]string{"fre"}, []string{"fre"}, true}, // no Must to lose
		{[]string{"eng", "jpn"}, []string{"jpn", "eng"}, true},
		{[]string{"jpn"}, []string{"jpn", "eng"}, true},
		{[]string{"", "jpn"}, []string{"jpn"}, false},    // fewer tracks, and the local file has an untagged one
		{[]string{"", "jpn"}, []string{"jpn", ""}, true}, // an untagged track counts neither way
		{[]string{"", "jpn"}, []string{"jpn", "eng"}, true},
		{[]string{"jpn"}, []string{"jpn", ""}, true},
	}
	for i, c := range cases {
		if why := s.SwapAudioFits(ctx, ref, "en", c.local, c.copy); (why == "") != c.ok {
			t.Errorf("case %d: %q", i, why)
		}
	}
	plain := upgradeProfile(t, s, StoredProfile{Name: "no rules", AllowedResolutions: []string{"1080p"}})
	if why := s.SwapAudioFits(ctx, plain, "en", []string{"eng"}, []string{"eng", "rus"}); why != "" {
		t.Errorf("a profile with no language rules: %q", why)
	}
	// Any language the local file has must still be there, rules or not: English and
	// Japanese becoming Japanese only is refused.
	for _, ref := range []string{plain, ref} {
		if why := s.SwapAudioFits(ctx, ref, "ja", []string{"eng", "jpn"}, []string{"jpn"}); why == "" {
			t.Error("a dropped English track passed")
		}
	}
}

// With the length known (Delete (Locally) passes what ffprobe read), the release is judged
// as a grab would be: under the profile's bitrate floor, or over its ceiling, it's refused.
func TestSwapAcceptableBitrateWindow(t *testing.T) {
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		ref := upgradeProfile(t, s, StoredProfile{Name: "window " + mode, AllowedResolutions: []string{"1080p"},
			Ideal: &IdealFile{Bitrate: map[string]BitrateWindow{"1080p": {Min: 5, Max: 30}}}})
		cur := CurrentFile{Release: "Film.2021.1080p.BluRay.x264-OLD", SizeGB: 10, RuntimeMin: 120, OrigLanguage: "en"}
		// 2 GB for two hours is about 2.4 Mb/s: under the 5 Mb/s floor.
		if ok, _ := s.SwapAcceptable(ctx, ref, "Film.2021.1080p.BluRay.x264-NEW", 2, 120, cur); ok {
			t.Error("a starved encode under the floor passed")
		}
		// Not known yet (no length): judged by name, as the search records it.
		if ok, why := s.SwapAcceptable(ctx, ref, "Film.2021.1080p.BluRay.x264-NEW", 2, 0, cur); !ok {
			t.Errorf("by name: %s", why)
		}
		if ok, why := s.SwapAcceptable(ctx, ref, "Film.2021.1080p.BluRay.x264-NEW", 10, 120, cur); !ok {
			t.Errorf("inside the window: %s", why)
		}
	})
}
