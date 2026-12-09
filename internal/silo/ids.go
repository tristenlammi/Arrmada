package silo

import (
	"crypto/sha1" //nolint:gosec // a name-based (v5) UUID is SHA-1 by definition, not a security use
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"
)

// Silo's ids, translated between its two APIs.
//
// Silo names a title by a content id: movie-tmdb-603, series-tvdb-81189,
// season-tvdb-81189-2, episode-tvdb-81189-2-5, or local-<28 hex> for an unmatched file. Its
// own web app opens a title at /item/<content id>, and its own API (admin sessions) names
// what is playing by it.
//
// Its Jellyfin-compatible API names the same title by a UUID that packs the content id
// reversibly: byte 0 is the kind (2 an item, 4 a season), bytes 1–15 the packed content id,
// zero-padded. The packing is Silo's contentid.Pack: a tag (0xC0 movie, 0xC1 series, 0xC2
// season, 0xC3 episode, 0xC4 local), then for a provider-anchored id the provider (1 TMDB,
// 2 IMDb, 3 TVDB), the number of digits and the number as uvarints, then the season (and
// episode) number as uvarints; a local id is its 14 hash bytes. Silo keeps the encoding
// stable because Jellyfin apps store these ids. An id packed any other way (an old
// numeric one, or a hashed one for a content id too long to pack) doesn't translate, and
// the functions here say so rather than guess.
//
// A Jellyfin-compatible user is one profile of one Silo account; its id is the name-based
// UUID of "<account id>:<profile id>" in Silo's own namespace (PseudoUserID), sent as 32 hex
// digits. Silo's own API names the account and profile separately, so a play seen there
// becomes the same user a Jellyfin-style sign-in returns.

const (
	compatKindItem   byte = 2
	compatKindSeason byte = 4

	tagMovie   byte = 0xC0
	tagSeries  byte = 0xC1
	tagSeason  byte = 0xC2
	tagEpisode byte = 0xC3
	tagLocal   byte = 0xC4

	localHashLen = 14
)

var providers = [...]string{1: "tmdb", 2: "imdb", 3: "tvdb"}

func providerCode(p string) byte {
	for i, name := range providers {
		if name != "" && name == p {
			return byte(i)
		}
	}
	return 0
}

// parseUUID reads a UUID in its dashed (36) or bare (32 hex) form.
func parseUUID(s string) ([16]byte, bool) {
	var out [16]byte
	s = strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if len(s) != 32 {
		return out, false
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return out, false
	}
	copy(out[:], b)
	return out, true
}

