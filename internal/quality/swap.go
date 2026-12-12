package quality

import (
	"context"
	"sort"
	"strings"
)

// Swapping a library file for another release without downloading it: TorBox's Delete
// (Locally) onto an "equivalent" (internal/automation, debrid_equiv.go). The admin frees the
// disk; the file is replaced by a different release TorBox has cached. That's only allowed
// when the profile would never call it a step down, judged by the rules an upgrade is
// judged by (upgradeBar), from the other side: the release must be one the profile would
// grab, at no lower a resolution, carrying nothing the profile avoids that the file
// doesn't (formats and languages, intoAvoid and the language escape's guards), and ranked
// no lower than the file (noWorse: the score under classic ranking, the avoid and quality
// keys under v2, against a converted file's original too). Unlike an upgrade it needn't be
// better, and the profile needn't have upgrades on. The language escape's lower-resolution
// pick is never taken here: a swap never drops resolution.

// SwapAcceptable reports whether candRelease (candSizeGB, 0 when unknown) may replace the
// current file under the profile ref, and why not when it may not. runtimeMin is the
// content's length (Delete (Locally) passes what ffprobe read through the link; 0 when not
// known yet): with it the release is judged as a grab would judge it, bitrate window and
// ceiling included, and the title's language for the foreign-only-dub check.
func (s *Service) SwapAcceptable(ctx context.Context, ref, candRelease string, candSizeGB float64, runtimeMin int, current CurrentFile) (bool, string) {
	if strings.TrimSpace(candRelease) == "" {
		return false, "the release has no name to judge"
	}
	if strings.TrimSpace(current.Release) == "" && current.Facts == nil {
		return false, "the local file's quality isn't known, so it can't be compared"
	}
	p, e := s.Resolve(ctx, ref)
	bar := current.upgradeBar(p, e)
	if bar.resRank == 0 {
		return false, "the local file's resolution isn't known, so it can't be compared"
	}
	cand := current.arriving(candRelease, candSizeGB).WithLanguage(current.OrigLanguage)
	if runtimeMin > 0 {
		cand = cand.WithRuntime(runtimeMin)
	}
	ev := e.Evaluate(p, cand)
	if !ev.Eligible {
		why := "the quality profile wouldn't take it"
		if ev.RejectReason != "" {
			why += " (" + ev.RejectReason + ")"
		}
		return false, why
	}
	if resRank[ev.Candidate.Release.Resolution] < bar.resRank {
		return false, "its resolution is lower than the local file's"
	}
	if w, ok := p.Windows[ResolutionKey(ev.Candidate.Release.Resolution)]; ok && w.Min > 0 && runtimeMin > 0 {
		if br := cand.bitrateMbps(); br > 0 && br < w.Min {
			return false, "its bitrate is under the profile's floor"
		}
	}
	if bar.intoAvoid(ev) {
		return false, "it has something the profile avoids that the local file doesn't"
	}
	if p.avoidsALanguage() && bar.namesAvoided(candRelease) && !(bar.langAvoided && bar.recordedAvoided()) {
		return false, "its audio is only in languages the profile avoids"
	}
	if !bar.noWorse(ev) {
		return false, "it ranks below the local file under the quality profile"
	}
	return true, ""
}

// SwapAudioFits checks a replacement's audio tracks (their language tags, as ffprobe read
// them) against the local file's: no language the local file has may be lost (the Must
// languages among them included), and no language the profile avoids may be added.
// "" when it fits, else why not.
func (s *Service) SwapAudioFits(ctx context.Context, ref, origLang string, local, copy []string) string {
	has := func(set []string, code string) bool {
		for _, l := range set {
			if l != "" && baseLang(l) == code {
				return true
			}
		}
		return false
	}
	// An untagged track can't be told apart from any other: with one on the local file, a
	// copy with fewer tracks may have lost it, so it's refused.
	untagged := false
	for _, l := range local {
		untagged = untagged || l == "" || baseLang(l) == ""
	}
	if untagged && len(copy) < len(local) {
		return "TorBox's copy has fewer audio tracks than the local file, which has one with no language tag"
	}
	// Whatever the rules: no audio language the local file has may be lost. An untagged
	// track ("" or und) counts neither way.
	for _, l := range local {
		if code := baseLang(l); l != "" && code != "" && !has(copy, code) {
			return "TorBox's copy has no " + langNames([]string{code}) + " audio track, which the local file has"
		}
	}
	p, _ := s.Resolve(ctx, ref)
	rules := langRules(p.Languages, origLang)
	if len(rules) == 0 {
		return ""
	}
	codes := make([]string, 0, len(rules))
	for c := range rules {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	for _, code := range codes {
		switch rules[code] {
		case PrefMust:
			if has(local, code) && !has(copy, code) {
				return "TorBox's copy has no " + langNames([]string{code}) + " audio track, which the profile requires"
			}
		case PrefAvoid:
			if !p.NoUnwanted && has(copy, code) && !has(local, code) {
				return "TorBox's copy adds " + langNames([]string{code}) + " audio, which the profile avoids"
			}
		}
	}
	return ""
}

// Swap verdicts: how a release compares with the local file under the profile, for TorBox's
// manual picker (Choose release → TorBox). Information only: the admin decides.
const (
	SwapBetter  = "better"
	SwapSame    = "same"
	SwapLower   = "lower"
	SwapUnknown = "unknown"
)

// SwapCompare says whether candRelease is better than, as good as or lower than the current
// file under the profile ref, with why when it's lower (SwapAcceptable's reason). Unknown
// when the local file's quality can't be read. Nothing is refused here: the manual picker
// shows a lower release in amber and lets the admin take it.
func (s *Service) SwapCompare(ctx context.Context, ref, candRelease string, candSizeGB float64, runtimeMin int, current CurrentFile) (verdict, why string) {
	if strings.TrimSpace(candRelease) == "" {
		return SwapUnknown, "the release has no name to judge"
	}
	if strings.TrimSpace(current.Release) == "" && current.Facts == nil {
		return SwapUnknown, "the local file's quality isn't known"
	}
	p, e := s.Resolve(ctx, ref)
	bar := current.upgradeBar(p, e)
	if bar.resRank == 0 {
		return SwapUnknown, "the local file's resolution isn't known"
	}
	if ok, why := s.SwapAcceptable(ctx, ref, candRelease, candSizeGB, runtimeMin, current); !ok {
		return SwapLower, why
	}
	cand := current.arriving(candRelease, candSizeGB).WithLanguage(current.OrigLanguage)
	if runtimeMin > 0 {
		cand = cand.WithRuntime(runtimeMin)
	}
	if _, ok := bar.gain(TriggerAny, e.Evaluate(p, cand)); ok {
		return SwapBetter, ""
	}
	return SwapSame, ""
}
