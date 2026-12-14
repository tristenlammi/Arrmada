// Package audiobook merges a folder of chapter files (e.g. 100+ MP3s) into a single
// chapterized .m4b using ffmpeg. Each source file becomes one chapter, titled from its
// filename. Requires ffmpeg + ffprobe on PATH (bundled in the Docker image).
//
// The point of the merge is ONE FILE, not a smaller one. Where the sources can be carried
// into an MP4 container untouched they are copied, and where they can't the encode is
// sized from the source rather than from a fixed number — a GraphicAudio production is
// full-cast with score and effects, and squeezing that through a 64k encoder is exactly
// the loss this is meant to avoid.
package audiobook

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/toolrun"
)

// Available reports whether ffmpeg and ffprobe are on PATH. A path lookup, not a run: it's
// asked on every merge request, and starting both tools each time (with no time limit) cost
// two processes and could hang the request.
func Available() bool {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return false
	}
	_, err := exec.LookPath("ffprobe")
	return err == nil
}

// audioInfo is what a source file tells us about itself.
type audioInfo struct {
	Codec      string
	BitrateBPS int64
	SampleRate int
	Channels   int
	DurationMS int64
}

// copyableCodecs are the codecs an MP4/M4B container carries natively, so a merge of them
// is a remux: the audio is byte-for-byte what it was.
//
// MP3 is deliberately absent. MP4 can technically hold it, but players handle it so
// inconsistently that a "successful" merge would produce a file some devices refuse — and
// the sources are deleted afterwards. An MP3 set is re-encoded instead, generously.
var copyableCodecs = map[string]bool{"aac": true, "alac": true}

// MergeOptions carries what the library knows about the book. Its values are the merged
// file's tags — Arrmada's record is the one the owner curates — and the first source's
// own tags fill in only what it leaves empty.
type MergeOptions struct {
	Title          string
	Author         string
	Series         string
	SeriesPosition float64 // 0 = unknown
	Year           int     // 0 = unknown
	Narrator       string  // written as the composer, where audiobook players look
}

// MergeResult is the measured length of the sources and of what came out, so the caller
// can refuse a short output before it replaces anything.
type MergeResult struct {
	SourceSeconds float64 // sum of the sources; 0 if any couldn't be measured
	OutputSeconds float64
}

// Merge concatenates the given audio files (in order) into a single .m4b at outPath, with
// one chapter per input file, the book's tags (opts, then the first source's) and the
// first source's embedded cover when it has one. outPath may be any name — the format is set explicitly,
// so the caller can write to a hidden temp name and rename it into place only once it's
// verified. It does not delete the sources — the caller decides.
func Merge(ctx context.Context, files []string, outPath string, opts MergeOptions) (MergeResult, error) {
	var res MergeResult
	if !Available() {
		return res, fmt.Errorf("audiobook merge needs ffmpeg — not installed")
	}
	if len(files) < 2 {
		return res, fmt.Errorf("need at least two files to merge")
	}

	tmp, err := os.MkdirTemp("", "arrmada-merge-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(tmp)

	infos := make([]audioInfo, len(files))
	known := true
	for i, f := range files {
		infos[i] = probeAudio(ctx, f)
		if infos[i].DurationMS <= 0 {
			known = false
		}
		res.SourceSeconds += float64(infos[i].DurationMS) / 1000
	}
	if !known {
		res.SourceSeconds = 0
	}

	// 1) concat list for ffmpeg's concat demuxer.
	var list strings.Builder
	for _, f := range files {
		// The concat demuxer needs single-quotes escaped as '\''.
		list.WriteString("file '" + strings.ReplaceAll(f, "'", `'\''`) + "'\n")
	}
	listPath := filepath.Join(tmp, "list.txt")
	if err := os.WriteFile(listPath, []byte(list.String()), 0o644); err != nil {
		return res, err
	}

	// 2) chapter metadata (ffmetadata) — cumulative durations, title = filename.
	var meta strings.Builder
	meta.WriteString(";FFMETADATA1\n")
	var startMs int64
	for i, f := range files {
		endMs := startMs + infos[i].DurationMS
		title := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		meta.WriteString("[CHAPTER]\nTIMEBASE=1/1000\n")
		meta.WriteString("START=" + strconv.FormatInt(startMs, 10) + "\n")
		meta.WriteString("END=" + strconv.FormatInt(endMs, 10) + "\n")
		meta.WriteString("title=" + sanitizeMeta(title) + "\n")
		startMs = endMs
	}
	metaPath := filepath.Join(tmp, "chapters.ffmeta")
	if err := os.WriteFile(metaPath, []byte(meta.String()), 0o644); err != nil {
		return res, err
	}

	// 3) mux into a single .m4b, copying the audio when the container can carry it.
	in := mergeInputs{list: listPath, chapters: metaPath, first: files[0], infos: infos,
		tags: mergeTags(readTags(ctx, files[0]), opts), out: outPath}
	if err := runMerge(ctx, in, hasCover(ctx, files[0]), runFFmpeg); err != nil {
		return res, err
	}
	res.OutputSeconds = float64(probeAudio(ctx, outPath).DurationMS) / 1000
	return res, nil
}

// mergeInputs is what one ffmpeg merge run is built from.
type mergeInputs struct {
	list, chapters, first string // the concat list, the chapter ffmetadata, the first source
	infos                 []audioInfo
	tags                  []string // key=value, from mergeTags
	out                   string
}

// mergeArgs builds the ffmpeg command. Input 1 is only the chapter list: taking its
// (empty) global tags is what once left merged files with no title or author, so global
// tags are cleared and set explicitly instead. With cover, input 2 — the first source
// again — supplies its embedded picture, copied as the file's attached cover.
func mergeArgs(in mergeInputs, cover bool) []string {
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "concat", "-safe", "0", "-i", in.list,
		"-i", in.chapters,
	}
	if cover {
		args = append(args, "-i", in.first)
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "1", "-map", "0:a")
	if cover {
		args = append(args, "-map", "2:v:0?")
	}
	args = append(args, encodeArgs(in.infos)...)
	if cover {
		args = append(args, "-c:v", "copy", "-disposition:v:0", "attached_pic")
	}
	for _, kv := range in.tags {
		args = append(args, "-metadata", kv)
	}
	return append(args, "-movflags", "+faststart", "-f", "mp4", in.out)
}