// Dashed spells a 32-digit id the way Silo writes item ids (8-4-4-4-12, lower case); any
// other value comes back unchanged.
func Dashed(id string) string {
	u, ok := parseUUID(id)
	if !ok {
		return id
	}
	h := hex.EncodeToString(u[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Compact spells a UUID as 32 lower-case hex digits; any other value comes back unchanged.
func Compact(id string) string {
	u, ok := parseUUID(id)
	if !ok {
		return id
	}
	return hex.EncodeToString(u[:])
}

// ContentIDFromCompat is the content id a Jellyfin-compatible item or season id packs
// ("movie-tmdb-603"), or false when it packs none.
func ContentIDFromCompat(compatID string) (string, bool) {
	u, ok := parseUUID(compatID)
	if !ok || (u[0] != compatKindItem && u[0] != compatKindSeason) || u[1] == 0 {
		return "", false
	}
	id, ok := unpack(u[1:])
	if !ok {
		return "", false
	}
	// Only accept what packs back to the very same id: anything else wasn't Silo's.
	if back, ok := CompatID(id); !ok || Compact(back) != hex.EncodeToString(u[:]) {
		return "", false
	}
	return id, true
}

// CompatID is the Jellyfin-compatible id of a content id, in Silo's dashed form, or false
// when the content id doesn't pack (a malformed id, or one too long).
func CompatID(contentID string) (string, bool) {
	payload, ok := pack(contentID)
	if !ok || len(payload) > 15 {
		return "", false
	}
	var u [16]byte
	u[0] = compatKindItem
	if payload[0] == tagSeason {
		u[0] = compatKindSeason
	}
	copy(u[1:], payload)
	return Dashed(hex.EncodeToString(u[:])), true
}

// SeriesContentID is the show an episode or season content id belongs to
// ("episode-tvdb-81189-2-5" → "series-tvdb-81189"), or false for anything else.
func SeriesContentID(contentID string) (string, bool) {
	parts := strings.Split(strings.TrimSpace(contentID), "-")
	switch {
	case len(parts) == 5 && parts[0] == "episode", len(parts) == 4 && parts[0] == "season":
	default:
		return "", false
	}
	id := "series-" + parts[1] + "-" + parts[2]
	if _, ok := pack(id); !ok {
		return "", false
	}
	return id, true
}

func pack(contentID string) ([]byte, bool) {
	id := strings.TrimSpace(contentID)
	if rest, ok := strings.CutPrefix(id, "local-"); ok {
		raw, err := hex.DecodeString(rest)
		if err != nil || len(raw) != localHashLen {
			return nil, false
		}
		return append([]byte{tagLocal}, raw...), true
	}
	parts := strings.Split(id, "-")
	var tag byte
	var nNums int
	switch {
	case parts[0] == "movie" && len(parts) == 3:
		tag = tagMovie
	case parts[0] == "series" && len(parts) == 3:
		tag = tagSeries
	case parts[0] == "season" && len(parts) == 4:
		tag, nNums = tagSeason, 1
	case parts[0] == "episode" && len(parts) == 5:
		tag, nNums = tagEpisode, 2
	default:
		return nil, false
	}
	code := providerCode(parts[1])
	if code == 0 {
		return nil, false
	}
	digits := parts[2]
	if parts[1] == "imdb" {
		var ok bool
		if digits, ok = strings.CutPrefix(digits, "tt"); !ok {
			return nil, false
		}
	}
	if !allDigits(digits) {
		return nil, false
	}
	value, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return nil, false
	}
	out := []byte{tag, code}
	out = binary.AppendUvarint(out, uint64(len(digits)))
	out = binary.AppendUvarint(out, value)
	for _, s := range parts[3 : 3+nNums] {
		if !allDigits(s) {
			return nil, false
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return nil, false
		}
		out = binary.AppendUvarint(out, n)
	}
	return out, true
}

func unpack(data []byte) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	tag, body := data[0], data[1:]
	if tag == tagLocal {
		if len(body) != localHashLen {
			return "", false
		}
		return "local-" + hex.EncodeToString(body), true
	}
	var kind string
	var nNums int
	switch tag {
	case tagMovie:
		kind = "movie"
	case tagSeries:
		kind = "series"
	case tagSeason:
		kind, nNums = "season", 1
	case tagEpisode:
		kind, nNums = "episode", 2
	default:
		return "", false
	}
	if len(body) == 0 || int(body[0]) >= len(providers) || providers[body[0]] == "" {
		return "", false
	}
	provider := providers[body[0]]
	body = body[1:]
	nums := make([]uint64, 0, 2+nNums)
	for range 2 + nNums {
		v, n := binary.Uvarint(body)
		if n <= 0 {
			return "", false
		}
		nums = append(nums, v)
		body = body[n:]
	}
	width := nums[0]
	if width == 0 || width > 20 {
		return "", false
	}
	digits := strconv.FormatUint(nums[1], 10)
	if uint64(len(digits)) < width {
		digits = strings.Repeat("0", int(width)-len(digits)) + digits
	}
	if provider == "imdb" {
		digits = "tt" + digits
	}
	var b strings.Builder
	b.WriteString(kind + "-" + provider + "-" + digits)
	for _, n := range nums[2:] {
		b.WriteString("-" + strconv.FormatUint(n, 10))
	}
	return b.String(), true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// pseudoUserNamespace is the namespace Silo derives its Jellyfin-compatible user ids in.
var pseudoUserNamespace = [16]byte{0x3d, 0xfc, 0xc3, 0x88, 0xbf, 0x95, 0x55, 0x72, 0xbc, 0x16, 0x7f, 0x1a, 0x37, 0x59, 0x92, 0xdd}

// PseudoUserID is the Jellyfin-compatible user id (32 hex digits) of one profile of one
// Silo account, as Silo's own API names them: account "7", profile "primary".
func PseudoUserID(accountID, profileID string) string {
	h := sha1.New() //nolint:gosec // name-based UUID (RFC 4122 version 5)
	h.Write(pseudoUserNamespace[:])
	h.Write([]byte(strings.TrimSpace(accountID) + ":" + profileID))
	sum := h.Sum(nil)
	var u [16]byte
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x50 // version 5
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return hex.EncodeToString(u[:])
}
