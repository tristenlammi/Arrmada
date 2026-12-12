package quality

import (
	"fmt"
	"sort"
	"strings"

	"github.com/tristenlammi/arrmada/internal/parser"
)

// MediaType scopes a profile to a module (the Quality tabs).
const (
	MediaMovie  = "movie"
	MediaSeries = "series"
	MediaBook   = "book"
	MediaMusic  = "music"
)

// StoredProfile is a user-defined (or preset-derived) quality profile as it is
// persisted and edited in the builder. It projects to a runtime Profile plus a
// per-profile engine that also knows the profile's custom formats.
type StoredProfile struct {
	ID                 int64          `json:"id"`
	MediaType          string         `json:"media_type"`
	Name               string         `json:"name"`
	Base               string         `json:"base,omitempty"`
	AllowedResolutions []string       `json:"allowed_resolutions"`
	MinSource          string         `json:"min_source"`
	MaxSource          string         `json:"max_source"`
	BitrateCapMbps     float64        `json:"bitrate_cap_mbps"` // reject releases above this average bitrate (0 = no cap)
	SmallBias          float64        `json:"small_bias"`
	MinFormatScore     int            `json:"min_format_score"`
	FormatScores       map[string]int `json:"format_scores"`
	RequiredFormats    []string       `json:"required_formats,omitempty"` // formats a release must have (see Profile.Required)
	CustomFormats      []CustomFormat `json:"custom_formats,omitempty"`
	Keywords           []Keyword      `json:"keywords,omitempty"` // scored terms matched in the release name
	Rejected           []string       `json:"rejected,omitempty"` // hard-reject terms (incl. file types)
	MinSeeders         int            `json:"min_seeders"`        // reject releases below this seeder count
	StallMinutes       int            `json:"stall_minutes"`      // 0 = the global default, -1 = off, else fail-over after this long
	UpgradesEnabled    bool           `json:"upgrades_enabled"`   // keep seeking a better release after import
	// UpgradeMinPercent also upgrades when a release is at least this much better in
	// bitrate, as a percentage (0 = only upgrade on a real quality gain).
	//
	// A percentage rather than Mbps because it means the same thing at every resolution:
	// "2 Mbps better" more than doubles a 480p file and is noise on a 2160p one.
	UpgradeMinPercent float64 `json:"upgrade_min_percent"`
	// UpgradeTrigger is which kind of gain is worth replacing a file for (the builder's
	// "Replace for"): TriggerAny, TriggerSource, TriggerFormat, TriggerResolution or
	// TriggerLanguage (audio language only, upgradeBar.languageGain). ""
	// reads as TriggerAny, which is what every profile did before it existed. See rank.go.
	UpgradeTrigger string `json:"upgrade_trigger"`
	// AllowPreRelease lets a movie/series profile grab cams, telesyncs, screeners and the
	// like. Off — the default — refuses them.
	AllowPreRelease bool `json:"allow_prerelease"`
	// MultiCountsLanguage is the Audio language row's switch: a MULTi or Dual release that
	// names no language counts as maybe carrying a Must language, as some trackers (French
	// ones especially) label releases that carry the local dub. Off — the default, and what
	// every profile saved before it reads as — a Must has to be named in the release, or be
	// the title's original language (lang.go). Movie and series profiles only.
	MultiCountsLanguage bool `json:"multi_counts_language"`
	// Ideal is the profile's target file (ideal.go): what's grabbed, how releases rank and
	// what the library check judges against. nil = not set up. On save, a missing target
	// is read from the scores, while an empty one clears it.
	Ideal *IdealFile `json:"ideal,omitempty"`
	// Unwanted is the profile's Unwanted pack choices (unwanted.go); the zero value is the
	// defaults. Video profiles only.
	Unwanted Unwanted `json:"unwanted"`
	// GroupTiers are the profile's release-group tiers (grouptiers.go); nil means the
	// built-in suggestions (DefaultGroupTiers). Video profiles only.
	GroupTiers *GroupTiers `json:"group_tiers,omitempty"`
}

// Keyword scores releases whose name contains Term (case-insensitive). Positive
// prefers, negative avoids.
type Keyword struct {
	Term  string `json:"term"`
	Score int    `json:"score"`
}

// KeywordScore sums the scores of the keywords whose term appears in the release
// title (case-insensitive, token-bounded like reject terms — "web" must not match
// inside "cobweb"). Shared by the video engine and the book picker so "graphic
// audio +100" style preferences work everywhere.
func KeywordScore(keywords []Keyword, title string) int {
	lc := strings.ToLower(title)
	total := 0
	for _, k := range keywords {
		if containsTerm(lc, strings.ToLower(strings.TrimSpace(k.Term))) {
			total += k.Score
		}
	}
	return total
}

