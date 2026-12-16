package convert

import (
	"context"
	"strings"
	"testing"
)

func discPrefs(origins map[string]fileOrigin) prefs {
	return prefs{allowAV1: true, dolbyVision: DVSkip, imageSubs: ImageSubsKeep, disc: &discScope{origins: origins}}
}

// Only files close to their source are picked under the disc scope, always for AV1, and
// everything else is left entirely alone.
func TestDiscScopePicksDiscCopiesOnly(t *testing.T) {
	hdr10p := film("hevc", 3840, 2160, 70000)
	hdr10p.HDR = "HDR10+"
	av1 := film("av1", 3840, 2160, 70000)
	p5 := film("hevc", 3840, 2160, 70000)
	p5.HDR, p5.DVProfile = "Dolby Vision", 5
	p := discPrefs(map[string]fileOrigin{
		"/m/renamed.mkv":   {release: "Film.2020.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP"},
		"/m/web.mkv":       {release: "Film.2020.1080p.WEB-DL.H264-GRP"},
		"/m/converted.mkv": {release: "Film.2020.2160p.BluRay.REMUX.HEVC-GRP x265", converted: true},
	})
	for _, c := range []struct {
		name, path string
		mi         *MediaInfo
		want       bool
		why        string
	}{
		{"1080p remux", "/m/Film - 1080p Remux.mkv", film("h264", 1920, 1080, 30000), true, ""},
		{"4K remux", "/m/Film - 2160p Remux.mkv", film("hevc", 3840, 2160, 60000), true, ""},
		{"remux by its release", "/m/renamed.mkv", film("h264", 1920, 1080, 30000), true, ""},
		{"VC-1 remux", "/m/Film Remux.mkv", film("vc1", 1920, 1080, 25000), true, ""},
		{"heavy BluRay", "/m/Film - 1080p BluRay.mkv", film("h264", 1920, 1080, 15000), true, ""},
		{"uncompressed", "/m/capture.mkv", film("ffv1", 1920, 1080, 90000), true, ""},
		{"unnamed, disc bitrate", "/m/Film.mkv", film("h264", 1920, 1080, 30000), true, ""},
		{"unnamed, web bitrate", "/m/Film.mkv", film("h264", 1920, 1080, 10000), false, "not a remux"},
		{"small BluRay encode", "/m/Film - 1080p BluRay.mkv", film("hevc", 1920, 1080, 4000), false, "already compressed"},
		{"a lean file called a remux", "/m/Film Remux.mkv", film("hevc", 1920, 1080, 3000), false, "already compressed"},
		{"heavy WEB-DL", "/m/Film - 2160p WEB-DL.mkv", film("hevc", 3840, 2160, 60000), false, "not a remux"},
		{"the release beats the bitrate", "/m/web.mkv", film("h264", 1920, 1080, 30000), false, "not a remux"},
		{"converted before", "/m/converted.mkv", film("hevc", 3840, 2160, 40000), false, "already converted"},
		{"HDR10+", "/m/Film Remux.mkv", hdr10p, false, "HDR10+"},
		{"AV1", "/m/Film Remux.mkv", av1, false, "already AV1"},
		{"Dolby Vision profile 5", "/m/Film Remux.mkv", p5, false, "profile 5"},
	} {
		plan, n := p.planFor(c.mi, c.path, "", nil)
		if n.Video != c.want || n.Worth != c.want || !strings.Contains(n.Why, c.why) {
			t.Errorf("%s: video %v worth %v why %q", c.name, n.Video, n.Worth, n.Why)
		}
		if c.want && (plan.VideoCodec != "av1" || plan.MatchSourceDepth) {
			t.Errorf("%s: plan %+v, want 10-bit AV1", c.name, plan)
		}
		if !c.want && (n.Any() || plan.VideoCodec != "") {
			t.Errorf("%s: should be left alone, got %+v", c.name, n)
		}
	}
}

