package quality

import (
	"strconv"
	"testing"
)

// Issue #125: "Replace for: audio language only" (TriggerLanguage). A file is replaced
// when a release meets the profile's Audio language rules better — out of the avoided
// tier, more required languages, more preferred ones — and gives up nothing else; never
// for anything else, and never for a step down in language.

// langTriggerProfile is a movie profile with the Audio language row row, "Replace for"
// language, allowing 720p to 2160p, upgrades on; edit adjusts it first.
func langTriggerProfile(t *testing.T, s *Service, name string, row map[string]string, edit func(*StoredProfile)) string {
	t.Helper()
	sp := StoredProfile{Name: "lang trigger " + name, AllowedResolutions: []string{"720p", "1080p", "2160p"},
		UpgradeTrigger: TriggerLanguage, Ideal: &IdealFile{Language: row}}
	if edit != nil {
		edit(&sp)
	}
	return upgradeProfile(t, s, sp)
}

var (
	itMust       = map[string]string{"it": PrefMust}
	itWant       = map[string]string{"it": PrefWant}
	itMustDeWant = map[string]string{"it": PrefMust, "de": PrefWant}
)

// The sweep and the import gate agree on every case, in both rankings, and a language
// gain is recorded as one.
func TestLanguageTriggerUpgrades(t *testing.T) {
	bluRayEng := CurrentFile{Release: "Film.2021.1080p.BluRay.x264-OLD", SizeGB: 12, RuntimeMin: 120, OrigLanguage: "en",
		Facts: &FileFacts{Resolution: "1080p", Codec: "h264", HDR: "SDR", AudioLangs: []string{"eng"}}}
	cases := []struct {
		name string
		row  map[string]string
		cur  CurrentFile
		cand string
		want bool
	}{
		// Gains at the same resolution, source and formats.
		{"avoid → want", itaWantEngAvoid, escapeFile("1080p", "eng"), escITA1080, true},
		{"neutral → want", itWant, escapeFile("1080p", "eng"), escITA1080, true},
		{"Must missing → Must met", itMust, escapeFile("1080p", "eng"), escITA1080, true},
		{"Must beats Prefer", itMustDeWant, escapeFile("1080p", "deu"), escITA1080, true},
		{"Must kept, Prefer gained", itMustDeWant, escapeFile("1080p", "ita"), "Film.2021.iTALiAN.GERMAN.1080p.WEB-DL.x264-SPQR", true},
		// A language gain at a better quality is still one.
		{"avoid → want, and a better source", itaWantEngAvoid, escapeFile("1080p", "eng"), "Film.2021.iTALiAN.1080p.BluRay.x264-ROMA", true},
		// No language gain: nothing else is worth a re-download under this trigger.
		{"same language, another group", itaWantEngAvoid, escapeFile("1080p", "ita"), "Film.2021.iTALiAN.1080p.WEB-DL.x264-ROMA", false},
		{"same language, a better source", itaWantEngAvoid, escapeFile("1080p", "ita"), "Film.2021.iTALiAN.1080p.BluRay.x264-ROMA", false},
		{"same language, a higher resolution", itaWantEngAvoid, escapeFile("1080p", "ita"), escITA2160, false},
		{"Must already met", itMust, escapeFile("1080p", "ita"), escITA2160, false},
		{"partly avoided → want only (no gain)", itaWantEngAvoid, escapeFile("1080p", "ita", "eng"), escITA1080, false},
		{"want → avoid", itaWantEngAvoid, escapeFile("1080p", "ita"), escENG2160, false},
		// A language gain that costs quality the profile otherwise accepts is refused.
		{"avoid → want, but WEB-DL under the file's BluRay", itaWantEngAvoid, bluRayEng, escITA1080, false},
	}
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		for _, tc := range cases {
			ref := langTriggerProfile(t, s, tc.name, tc.row, nil)
			gb := 8.0
			pick, k, got := s.UpgradePick(ctx, ref, tc.cur, []Candidate{enCand(tc.cand, gb)})
			if got != tc.want || (got && pick.Name != tc.cand) {
				t.Errorf("%s: sweep ok=%v (%s, %s), want %v", tc.name, got, pick.Name, k, tc.want)
				continue
			}
			if got && k != KeyLanguage {
				t.Errorf("%s: decided on %q, want language", tc.name, k)
			}
			if gate := s.IsQualityUpgrade(ctx, ref, tc.cand, gb, tc.cur); gate != tc.want {
				t.Errorf("%s: import gate = %v, want %v (the sweep's verdict)", tc.name, gate, tc.want)
			}
		}
	})
}