// runMerge runs the merge, with the cover when there is one. A cover the MP4 container
// can't hold (an exotic image codec) mustn't sink the merge: it's tried once more
// without the picture. Without a cover a failure is final — running a long re-encode
// twice for an error that has nothing to do with the cover would only double the wait.
func runMerge(ctx context.Context, in mergeInputs, cover bool, run func(ctx context.Context, args []string) ([]byte, error)) error {
	out, err := run(ctx, mergeArgs(in, cover))
	if err == nil {
		return nil
	}
	if cover && ctx.Err() == nil {
		_ = os.Remove(in.out)
		var retryOut []byte
		if retryOut, err = run(ctx, mergeArgs(in, false)); err == nil {
			return nil
		}
		out = append(append(out, " — and without the cover: "...), retryOut...)
	}
	return fmt.Errorf("ffmpeg merge failed: %v — %s", err, strings.TrimSpace(string(out)))
}

// mergeTimeout bounds one merge: it re-encodes a whole book (tens of hours of audio), which
// takes well under an hour on any machine; six hours is only reached when a read is stuck.
const mergeTimeout = 6 * time.Hour

func runFFmpeg(ctx context.Context, args []string) ([]byte, error) {
	return toolrun.CommandTimeout(ctx, mergeTimeout, toolrun.Background, "ffmpeg", args...).CombinedOutput()
}

func runFFprobe(ctx context.Context, args []string) ([]byte, error) {
	return toolrun.Command(ctx, toolrun.Normal, "ffprobe", args...).Output()
}

// hasCover reports whether a file carries a picture stream (an embedded cover). When
// ffprobe can't say, it answers yes: the cover is mapped as optional ("2:v:0?"), so
// trying costs nothing when there's none.
func hasCover(ctx context.Context, path string) bool {
	out, err := runFFprobe(ctx, []string{
		"-v", "quiet", "-select_streams", "v",
		"-show_entries", "stream=index", "-of", "csv=p=0", path,
	})
	return err != nil || strings.TrimSpace(string(out)) != ""
}

// Duration measures one audio file in seconds. An unreadable file or one with no known
// length is an error: a merge must never be judged complete against a guess.
func Duration(ctx context.Context, path string) (float64, error) {
	ms := probeAudio(ctx, path).DurationMS
	if ms <= 0 {
		return 0, fmt.Errorf("couldn't read the length of %s", filepath.Base(path))
	}
	return float64(ms) / 1000, nil
}

