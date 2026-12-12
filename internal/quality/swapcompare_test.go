package quality

import (
	"strings"
	"testing"
)

// TorBox's manual picker compares a release with the local file without refusing anything:
// better, the same, lower (with SwapAcceptable's reason), or unknown, in both rankings.
func TestSwapCompare(t *testing.T) {
	file := func(rel string) CurrentFile {
		return CurrentFile{Release: rel, SizeGB: 10, RuntimeMin: 120, OrigLanguage: "en"}
	}
	cases := []struct {
		name string
		cur  CurrentFile
		cand string
		gb   float64
		want string
		why  string
	}{
		{"better resolution", file("Film.2021.1080p.WEB-DL.x264-OLD"), "Film.2021.2160p.WEB-DL.x265-NEW", 20, SwapBetter, ""},
		{"same quality, another group", file("Film.2021.1080p.WEB-DL.x264-OLD"), "Film.2021.1080p.WEB-DL.x264-NEW", 10, SwapSame, ""},
		{"lower resolution", file("Film.2021.1080p.WEB-DL.x264-OLD"), "Film.2021.720p.WEB-DL.x264-NEW", 4, SwapLower, "resolution"},
		{"a step down in source", file("Film.2021.1080p.BluRay.x264-OLD"), "Film.2021.1080p.HDTV.x264-NEW", 8, SwapLower, "ranks below"},
		{"the local file unknown", CurrentFile{}, "Film.2021.1080p.WEB-DL.x264-NEW", 8, SwapUnknown, "isn't known"},
		{"the local resolution unknown", file("Film.mkv"), "Film.2021.1080p.WEB-DL.x264-NEW", 8, SwapUnknown, "resolution"},
	}
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		ref := upgradeProfile(t, s, StoredProfile{Name: "compare " + mode, AllowedResolutions: []string{"720p", "1080p", "2160p"}, UpgradeTrigger: TriggerAny})
		for _, c := range cases {
			got, why := s.SwapCompare(ctx, ref, c.cand, c.gb, 0, c.cur)
			if got != c.want || !strings.Contains(why, c.why) {
				t.Errorf("%s: %q %q", c.name, got, why)
			}
		}
	})
}