// A language the file may already carry (its audio unread, a MULTi naming nothing) earns
// a release nothing, and a release that only might carry the language (a MULTi under "MULTi
// counts as having a required language") is no language upgrade: nothing is
// re-downloaded on a guess, and nothing loops through MULTi releases that turn out English.
func TestLanguageTriggerNeedsKnownLanguages(t *testing.T) {
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		want := langTriggerProfile(t, s, "unknown", itWant, nil)
		multiFile := CurrentFile{Release: escMULTi1080, SizeGB: 8, RuntimeMin: 120, OrigLanguage: "en"}
		if pick, k, ok := s.UpgradePick(ctx, want, multiFile, []Candidate{enCand(escITA1080, 8)}); ok {
			t.Errorf("a MULTi file whose audio is unread was replaced by %s (%s)", pick.Name, k)
		}
		// Under "MULTi counts" the MULTi is eligible, but it is no language gain over the
		// English file. Ranking v2 still leaves a file the profile no longer accepts (it
		// lacks the Must) for an eligible release no worse on quality — that rule (escapeKey,
		// KeyAvoid) is every trigger's, so "resolution only" takes the MULTi the same way.
		const multi = "Film.2021.MULTi.1080p.WEB-DL.x264-MIX"
		eng := escapeFile("1080p", "eng")
		must := langTriggerProfile(t, s, "multi counts", itMust, func(sp *StoredProfile) { sp.MultiCountsLanguage = true })
		res := langTriggerProfile(t, s, "multi counts res", itMust, func(sp *StoredProfile) {
			sp.MultiCountsLanguage, sp.UpgradeTrigger = true, TriggerResolution
		})
		_, k, ok := s.UpgradePick(ctx, must, eng, []Candidate{enCand(multi, 8)})
		_, resK, resOK := s.UpgradePick(ctx, res, eng, []Candidate{enCand(multi, 8)})
		if ok && k == KeyLanguage {
			t.Error("a MULTi that only might carry Italian was taken as a language upgrade")
		}
		if ok != resOK || k != resK {
			t.Errorf("MULTi over a file missing the Must: language trigger %v (%s), resolution trigger %v (%s), want the same", ok, k, resOK, resK)
		}
		// Control: a release that names Italian is one.
		if _, k, ok := s.UpgradePick(ctx, must, eng, []Candidate{enCand(escITA1080, 8)}); !ok || k != KeyLanguage {
			t.Errorf("control: a release naming Italian over the English file: %v (%s), want a language upgrade", ok, k)
		}
	})
}

// Upgrades off means off, whatever the trigger.
func TestLanguageTriggerRespectsUpgradesOff(t *testing.T) {
	s, ctx := testService(t)
	sp, err := s.Create(ctx, StoredProfile{MediaType: MediaMovie, Name: "off", UpgradesEnabled: false,
		AllowedResolutions: []string{"1080p"}, UpgradeTrigger: TriggerLanguage, Ideal: &IdealFile{Language: itaWantEngAvoid}})
	if err != nil {
		t.Fatal(err)
	}
	ref := "custom:" + strconv.FormatInt(sp.ID, 10)
	if _, _, ok := s.UpgradePick(ctx, ref, escapeFile("1080p", "eng"), []Candidate{enCand(escITA1080, 8)}); ok {
		t.Error("sweep upgraded with upgrades off")
	}
	if s.IsQualityUpgrade(ctx, ref, escITA1080, 8, escapeFile("1080p", "eng")) {
		t.Error("import gate upgraded with upgrades off")
	}
}