// DecodedDuration measures one audio file by decoding all of it, rather than trusting the
// container's figure. Slower than Duration, but exact: ffprobe estimates a VBR MP3 with no
// Xing/VBRI header from its bitrate and can be several percent out, which would fail a
// perfectly good merge's length check every time.
func DecodedDuration(ctx context.Context, path string) (float64, error) {
	out, err := toolrun.CommandTimeout(ctx, toolrun.ReadTimeout, toolrun.Background, "ffmpeg", "-nostdin", "-v", "error", "-i", path,
		"-map", "0:a:0", "-f", "null", "-progress", "pipe:1", "-").Output()
	if err != nil {
		return 0, fmt.Errorf("couldn't decode %s: %v", filepath.Base(path), err)
	}
	if secs := lastProgressSeconds(string(out)); secs > 0 {
		return secs, nil
	}
	return 0, fmt.Errorf("couldn't read the decoded length of %s", filepath.Base(path))
}

// lastProgressSeconds reads the final position from ffmpeg's -progress output. out_time_us
// is microseconds; older builds only print out_time_ms, which despite its name is also
// microseconds.
func lastProgressSeconds(progress string) float64 {
	var us int64
	for _, line := range strings.Split(progress, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || (k != "out_time_us" && k != "out_time_ms") {
			continue
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			us = n
		}
	}
	return float64(us) / 1e6
}

// carriedTags are the global tags worth keeping from the first source, where the book's
// record says nothing.
var carriedTags = []string{"title", "artist", "album_artist", "album", "composer", "grouping", "date", "comment"}

// mergedTagOrder is the order tags are written in (stable, so the arguments are too).
var mergedTagOrder = []string{"title", "artist", "album_artist", "album", "composer", "grouping", "genre", "date", "comment", "media_type"}

// readTags reads a file's global (format-level) tags, keys lower-cased.
func readTags(ctx context.Context, path string) map[string]string {
	tags := map[string]string{}
	out, err := runFFprobe(ctx, []string{
		"-v", "quiet",
		"-show_entries", "format_tags",
		"-of", "default=noprint_wrappers=1", path,
	})
	if err != nil {
		return tags
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || v == "" {
			continue
		}
		tags[strings.ToLower(strings.TrimPrefix(k, "TAG:"))] = v
	}
	return tags
}