// Rejects reports whether the release title contains any of the profile's
// hard-reject terms (case-insensitive, token-bounded — "cam" must not reject
// "Camera", "com" must not reject "Complete").
func Rejects(rejected []string, title string) bool {
	lc := strings.ToLower(title)
	for _, term := range rejected {
		if containsTerm(lc, strings.ToLower(strings.TrimSpace(term))) {
			return true
		}
	}
	return false
}

// ToProfile projects the stored form into the runtime scoring Profile.
func (sp StoredProfile) ToProfile() Profile {
	res := make([]parser.Resolution, 0, len(sp.AllowedResolutions))
	for _, r := range sp.AllowedResolutions {
		res = append(res, parser.Resolution(r))
	}
	return Profile{
		Name:               sp.Name,
		AllowedResolutions: res,
		MinSource:          parser.Source(sp.MinSource),
		MaxSource:          parser.Source(sp.MaxSource),
		BitrateCapMbps:     sp.BitrateCapMbps,
		Windows:            sp.windows(),
		SmallBias:          sp.SmallBias,
		FormatScores:       sp.FormatScores,
		Required:           sp.RequiredFormats,
		MinFormatScore:     sp.MinFormatScore,
		Keywords:           sp.Keywords,
		Rejected:           sp.Rejected,
		MinSeeders:         sp.MinSeeders,
		// Video only: a book titled "TS Eliot…" must not be taken for a telesync.
		RejectPreRelease: (sp.MediaType == MediaMovie || sp.MediaType == MediaSeries) && !sp.AllowPreRelease,
		// Likewise the Unwanted pack: book and music names aren't video release names.
		Unwanted:   sp.Unwanted,
		NoUnwanted: sp.MediaType != MediaMovie && sp.MediaType != MediaSeries,
		GroupTiers: sp.groupTiers(),
		Languages:  sp.languages(),
		// Only meaningful beside a Must language, which only video profiles have.
		MultiCountsLanguage: sp.MultiCountsLanguage,
	}
}

// languages is the target's Audio language row, for the engine: none for book and music
// profiles, whose names aren't video release names.
func (sp StoredProfile) languages() map[string]string {
	if sp.Ideal == nil || (sp.MediaType != MediaMovie && sp.MediaType != MediaSeries && sp.MediaType != "") {
		return nil
	}
	return normLanguageRow(sp.Ideal.Language)
}

// groupTiers is the tiers the engine ranks with: none for book and music profiles.
func (sp StoredProfile) groupTiers() GroupTiers {
	if sp.MediaType != MediaMovie && sp.MediaType != MediaSeries {
		return GroupTiers{}
	}
	return effectiveTiers(sp.GroupTiers)
}

// windows is the target's bitrate windows, for the engine.
func (sp StoredProfile) windows() map[string]BitrateWindow {
	if sp.Ideal == nil {
		return nil
	}
	return sp.Ideal.Bitrate
}

// Engine builds an engine that knows both the built-in formats and this
// profile's custom formats.
func (sp StoredProfile) Engine() *Engine {
	return NewEngine(append(DefaultFormats(), sp.CustomFormats...))
}

// Summary renders a one-line, plain-language description of the profile.
func (sp StoredProfile) Summary() (summary string) {
	if sp.MediaType == MediaBook {
		return sp.bookSummary()
	}
	var parts []string
	switch {
	case len(sp.AllowedResolutions) == 0:
		parts = append(parts, "Any resolution")
	default:
		labels := make([]string, 0, len(sp.AllowedResolutions))
		for _, r := range sp.AllowedResolutions {
			labels = append(labels, resLabel(parser.Resolution(r)))
		}
		parts = append(parts, strings.Join(labels, " / "))
	}
	switch {
	case sp.MinSource != "" && sp.MaxSource != "":
		parts = append(parts, minSourceLabel(parser.Source(sp.MinSource))+"–"+minSourceLabel(parser.Source(sp.MaxSource)))
	case sp.MinSource != "":
		parts = append(parts, minSourceLabel(parser.Source(sp.MinSource))+"+")
	case sp.MaxSource != "":
		parts = append(parts, "up to "+minSourceLabel(parser.Source(sp.MaxSource)))
	}
	if u := sp.Unwanted.summary(); u != "" {
		defer func() { summary += " · " + u }()
	}
	if sp.Ideal != nil {
		// The target says it all, in the order it's set up.
		parts = append(parts, sp.Ideal.summary(sp.AllowedResolutions)...)
		return strings.Join(parts, " · ")
	}
	if sp.BitrateCapMbps > 0 {
		parts = append(parts, fmt.Sprintf("≤%.0f Mbps", sp.BitrateCapMbps))
	}
	if len(sp.RequiredFormats) > 0 {
		parts = append(parts, "requires "+strings.Join(sp.RequiredFormats, ", "))
	}
	var prefs []string
	for name, score := range sp.FormatScores {
		if score > 0 && !containsStr(sp.RequiredFormats, name) {
			prefs = append(prefs, name)
		}
	}
	sort.Strings(prefs)
	if len(prefs) > 0 {
		parts = append(parts, "prefers "+strings.Join(prefs, ", "))
	}
	return strings.Join(parts, " · ")
}