// Outside the scope no track is touched either, whatever the language settings say; Dolby
// Vision follows its own setting and never turns into HEVC.
func TestDiscScopeLeavesTheRestAlone(t *testing.T) {
	p := discPrefs(nil)
	p.keepAudio, p.tidyTracks = []string{"en"}, true
	web := film("h264", 1920, 1080, 6000, aud("truehd", "eng", 8), aud("truehd", "fre", 8))
	plan, n := p.planFor(web, "/m/Film - 1080p WEB-DL.mkv", "", nil)
	if n.Any() || n.Worth || len(keptAudio(web, plan)) != 2 {
		t.Fatalf("a WEB-DL's tracks were up for tidying: %+v", n)
	}
	for policy, want := range map[string]bool{DVSkip: false, DVDrop: true, DVKeep: false} {
		p.dolbyVision, p.doviTool = policy, true
		plan, n := p.planFor(dvP8(60000), "/m/Film Remux.mkv", "", nil)
		if n.Video != want || plan.KeepDV || (want && plan.VideoCodec != "av1") {
			t.Errorf("Dolby Vision %q: video %v, plan %+v", policy, n.Video, plan)
		}
	}
	if (prefs{allowAV1: true}).cacheKey() == discPrefs(nil).cacheKey() {
		t.Error("the scope must change the cache key")
	}
	p = discPrefs(nil)
	p.disc.failed = true
	if _, n := p.planFor(film("h264", 1920, 1080, 30000), "/m/Film Remux.mkv", "", nil); n.Any() {
		t.Error("with the library's records unreadable nothing may be converted")
	}
}

// The scope is off until chosen, doesn't disturb the AV1 setting, and sends a disc copy to
// AV1 without the side-by-side test.
func TestDiscScopeSetting(t *testing.T) {
	ctx := context.Background()
	s := newTestService(t)
	if got := s.GetSettings(ctx); got.Scope != ScopeAll || s.prefs(ctx).disc != nil {
		t.Fatalf("on by default: %+v", got.Scope)
	}
	bad, disc, all := "everything", ScopeDiscAV1, ScopeAll
	if _, err := s.UpdateSettings(ctx, SettingsPatch{Scope: &bad}); err == nil {
		t.Error("an unknown scope was saved")
	}
	got, err := s.UpdateSettings(ctx, SettingsPatch{Scope: &disc})
	if err != nil || got.Scope != ScopeDiscAV1 || got.AllowAV1 {
		t.Fatalf("scope %q, allow_av1 %v, err %v", got.Scope, got.AllowAV1, err)
	}
	p := s.prefs(ctx)
	if p.disc == nil || p.disc.failed {
		t.Fatalf("the scope didn't load: %+v", p.disc)
	}
	mi := film("h264", 1920, 1080, 30000)
	if c := s.chooseCodec(ctx, &Job{}, "/m/Film Remux.mkv", mi, Plan{}, p, false); c != "av1" {
		t.Errorf("codec %q, want av1", c)
	}
	s.skips.record(ctx, movieKey(1), SkipHDR10PlusAV1, hdr10PlusDiscWhy)
	if !s.skips.permanentKeys(ctx)[movieKey(1)] {
		t.Error("an HDR10+ file would be read again on every pick")
	}
	if _, err := s.UpdateSettings(ctx, SettingsPatch{Scope: &all}); err != nil {
		t.Fatal(err)
	}
	if len(s.skips.permanentKeys(ctx)) != 0 || s.prefs(ctx).disc != nil {
		t.Error("going back to everything must forget the AV1-only verdicts")
	}
}

// What the library recorded is read from films, their versions and episodes.
func TestDiscScopeReadsOrigins(t *testing.T) {
	ctx := context.Background()
	s := newTestService(t)
	set(t, s, map[string]string{keyScope: ScopeDiscAV1})
	for _, q := range []string{
		`INSERT INTO series (id, tmdb_id, title) VALUES (1, 1, 'Show')`,
		`INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, source_release) VALUES (1, 1, 1, 1, '/tv/a.mkv', 'Show.S01E01.1080p.BluRay.REMUX-GRP')`,
		`INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, converted_from_release) VALUES (1, 1, 2, 1, '/tv/b.mkv', 'x')`,
		`INSERT INTO episodes (series_id, season_number, episode_number, has_file, file_path, converted_from_size) VALUES (1, 1, 3, 1, '/tv/c.mkv', 9)`,
		`INSERT INTO movies (tmdb_id, title, has_file, movie_file_path, source_release) VALUES (5, 'Film', 1, '/m/f.mkv', 'Film.2020.BluRay.REMUX-GRP')`,
		`INSERT INTO movie_versions (movie_id, label, has_file, file_path, source_release) VALUES (1, 'x', 1, '/m/v.mkv', 'Film.2020.BluRay.REMUX-GRP')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d := s.loadDiscScope(ctx)
	if d.failed || d.sourceOf("/tv/a.mkv") != "Remux" || d.sourceOf("/m/v.mkv") != "Remux" || d.sourceOf("/m/f.mkv") != "Remux" ||
		!d.origins["/tv/b.mkv"].converted || !d.origins["/tv/c.mkv"].converted || d.origins["/tv/a.mkv"].converted {
		t.Fatalf("%+v", d)
	}
}
