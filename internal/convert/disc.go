package convert

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tristenlammi/arrmada/internal/parser"
)

// Disc copies to AV1: the opt-in scope. Normally Convert takes any file whose bitrate is
// wasteful and writes HEVC (or AV1, when a test picks it). With this scope chosen it takes
// only files close to their source (remuxes, heavy BluRay encodes, uncompressed video) and
// always writes AV1. Those are the files where a re-encode saves the most and costs the
// least: the picture is compressed for what is, in effect, the first time. Everything else
// is left entirely alone, its tracks included.
//
// All the usual checks apply: the rehearsal, the quality check, the HDR check, the minimum
// saving, and the original kept in the hold. What AV1 can't carry (HDR10+, a Dolby Vision
// layer being kept) isn't converted to HEVC instead; the file stays as it is.

const keyScope = "convert_scope" // what Convert works on: ScopeAll | ScopeDiscAV1

// The scopes (Settings.Scope).
const (
	ScopeAll     = "all"      // anything wasteful; what every install did before the choice
	ScopeDiscAV1 = "disc_av1" // remuxes, BluRay and uncompressed files only, always to AV1
)

// scopeOf reads a saved scope; anything unknown is the default.
func scopeOf(v string) string {
	if v == ScopeDiscAV1 {
		return ScopeDiscAV1
	}
	return ScopeAll
}

// How much a file must spend, in bits per pixel per frame, to count under ScopeDiscAV1.
const (
	// remuxMinBPP is the least a file called a remux must spend (about 5 Mb/s at 1080p24,
	// 20 Mb/s at 4K24). Anything leaner was re-encoded, whatever its name says.
	remuxMinBPP = 0.10
	// blurayMinBPP is the same for a BluRay encode (7.5 Mb/s at 1080p24, 30 Mb/s at 4K24).
	// A leaner one has already been squeezed once, and squeezing it again costs detail.
	blurayMinBPP = 0.15
	// unnamedMinBPP and unnamedMinBPPOld are for a file nothing names the source of: only a
	// bitrate no web release uses says it came off a disc (40 Mb/s at 4K24 for HEVC, 15 Mb/s
	// at 1080p24 for H.264 and older).
	unnamedMinBPP    = 0.20
	unnamedMinBPPOld = 0.30
)

// uncompressed are codecs that keep the picture whole, or close to it: raw, lossless and
// editing formats. Such a file is a source, however it's named.
var uncompressed = map[string]bool{
	"rawvideo": true, "v210": true, "v410": true, "r210": true, "ffv1": true, "huffyuv": true,
	"ffvhuff": true, "utvideo": true, "magicyuv": true, "lagarith": true, "prores": true,
	"dnxhd": true, "cfhd": true, "jpeg2000": true, "qtrle": true, "hap": true,
}

const notDiscWhy = "not a remux, BluRay or uncompressed file — Convert is set to disc copies only"

// fileOrigin is what the library recorded about where a file came from.
type fileOrigin struct {
	release   string // the release it was imported from; "" = not recorded
	converted bool   // Convert re-encoded it, or a smaller release replaced it
}

// discScope is ScopeDiscAV1's view of the library, read once per prefs. Nil = the scope is
// off.
type discScope struct {
	origins map[string]fileOrigin // by path
	failed  bool                  // the records couldn't be read
}

// loadDiscScope reads where every file came from, or nil when the scope isn't chosen.
func (s *Service) loadDiscScope(ctx context.Context) *discScope {
	if scopeOf(s.settings.Get(ctx, keyScope, "")) != ScopeDiscAV1 {
		return nil
	}
	d := &discScope{origins: map[string]fileOrigin{}}
	if s.db == nil {
		return d
	}
	for _, t := range [][2]string{{"movies", "movie_file_path"}, {"movie_versions", "file_path"}, {"episodes", "file_path"}} {
		if err := d.load(ctx, s.db, t[0], t[1]); err != nil {
			// Without the records a file Convert already shrank looks like the remux it was.
			d.failed = true
			if s.log != nil {
				s.log.Warn("convert: couldn't read where the library's files came from", "table", t[0], "err", err)
			}
			return d
		}
	}
	return d
}

func (d *discScope) load(ctx context.Context, db *sql.DB, table, pathCol string) error {
	rows, err := db.QueryContext(ctx,
		`SELECT `+pathCol+`, source_release, converted_from_release <> '' OR converted_from_size > 0
		   FROM `+table+` WHERE `+pathCol+` <> ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var path, release string
		var converted bool
		if err := rows.Scan(&path, &release, &converted); err != nil {
			return err
		}
		o := d.origins[path] // a double episode, or a film's file, can be on more than one row
		if o.release == "" {
			o.release = release
		}
		o.converted = o.converted || converted
		d.origins[path] = o
	}
	return rows.Err()
}

// sourceOf is the source a file's release name states or, failing that, its file name.
func (d *discScope) sourceOf(path string) parser.Source {
	if r := d.origins[path].release; r != "" {
		if src := parser.Parse(r).Source; src != parser.SourceUnknown {
			return src
		}
	}
	return parser.Parse(filepath.Base(path)).Source
}

// worth decides whether a file is close enough to its source to convert, and if not, why
// not. It stands in for videoWorth under this scope.
func (d *discScope) worth(mi *MediaInfo, path string) (bool, string) {
	if mi == nil || mi.VideoCodec == "" {
		return false, ""
	}
	switch {
	case d.failed:
		return false, "couldn't check whether this file was converted before — left alone"
	case mi.DVUnconvertible():
		return videoWorth(mi)
	case codecClass(mi.VideoCodec) == "av1":
		return false, "already AV1"
	case d.origins[path].converted:
		return false, "already converted, or replaced with a smaller release — it isn't a disc copy any more"
	case mi.EncodeHDR() == "HDR10+":
		return false, hdr10PlusDiscWhy
	case uncompressed[strings.ToLower(mi.VideoCodec)]:
		return true, ""
	}
	bpp, kbps := videoBitsPerPixel(mi)
	if bpp <= 0 {
		return false, "its bitrate couldn't be read, so there's no telling whether it's a disc copy"
	}
	name, need := "", 0.0
	switch d.sourceOf(path) {
	case parser.SourceRemux:
		name, need = "a remux", remuxMinBPP
	case parser.SourceBluray:
		name, need = "a BluRay encode", blurayMinBPP
	case parser.SourceUnknown:
		need = unnamedMinBPPOld
		if c := codecClass(mi.VideoCodec); c == "hevc" || c == "vp9" {
			need = unnamedMinBPP
		}
		if bpp < need {
			return false, notDiscWhy
		}
		return true, ""
	default:
		return false, notDiscWhy
	}
	if bpp < need {
		return false, fmt.Sprintf("%s, but already compressed · %.1f Mb/s", name, float64(kbps)/1000)
	}
	return true, ""
}

// Why a file with HDR that AV1 conversions can't carry is left alone.
const (
	hdr10PlusDiscWhy = "HDR10+ — AV1 conversions can't keep it, so it's left alone"
	dvDiscWhy        = "Dolby Vision — AV1 conversions can't keep its layer, so it's left alone"
)