// No loop between two releases that each win on something: an Italian WEB-DL (a language
// the profile prefers) and a much heavier English one with Atmos (a format it prefers),
// with a +25% bitrate step set. Under "any" the bitrate step takes the English one over
// the Italian file (their preferences tie: one each); under "language" nothing may cost
// the language, and the Italian one is no language upgrade of the English file because it
// gives up the Atmos. Each file settles where it starts, on the sweep and at the import
// gate's bitrate margin alike.
func TestLanguageTriggerNoUpgradeLoop(t *testing.T) {
	const (
		ita = "Film.2021.iTALiAN.1080p.WEB-DL.DDP5.1.x264-SPQR"
		eng = "Film.2021.1080p.WEB-DL.TrueHD.Atmos.x264-BRIT"
	)
	gb := map[string]float64{ita: 4, eng: 14}
	fileOf := func(name string) CurrentFile {
		return CurrentFile{Release: name, SizeGB: gb[name], RuntimeMin: 120, OrigLanguage: "en"}
	}
	offers := []Candidate{enCand(ita, gb[ita]), enCand(eng, gb[eng])}
	profile := func(t *testing.T, s *Service, trigger string) string {
		return langTriggerProfile(t, s, "loop "+trigger, itWant, func(sp *StoredProfile) {
			sp.UpgradeTrigger, sp.UpgradeMinPercent = trigger, 25
			sp.Ideal.Audio = map[string]string{"atmos": PrefWant}
		})
	}
	// settle runs the sweep from start until it picks nothing, placing each pick: the
	// names it moved through.
	settle := func(t *testing.T, s *Service, ref, start string) []string {
		path := []string{start}
		cur := start
		for range 6 {
			pick, _, ok := s.UpgradePick(t.Context(), ref, fileOf(cur), offers)
			if !ok {
				return path
			}
			for _, seen := range path {
				if seen == pick.Name {
					t.Fatalf("upgrade loop: %v → %s", path, pick.Name)
				}
			}
			path = append(path, pick.Name)
			cur = pick.Name
		}
		t.Fatalf("never settled: %v", path)
		return nil
	}
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		lang := profile(t, s, TriggerLanguage)
		for _, start := range []string{ita, eng} {
			if path := settle(t, s, lang, start); len(path) != 1 {
				t.Errorf("from %s: moved %v, want it to stay", start, path)
			}
		}
		if !s.LosesLanguage(ctx, lang, eng, gb[eng], fileOf(ita)) {
			t.Error("import gate: the English release doesn't read as losing the Italian file's language")
		}
		if s.LosesLanguage(ctx, lang, ita, gb[ita], fileOf(eng)) {
			t.Error("import gate: the Italian release reads as losing a language over the English file")
		}
		// Control: under "any" the same pair does move, Italian → English, on the bitrate
		// step — the guard above is what keeps the language — and stops there.
		anyRef := profile(t, s, TriggerAny)
		if path := settle(t, s, anyRef, ita); len(path) != 2 || path[1] != eng {
			t.Errorf("control under any: %v, want the Italian file replaced by the English one", path)
		}
		if s.LosesLanguage(ctx, anyRef, eng, gb[eng], fileOf(ita)) {
			t.Error("LosesLanguage applied under a trigger other than language")
		}
	})
}

// The language escape (#137) under the language trigger: an all-avoided file may still
// give up resolution once for a release in a wanted language (it's the gain this trigger
// is for), the same-resolution release in that language is preferred when there is one,
// and after the escape nothing replaces the file again — no second escape, no climb back
// up in resolution (that isn't a language gain), no English release.
func TestLanguageTriggerComposesWithEscape(t *testing.T) {
	forEachRanking(t, func(t *testing.T, mode string) {
		s, ctx := testService(t)
		setRanking(t, s, mode)
		ref := langTriggerProfile(t, s, "escape", itaWantEngAvoid, nil)
		eng2160 := escapeFile("2160p", "eng")

		pick, k, ok := s.UpgradePick(ctx, ref, eng2160, []Candidate{enCand(escITA1080, 8)})
		if !ok || pick.Name != escITA1080 || k != KeyPreferences {
			t.Fatalf("escape: %v %s %s, want %s on preferences", ok, pick.Name, k, escITA1080)
		}
		if !s.IsLanguageUpgrade(ctx, ref, escITA1080, 8, eng2160) {
			t.Error("escape: the lower-resolution import gate refused what the sweep grabbed")
		}
		// With an Italian 2160p on offer too, that one is taken: a language gain at the
		// file's resolution, not the escape.
		pick, k, ok = s.UpgradePick(ctx, ref, eng2160, []Candidate{enCand(escITA1080, 8), enCand(escITA2160, 20)})
		if !ok || pick.Name != escITA2160 || k != KeyLanguage {
			t.Errorf("with an Italian 2160p on offer: %v %s %s, want %s on language", ok, pick.Name, k, escITA2160)
		}
		// Spent: never a second escape.
		var asked int
		spent := eng2160
		spent.EscapeUsed = usedEscape(true, &asked)
		if pick, k, ok := s.UpgradePick(ctx, ref, spent, []Candidate{enCand(escITA1080, 8)}); ok {
			t.Errorf("escaped twice: %s (%s)", pick.Name, k)
		}
		// After the escape: the Italian 1080p file stays.
		placed := CurrentFile{Release: escITA1080, SizeGB: 8, RuntimeMin: 120, OrigLanguage: "en",
			Facts: &FileFacts{Resolution: "1080p", Codec: "h264", HDR: "SDR", AudioLangs: []string{"ita"}}}
		offers := []Candidate{enCand(escENG2160, 20), enCand(escITA2160, 20), enCand(escENGRemux, 60),
			enCand("Film.2021.iTALiAN.1080p.BluRay.x264-ROMA", 12)}
		if pick, k, ok := s.UpgradePick(ctx, ref, placed, offers); ok {
			t.Errorf("after the escape the Italian file was replaced by %s (%s)", pick.Name, k)
		}
	})
}