// mergeTags picks the merged file's tags. Arrmada's record of the book wins — title and
// album, author as artist and album artist, year, series (as the grouping, where players
// that know series look), narrator (as the composer) — and the first source's tags fill
// whatever it leaves empty. A chapter file's own title ("Chapter 01") isn't the book's,
// so without a library title the album tag names the book. Genre is Audiobook and the
// iTunes media kind (media_type, written as stik) is 2, so players file it as one.
func mergeTags(src map[string]string, opts MergeOptions) []string {
	pick := map[string]string{}
	for _, k := range carriedTags {
		if v := strings.TrimSpace(src[k]); v != "" {
			pick[k] = v
		}
	}
	set := func(k, v string) {
		if v = strings.Join(strings.Fields(v), " "); v != "" {
			pick[k] = v
		}
	}
	title := firstNonEmpty(opts.Title, pick["album"])
	if title != "" {
		pick["title"], pick["album"] = title, title
	}
	set("artist", opts.Author)
	set("album_artist", opts.Author)
	if pick["album_artist"] == "" && pick["artist"] != "" {
		pick["album_artist"] = pick["artist"]
	}
	if opts.Year > 0 {
		pick["date"] = strconv.Itoa(opts.Year)
	}
	if series := strings.TrimSpace(opts.Series); series != "" {
		if opts.SeriesPosition > 0 {
			series += " #" + strconv.FormatFloat(opts.SeriesPosition, 'f', -1, 64)
		}
		set("grouping", series)
	}
	set("composer", opts.Narrator)
	pick["genre"], pick["media_type"] = "Audiobook", "2"
	var out []string
	for _, k := range mergedTagOrder {
		if v, ok := pick[k]; ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

// Plan describes how a set of files would be merged, so the caller can say so in the log
// before spending an hour on it.
type Plan struct {
	Copy       bool  // true = remux, the audio is untouched
	BitrateBPS int64 // encode target when Copy is false
	SampleRate int
	Channels   int
}

// PlanFor reports how these files would be merged. Exported so a caller can log the
// decision; Merge makes the same one internally.
func PlanFor(ctx context.Context, files []string) Plan {
	infos := make([]audioInfo, len(files))
	for i, f := range files {
		infos[i] = probeAudio(ctx, f)
	}
	return planOf(infos)
}

// planOf decides between a remux and an encode.
//
// Copying needs every source to agree: same codec, and one the container carries, at the
// same sample rate and channel count. A mid-stream change of any of those produces a file
// that plays wrong from that point on, and since the sources are deleted afterwards there
// is no second chance — so anything less than unanimous falls back to encoding.
func planOf(infos []audioInfo) Plan {
	if len(infos) == 0 {
		return Plan{}
	}
	first := infos[0]
	uniform := copyableCodecs[first.Codec] && first.SampleRate > 0 && first.Channels > 0
	for _, in := range infos[1:] {
		if in.Codec != first.Codec || in.SampleRate != first.SampleRate || in.Channels != first.Channels {
			uniform = false
			break
		}
	}
	if uniform {
		return Plan{Copy: true, SampleRate: first.SampleRate, Channels: first.Channels}
	}
	return Plan{BitrateBPS: encodeBitrate(infos), SampleRate: maxSampleRate(infos), Channels: maxChannels(infos)}
}

// encodeArgs turns the plan into ffmpeg flags.
func encodeArgs(infos []audioInfo) []string {
	p := planOf(infos)
	if p.Copy {
		return []string{"-c:a", "copy"}
	}
	args := []string{"-c:a", "aac", "-b:a", strconv.FormatInt(p.BitrateBPS, 10)}
	if p.SampleRate > 0 {
		args = append(args, "-ar", strconv.Itoa(p.SampleRate))
	}
	if p.Channels > 0 {
		args = append(args, "-ac", strconv.Itoa(p.Channels))
	}
	// Sources that disagree on sample rate or channel layout are exactly why we're
	// encoding rather than copying. Resampling explicitly makes the join seamless instead
	// of letting the decoder re-initialise mid-stream and drift the chapter timings.
	return append(args, "-af", "aresample=async=1:first_pts=0")
}

const (
	// minEncodeBPS is the floor for a re-encode. Below this even spoken word audibly
	// suffers, and the merge exists to make one file rather than a smaller one.
	minEncodeBPS int64 = 128_000
	// maxEncodeBPS caps it. Past this AAC has nothing left to give a lossy source, and
	// the file is just bigger.
	maxEncodeBPS int64 = 320_000
	// bitrateHeadroom over the source. A second lossy generation loses a little whatever
	// you do; encoding at the source's own bitrate rather than below it keeps that
	// difference inaudible, and the extra quarter buys back the transcode's overhead.
	bitrateHeadroom = 1.25
)

// encodeBitrate sizes the encode from the loudest source rather than a fixed number.
//
// The old fixed 64k halved a 128k MP3 and gutted a GraphicAudio production — full cast,
// score and effects, which is nothing like the single narrator that number assumes.
func encodeBitrate(infos []audioInfo) int64 {
	var peak int64
	for _, in := range infos {
		if in.BitrateBPS > peak {
			peak = in.BitrateBPS
		}
	}
	target := int64(float64(peak) * bitrateHeadroom)
	if target < minEncodeBPS {
		target = minEncodeBPS
	}
	if target > maxEncodeBPS {
		target = maxEncodeBPS
	}
	return target
}

func maxSampleRate(infos []audioInfo) int {
	best := 0
	for _, in := range infos {
		if in.SampleRate > best {
			best = in.SampleRate
		}
	}
	return best
}

func maxChannels(infos []audioInfo) int {
	best := 0
	for _, in := range infos {
		if in.Channels > best {
			best = in.Channels
		}
	}
	return best
}

// probeAudio reads a file's codec, bitrate, sample rate, channels and duration. Anything
// unreadable comes back zeroed, which planOf treats as "can't copy" — the safe answer.
func probeAudio(ctx context.Context, path string) audioInfo {
	out, err := runFFprobe(ctx, []string{
		"-v", "quiet",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name,bit_rate,sample_rate,channels:format=duration,bit_rate",
		"-of", "default=noprint_wrappers=1", path,
	})
	if err != nil {
		return audioInfo{}
	}
	var info audioInfo
	var formatBitrate int64
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || v == "" || v == "N/A" {
			continue
		}
		switch k {
		case "codec_name":
			info.Codec = strings.ToLower(v)
		case "sample_rate":
			info.SampleRate, _ = strconv.Atoi(v)
		case "channels":
			info.Channels, _ = strconv.Atoi(v)
		case "bit_rate":
			// Printed twice — once for the stream, once for the format. The stream's is
			// the accurate one; keep the larger so a stream that reports nothing still
			// gets the container's figure.
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > formatBitrate {
				formatBitrate = n
			}
		case "duration":
			if secs, err := strconv.ParseFloat(v, 64); err == nil {
				info.DurationMS = int64(secs * 1000)
			}
		}
	}
	info.BitrateBPS = formatBitrate
	return info
}

func sanitizeMeta(s string) string {
	// ffmetadata treats =, ;, #, \ and newlines specially — escape with a backslash.
	repl := strings.NewReplacer("\\", "\\\\", "=", "\\=", ";", "\\;", "#", "\\#", "\n", " ")
	return repl.Replace(s)
}