// bookSummary describes a book profile by the formats it prefers (highest score
// first) plus its keyword count — the two things a book profile actually tunes.
func (sp StoredProfile) bookSummary() string {
	type fs struct {
		name  string
		score int
	}
	var list []fs
	for n, s := range sp.FormatScores {
		if s > 0 {
			list = append(list, fs{n, s})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].name < list[j].name
	})
	names := make([]string, len(list))
	for i, f := range list {
		names[i] = f.name
	}
	var parts []string
	if len(names) > 0 {
		parts = append(parts, "prefers "+strings.Join(names, ", "))
	} else {
		parts = append(parts, "no formats selected")
	}
	if n := len(sp.Keywords); n > 0 {
		parts = append(parts, fmt.Sprintf("%d keyword%s", n, map[bool]string{true: "s", false: ""}[n != 1]))
	}
	return strings.Join(parts, " · ")
}

// FormatInfo describes a built-in custom format for the builder's toggle list.
// Group buckets it (hdr | audio | codec) so the UI can split video vs audio and
// enforce "only one per group" — you can't prefer both Dolby Vision and HDR10,
// or both Atmos and DTS-HD.
type FormatInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Group       string `json:"group"` // hdr | audio | codec
	// Target marks a format the target file sets (ideal.go); the builder shows the rest
	// among the advanced scores.
	Target bool `json:"target,omitempty"`
}

// formatMeta describes the built-in formats.
var formatMeta = map[string]struct{ desc, group string }{
	"Dolby Vision": {"Dynamic HDR — the premium colour format", "hdr"},
	"HDR10+":       {"HDR10 with dynamic metadata", "hdr"},
	"HDR10":        {"Standard high dynamic range (also matches HDR10+)", "hdr"},
	"HLG":          {"Broadcast HDR", "hdr"},
	"SDR":          {"No HDR", "hdr"},
	"Atmos":        {"Object-based surround audio", "audio"},
	"Lossless":     {"TrueHD, DTS-HD MA, DTS:X, FLAC or LPCM", "audio"},
	"TrueHD":       {"Lossless surround audio", "audio"},
	"DTS-HD":       {"Lossless DTS audio", "audio"},
	"HEVC":         {"x265 — smaller files, same quality", "codec"},
	"AV1":          {"The most efficient codec — needs newer players", "codec"},
	"H.264":        {"x264 — plays everywhere, biggest files", "codec"},
	"AMZN":         {"Amazon Prime Video WEB release", "streaming"},
	"NF":           {"Netflix WEB release", "streaming"},
	"ATVP":         {"Apple TV+ WEB release", "streaming"},
	"DSNP":         {"Disney+ WEB release", "streaming"},
	"HMAX":         {"HBO Max / Max WEB release", "streaming"},
	"MA":           {"Movies Anywhere WEB release", "streaming"},
	"PCOK":         {"Peacock WEB release", "streaming"},
}

// anyOfGroup is the group a built-in format is an alternative within — a release is
// exactly one codec and (bar a Dolby Vision hybrid) one HDR format, so requiring two of a
// group means "either". "" for formats that are features (Atmos) or custom formats.
func anyOfGroup(name string) string {
	switch g := formatMeta[name].group; g {
	case "codec", "hdr", "streaming":
		// A release comes from one service, so requiring two means "either".
		return g
	}
	return ""
}

// Catalog returns the built-in formats with friendly descriptions + groups.
func Catalog() []FormatInfo {
	inTarget := map[string]bool{}
	for _, tf := range targetFormats {
		inTarget[tf.format] = true
	}
	var out []FormatInfo
	for _, f := range DefaultFormats() {
		m := formatMeta[f.Name]
		out = append(out, FormatInfo{Name: f.Name, Description: m.desc, Group: m.group, Target: inTarget[f.Name]})
	}
	return out
}
