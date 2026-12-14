package subtitles

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/langs"
	"github.com/tristenlammi/arrmada/internal/toolrun"
)

// whisperGen wraps the bundled whisper.cpp CLI for local AI subtitle generation. It's inert when
// the binary or a model isn't present — the module then reports AI as unavailable instead of
// failing, so everything builds/runs before the Dockerfile bundles whisper.
type whisperGen struct {
	bin string // whisper-cli path: the portable build, Vulkan or CPU ("" = not installed)
	// sycl is the Intel oneAPI build (whisper-cli-sycl), tried first when it's bundled. On
	// an Arc card it's the only build that uses the matrix units: ggml's Vulkan backend
	// keeps them off for Alchemist. "" when the image doesn't carry it.
	sycl        string
	modelsDir   string // where the GGML model files live (data dir / whisper)
	noGPUFlag   bool   // whether this build understands --no-gpu (i.e. was built with a GPU backend)
	noFallback  bool   // --no-fallback available
	suppressNST bool   // --suppress-nst available
	dtwFlag     bool   // --dtw (token timestamps by DTW over the attention heads) available
	jsonFull    bool   // --output-json-full available
	flashAttn   bool   // --flash-attn available (a real speedup on GPU backends)
	noContext   bool   // --no-context available
	carryPrompt bool   // --carry-initial-prompt available (prompt reaches every window, not just the first)
	cpuOnly     bool   // the build has no GPU backend at all (see CPUOnly)
	dlMu        sync.Mutex
	dl          map[string]bool // model filenames currently downloading

	// backend is what the last run actually used: "vulkan", "cpu", or "" before any run.
	// Learned from whisper-cli's own output rather than guessed from the build, since a
	// Vulkan build on a host with no visible device silently runs on the CPU.
	backendMu sync.Mutex
	backend   string
	device    string // the GPU line whisper printed ("Intel(R) Arc(tm) A380 ... matrix cores: none")

	// syclOff is set the first time the oneAPI build fails or runs without a GPU; from then
	// on the portable build is used, and syclWhy says what happened. Sticky for the life of
	// the process: a broken driver doesn't fix itself between episodes, and retrying it on
	// every chunk would cost a model load each time.
	syclOff    bool
	syclWhy    string
	syclProbed bool                    // the one-off device probe has run (sycl.go)
	syclDev    int                     // the SYCL device index the probe settled on; 0 = whisper's default
	note       func(level, msg string) // where to report on the switch, when the service wants to hear it
	log        *slog.Logger            // debug lines (the exact whisper-cli arguments); nil = quiet
}

// pickBin is the build to run: the oneAPI one while it works, else the portable one.
func (w *whisperGen) pickBin() string {
	w.backendMu.Lock()
	defer w.backendMu.Unlock()
	if w.sycl != "" && !w.syclOff {
		return w.sycl
	}
	return w.bin
}

// disableSycl retires the oneAPI build for this process and says why, once.
func (w *whisperGen) disableSycl(why string) {
	w.backendMu.Lock()
	already := w.syclOff
	w.syclOff, w.syclWhy = true, why
	note := w.note
	w.backendMu.Unlock()
	if !already && note != nil {
		note("warn", "AI: Intel oneAPI (SYCL) whisper build set aside, using the Vulkan/CPU build instead — "+why)
	}
}

// SyclNote is why the oneAPI build isn't in use ("" while it is, or was never bundled).
func (w *whisperGen) SyclNote() string {
	if w == nil {
		return ""
	}
	w.backendMu.Lock()
	defer w.backendMu.Unlock()
	return w.syclWhy
}

// CPUOnly reports a whisper build with no GPU backend at all: the arm64 image, which sets
// ARRMADA_WHISPER_CPU_ONLY=1. Running on the CPU is then expected rather than a sign of a
// GPU that isn't reaching the container; it only changes what Settings says.
func (w *whisperGen) CPUOnly() bool {
	return w != nil && w.cpuOnly
}

// Device is the GPU whisper reported, with its capability flags — "matrix cores:
// none" on that line is the single biggest reason a Vulkan run is slow.
func (w *whisperGen) Device() string {
	if w == nil {
		return ""
	}
	w.backendMu.Lock()
	defer w.backendMu.Unlock()
	return w.device
}

// deviceOf pulls the device line out of whisper's output. The Vulkan backend prints
// "ggml_vulkan: 0 = <device> (<driver>) | uma: .. | fp16: .. | matrix cores: <mode>";
// the SYCL backend prints a table whose first row is
// "| 0| [level_zero:gpu:0]| Intel Arc A380 Graphics| 12.55| 128| 1024| 32| 6001M| 1.6.33276|"
// (type, name, version, compute units, work-group, sub-group, memory, driver), and a
// separate "SYCL_USE_XMX: yes" line for whether the build targets the matrix units.
func deviceOf(out []byte) string {
	xmx := ""
	if i := bytes.Index(out, []byte("SYCL_USE_XMX: ")); i >= 0 {
		rest := out[i+len("SYCL_USE_XMX: "):]
		if j := bytes.IndexByte(rest, '\n'); j >= 0 {
			rest = rest[:j]
		}
		xmx = strings.TrimSpace(string(rest))
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		for _, p := range []string{"ggml_vulkan: 0 = ", "Vulkan0: "} {
			if i := bytes.Index(line, []byte(p)); i >= 0 {
				return strings.TrimSpace(string(line[i+len(p):]))
			}
		}
	}
	// SYCL: the row of the device ggml said it used.
	main := syclMainDevice(out)
	for _, r := range syclDevices(out) {
		if r.Index != main {
			continue
		}
		d := fmt.Sprintf("%s %s | %d CUs | %s | driver %s", r.Name, r.Type, r.CUs, r.Mem, r.Driver)
		if xmx != "" {
			d += " | XMX: " + xmx
		}
		return d
	}
	return ""
}

// Backend reports which compute backend the AI last ran on, for the status panel.
func (w *whisperGen) Backend() string {
	if w == nil {
		return ""
	}
	w.backendMu.Lock()
	defer w.backendMu.Unlock()
	return w.backend
}

func (w *whisperGen) setBackend(b string) {
	w.backendMu.Lock()
	w.backend = b
	w.backendMu.Unlock()
}

func (w *whisperGen) setDevice(d string) {
	w.backendMu.Lock()
	w.device = d
	w.backendMu.Unlock()
}

// threads is how many CPU threads to give whisper-cli. Its default is 4, which on a
// 24-core host left five-sixths of the machine idle and made a 45-minute episode take
// most of an hour. Diminishing returns past ~16 on the decoder, so cap there.
func threads() int {
	n := runtime.NumCPU()
	if n > 16 {
		n = 16
	}
	if n < 1 {
		n = 1
	}
	return n
}

// backendOf reads which backend whisper-cli reported using. whisper says
// "whisper_backend_init_gpu: using SYCL0 backend" / "using Vulkan0 backend" when it has
// a GPU and "no GPU found" when it hasn't; the Vulkan build also prints a
// "ggml_vulkan: Found N Vulkan devices" line at startup when it has a device.
func backendOf(out []byte) string {
	switch {
	case bytes.Contains(out, []byte("no GPU found")):
		return "cpu"
	case bytes.Contains(out, []byte("using SYCL")):
		return "sycl"
	case bytes.Contains(out, []byte("using Vulkan")), bytes.Contains(out, []byte("ggml_vulkan: Found")), bytes.Contains(out, []byte("Vulkan0")):
		return "vulkan"
	}
	return "cpu"
}

// GGML model filenames (from ggerganov/whisper.cpp on Hugging Face). turbo is fast and used
// for same-language transcription; large-v3 is required for translate-to-English (turbo can't
// translate).
const (
	modelTurbo = "ggml-large-v3-turbo.bin"
	modelLarge = "ggml-large-v3.bin"
)

// dtwPreset names the model's alignment-head preset for --dtw, which is how whisper-cli
// produces per-token timestamps worth having.
func dtwPreset(model string) string {
	switch filepath.Base(model) {
	case modelTurbo:
		return "large.v3.turbo"
	case modelLarge:
		return "large.v3"
	}
	return ""
}

func detectWhisper(modelsDir string) *whisperGen {
	bin, _ := exec.LookPath("whisper-cli")
	sycl, _ := exec.LookPath("whisper-cli-sycl")
	if bin == "" {
		// Only the oneAPI build: it's the one and only build, with nothing to fall back to.
		bin, sycl = sycl, ""
	}
	w := &whisperGen{bin: bin, sycl: sycl, modelsDir: modelsDir, dl: map[string]bool{},
		cpuOnly: os.Getenv("ARRMADA_WHISPER_CPU_ONLY") == "1"}
	if bin != "" {
		// Flags differ between whisper.cpp versions; an unknown one makes whisper-cli print
		// usage and do nothing. Probe the help text once and pass only what it knows. Both
		// builds come from the same whisper.cpp tag, so one probe covers them.
		out, _ := toolrun.Command(context.Background(), toolrun.Normal, bin, "--help").CombinedOutput()
		w.noGPUFlag = strings.Contains(string(out), "--no-gpu")
		w.noFallback = strings.Contains(string(out), "--no-fallback")
		w.suppressNST = strings.Contains(string(out), "--suppress-nst")
		w.flashAttn = strings.Contains(string(out), "--flash-attn")
		w.noContext = strings.Contains(string(out), "--no-context")
		w.carryPrompt = strings.Contains(string(out), "--carry-initial-prompt")
		w.dtwFlag = strings.Contains(string(out), "--dtw")
		w.jsonFull = strings.Contains(string(out), "--output-json-full")
	}
	return w
}

func (w *whisperGen) hasModel(name string) bool {
	if w == nil || w.modelsDir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(w.modelsDir, name))
	return err == nil && fi.Size() > 0
}

// available reports whether generation can actually run (a binary + at least one usable
// model). detectWhisper guarantees bin is set whenever any build is present.
func (w *whisperGen) available() bool {
	return w != nil && w.bin != "" && (w.hasModel(modelTurbo) || w.hasModel(modelLarge))
}

// canRun reports whether a model for the task is installed (see modelPath).
func (w *whisperGen) canRun(translate bool) bool { return w.modelPath(translate) != "" }

// modelPath picks the model for the task: translate-to-English requires large-v3 (turbo can't
// translate); same-language transcription prefers turbo and falls back to large-v3. "" = no
// suitable model.
func (w *whisperGen) modelPath(translate bool) string {
	if translate {
		if w.hasModel(modelLarge) {
			return filepath.Join(w.modelsDir, modelLarge)
		}
		return ""
	}
	if w.hasModel(modelTurbo) {
		return filepath.Join(w.modelsDir, modelTurbo)
	}
	if w.hasModel(modelLarge) {
		return filepath.Join(w.modelsDir, modelLarge)
	}
	return ""
}

// audioStreamFor picks the audio stream the AI should listen to: for a transcription,
// the first track in the wanted language (a commentary track only if nothing else is);
// for a translation, the track flagged default, else the first. -1 means ffmpeg's own
// default, used when the file's streams aren't known.
func audioStreamFor(mi *mediaInfo, lang string, translate bool) (int, AudioTrack) {
	if mi == nil || len(mi.Audio) == 0 {
		return -1, AudioTrack{}
	}
	if !translate {
		pick := -1
		for _, t := range mi.Audio {
			if !langMatches(t.Lang, langs.Base(lang)) { // whisper hears languages, not regions
				continue
			}
			if strings.Contains(strings.ToLower(t.Title), "commentary") {
				if pick < 0 {
					pick = t.Index
				}
				continue
			}
			return t.Index, t
		}
		if pick >= 0 {
			return pick, mi.Audio[pick]
		}
		return -1, AudioTrack{}
	}
	for _, t := range mi.Audio {
		if t.Default {
			return t.Index, t
		}
	}
	return mi.Audio[0].Index, mi.Audio[0]
}

// generate produces an SRT for one language from a video's audio: extract 16 kHz mono,
// cut it into chunks at silences (chunks.go), run whisper.cpp on each with DTW word
// timestamps, and build the cues from the timed words (words.go). translate=true asks
// whisper to translate the (foreign) audio to English; srcLang is that audio's language
// tag ("" when the track is untagged). audioStream is the 0:a:N stream to transcribe, or
// -1 for ffmpeg's default.
func (w *whisperGen) generate(ctx context.Context, ffmpeg, videoPath, srtPath, lang, srcLang string, translate bool, audioStream int, progress func(pct int)) error {
	model := w.modelPath(translate)
	if model == "" {
		return fmt.Errorf("no whisper model available for %s", ifElse(translate, "translation", "transcription"))
	}
	if !w.jsonFull {
		return fmt.Errorf("this whisper-cli build has no --output-json-full; rebuild the image (whisper.cpp v1.9+)")
	}
	// Work in the temp dir under a clean (space-free) base.
	wav := filepath.Join(os.TempDir(), fmt.Sprintf("whisper-%d.wav", time.Now().UnixNano()))
	defer os.Remove(wav)

	// 1. Extract mono 16 kHz PCM — what whisper expects — from the chosen audio stream,
	// and confirm it's real audio.
	if err := extractWAV(ctx, ffmpeg, videoPath, audioStream, wav); err != nil {
		return err
	}
	if fi, err := os.Stat(wav); err != nil || fi.Size() < 4096 {
		return fmt.Errorf("extracted audio was empty (no decodable audio track?)")
	}
	return w.generateWAV(ctx, ffmpeg, wav, srtPath, lang, srcLang, translate, false, progress)
}

// generateWAV is generate from an already-extracted 16 kHz mono WAV — the job's shared
// one (audio.go), so a file whose audio was read for a sync check or language detection
// isn't read again. The WAV is left in place.
func (w *whisperGen) generateWAV(ctx context.Context, ffmpeg, wav, srtPath, lang, srcLang string, translate, preferLarge bool, progress func(pct int)) error {
	model := w.modelPath(translate)
	if preferLarge {
		// A redo with AI: the bigger model, when it's there, for a better second try.
		if p := w.modelPath(true); p != "" {
			model = p
		}
	}
	if model == "" {
		return fmt.Errorf("no whisper model available for %s", ifElse(translate, "translation", "transcription"))
	}
	if !w.jsonFull {
		return fmt.Errorf("this whisper-cli build has no --output-json-full; rebuild the image (whisper.cpp v1.9+)")
	}
	base := filepath.Join(os.TempDir(), fmt.Sprintf("whisper-%d", time.Now().UnixNano()))
	total := wavDuration(wav)

	// 2. Cut at silences. A failed detection just means one chunk.
	sils, err := detectSilences(ctx, ffmpeg, wav, total)
	if err != nil && ctx.Err() != nil {
		return err
	}
	chunks := planChunks(total, sils)

	// 3. Transcribe each chunk. Timestamps come back relative to the chunk; the chunk's
	// start is added when the words are read.
	var words []word
	lay := layoutFor(lang, translate)
	noGPU := false
	dtw := w.dtwFlag
	// Settle which device the oneAPI build should use (and whether it works here)
	// before spending a chunk on it.
	w.probeSycl(ctx, model)
	bin := w.pickBin()
	for i, c := range chunks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cwav := fmt.Sprintf("%s-c%d.wav", base, i)
		outB := fmt.Sprintf("%s-c%d", base, i)
		if err := cutChunk(ctx, ffmpeg, wav, c, cwav); err != nil {
			return err
		}
		prog := func(pct int) {
			if progress != nil {
				progress(overallProgress(c, pct, total))
			}
		}
		run := func(b string) ([]byte, error) {
			args := w.args(model, cwav, outB, lang, srcLang, translate, dtw)
			if noGPU {
				args = append(args, "--no-gpu")
			}
			if b == w.sycl && w.syclDev > 0 {
				args = append(args, "-dev", strconv.Itoa(w.syclDev))
			}
			return runWhisper(ctx, b, args, prog)
		}
		if i == 0 && w.log != nil {
			w.log.Debug("subtitles: whisper-cli", "bin", bin, "args", strings.Join(w.args(model, cwav, outB, lang, srcLang, translate, dtw), " "))
		}
		out, err := run(bin)
		if err != nil && bin == w.sycl && ctx.Err() == nil {
			// The oneAPI build failed outright (no Level Zero device, a driver the runtime
			// doesn't like, out of memory). Retire it and carry on with the portable build,
			// for this chunk and everything after.
			w.disableSycl("it failed: " + tailStr(out, 300))
			bin = w.bin
			out, err = run(bin)
		}
		if err != nil && dtw && ctx.Err() == nil {
			// DTW needs the model's alignment-head preset and the backend's cooperation;
			// if this build refuses, the words fall back to segment timing rather than
			// the whole file failing.
			dtw = false
			out, err = run(bin)
		}
		if err != nil && !noGPU && w.noGPUFlag && ctx.Err() == nil {
			// A GPU build that can't initialise its device (driver missing in the container,
			// /dev/dri not passed through, an out-of-memory on a small card) fails outright
			// rather than degrading. Retry on the CPU: slower, but it produces the subtitle.
			noGPU = true
			out, err = run(bin)
		}
		os.Remove(cwav)
		if err != nil {
			os.Remove(outB + ".json")
			return fmt.Errorf("whisper: %w: %s", err, tailStr(out, 400))
		}
		// Recorded per chunk, so the status reflects whatever ran last.
		if noGPU {
			w.setBackend("cpu")
			w.setDevice("")
		} else {
			w.setBackend(backendOf(out))
			w.setDevice(deviceOf(out))
		}
		if bin == w.sycl && !noGPU && backendOf(out) != "sycl" && ctx.Err() == nil {
			// It ran, but on the CPU: the oneAPI build saw no GPU. This chunk's output is
			// fine; the portable build (which may have Vulkan) takes over from the next one.
			w.disableSycl("it found no Level Zero GPU. Check /dev/dri is passed to the container and that `clinfo` inside it lists the card; the Vulkan build is used meanwhile")
			bin = w.bin
		}
		data, rerr := os.ReadFile(outB + ".json")
		os.Remove(outB + ".json")
		if rerr != nil {
			return fmt.Errorf("whisper produced no output for chunk %d: %s", i+1, tailStr(out, 400))
		}
		ws, perr := wordsFromJSONIn(data, c.start, lay)
		if perr != nil {
			return perr
		}
		words = append(words, ws...)
	}
	if len(words) == 0 {
		return fmt.Errorf("whisper found no speech in the audio")
	}

	// 4. Words → cues → SRT, minus stock-phrase hallucinations, sentences cased. Chinese
	// and Japanese have no case, and the casing pass re-spaces a cue's words, so it's
	// skipped for them.
	cues := shapeWordCuesIn(words, lay)
	if !lay.noSpace {
		cues = fixCasing(cues, translate || isEnglish(lang))
	}
	srt := filterStockPhrases(formatSRT(cues))
	return os.WriteFile(srtPath, []byte(srt), 0o644)
}

// args builds the whisper-cli command line for one chunk.
//
//   - -ojf: full JSON with per-token timestamps (what the cues are built from).
//   - -dtw: token timestamps aligned over the attention heads rather than whisper's
//     experimental estimate — the difference between a word timed to the audio and
//     one timed to where the decoder happened to be.
//   - -nf: temperature fallback re-decodes a window up to five more times when the
//     first decode looks poor; the windows that look poor are music and noise, where
//     every retry invents the same line. Off.
//   - --suppress-nst: no ♪ / [Music] tokens.
//   - -pp: progress lines, which runWhisper turns into the job's progress.
//   - -l: the language spoken. Transcribing, that's the wanted language. Translating, it's
//     the audio's own language (srcLang) — without it whisper-cli assumes English and
//     decodes French audio under an English language token — or "auto" when the track
//     is untagged, so whisper detects it.
func (w *whisperGen) args(model, wav, outBase, lang, srcLang string, translate, dtw bool) []string {
	args := []string{"-m", model, "-f", wav, "-ojf", "-of", outBase, "-t", strconv.Itoa(threads()), "-pp"}
	if translate {
		src := langs.ISO1(srcLang)
		if src == "" {
			src = "auto"
		}
		args = append(args, "-l", src, "--translate")
	} else if lang != "" {
		if l := langs.ISO1(lang); l != "" {
			lang = l // whisper knows "pt", not "pt-br"
		}
		args = append(args, "-l", lang)
	}
	if dtw {
		if p := dtwPreset(model); p != "" {
			args = append(args, "-dtw", p)
		}
	}
	if w.noFallback {
		args = append(args, "-nf")
	}
	if w.suppressNST {
		args = append(args, "--suppress-nst")
	}
	// Flash attention fuses the attention kernels; on the GPU backends it is a
	// straightforward speedup with the same output.
	if w.flashAttn {
		args = append(args, "-fa")
	}
	// Whisper conditions each 30 s window on the text it produced for the last one, so
	// a window that came out lowercase and unpunctuated drags the rest of the chunk
	// with it. Decode the windows independently instead, and hand every one of them a
	// punctuated, cased prompt to copy the style of — English only, since the prompt
	// must be in the language being written.
	if w.noContext {
		args = append(args, "-nc")
	}
	if w.carryPrompt && (translate || isEnglish(lang)) {
		args = append(args, "--prompt", stylePromptEnglish, "--carry-initial-prompt")
	}
	return args
}

// stylePromptEnglish is the initial prompt: ordinary written English with capitals and
// punctuation, which is the style whisper then continues in. Its content is never
// part of the output.
const stylePromptEnglish = "Hello, how are you? I'm fine, thank you. Let's get started."

// progressRe matches whisper-cli's -pp output: "whisper_print_progress_callback: progress =  25%".
var progressRe = regexp.MustCompile(`progress\s*=\s*(\d{1,3})%`)

// runWhisper runs whisper-cli, streaming its output so progress lines reach the caller
// while it runs, and returns the full combined output for diagnostics afterwards. The old
// CombinedOutput held everything until exit — fine for errors, useless for a bar.
func runWhisper(ctx context.Context, bin string, args []string, progress func(int)) ([]byte, error) {
	cmd := toolrun.Command(ctx, toolrun.Background, bin, args...)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		return nil, err
	}
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		last := -1
		for sc.Scan() {
			line := sc.Bytes()
			buf.Write(line)
			buf.WriteByte('\n')
			if progress == nil {
				continue
			}
			if m := progressRe.FindSubmatch(line); m != nil {
				if pct, err := strconv.Atoi(string(m[1])); err == nil && pct != last && pct >= 0 && pct <= 100 {
					last = pct
					progress(pct)
				}
			}
		}
	}()
	err := cmd.Wait()
	pw.Close()
	<-done
	return buf.Bytes(), err
}

// tailStr returns the last n bytes of out as a single trimmed line (for error diagnostics).
func tailStr(out []byte, n int) string {
	s := strings.TrimSpace(string(out))
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return strings.ReplaceAll(s, "\n", " ⏎ ")
}

// aiPlan decides how (if at all) AI can produce a wanted-language subtitle from a file's
// audio. audioLangs is every language the file's audio is known to be in: the tracks'
// tags, plus what detection heard on an untagged track (heardAudio).
//
//	"transcribe" — the audio is already in that language (turbo is enough);
//	"translate"  — the target is English and the audio is in another language: whisper's
//	               only translation direction (needs large-v3, -l <the audio's language>).
//	               When nothing at all is known about the audio — untagged and not
//	               detected — this is the fallback too, with -l auto;
//	""           — impossible: Whisper can't translate into a non-English language.
func aiPlan(audioLangs []string, wanted string) string {
	for _, a := range audioLangs {
		if langMatches(a, langs.Base(wanted)) { // Brazilian audio transcribes to pt-br just fine
			return "transcribe"
		}
	}
	if isEnglish(wanted) {
		return "translate"
	}
	return ""
}

func isEnglish(l string) bool { return langs.Base(l) == "en" }

// audioLangWord names an audio track's language for a note: its canonical code ("fr"),
// or "untagged".
func audioLangWord(tag string) string {
	if c := langs.Canonical(tag); c != "" {
		return c
	}
	return "untagged"
}

func ifElse(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

// DetectedLang is the language whisper heard on an untagged audio stream, and how sure it
// was (0-1). A vote that didn't settle (voteLanguage) is kept with Prob 0: the track was
// listened to, and the answer is neither used nor asked for again.
type DetectedLang struct {
	Lang string  `json:"lang"`
	Prob float64 `json:"prob"`
}

// detectMinProb is how sure detection must be before its answer is used.
const detectMinProb = 0.6

// detectSample is how much audio one sample is: whisper decides the language from one
// 30 s window.
const detectSample = 30 * time.Second

// detectPoints is how many places in a track detection listens at, and detectStretch how
// much audio after each one it searches for speech. Samples spread through the runtime
// mean one flashback, song or scene in another language can't carry the answer.
const (
	detectPoints  = 3
	detectStretch = 2 * time.Minute
)

// detectedRe matches whisper.cpp's "whisper_full_with_state: auto-detected language: en
// (p = 0.970215)".
var detectedRe = regexp.MustCompile(`auto-detected language:\s*([a-z]{2,3}(?:[-_][a-z]+)?)\s*\(p\s*=\s*([0-9]*\.?[0-9]+)\)`)

// parseDetectedLanguage reads whisper-cli's detection line; ok is false without one.
func parseDetectedLanguage(out []byte) (DetectedLang, bool) {
	m := detectedRe.FindSubmatch(out)
	if m == nil {
		return DetectedLang{}, false
	}
	p, err := strconv.ParseFloat(string(m[2]), 64)
	if err != nil {
		return DetectedLang{}, false
	}
	lang := langs.Canonical(string(m[1]))
	if lang == "" {
		lang = string(m[1])
	}
	return DetectedLang{Lang: lang, Prob: p}, true
}

// detectionMarks are where in a track the samples come from: a quarter, half and three
// quarters of the way through — well past the logos, the cold open and the opening
// titles. A runtime too short for them to be a sample apart gives fewer.
func detectionMarks(total time.Duration) []time.Duration {
	var out []time.Duration
	for i := 1; i <= detectPoints; i++ {
		at := total * time.Duration(i) / (detectPoints + 1)
		if len(out) > 0 && at-out[len(out)-1] < detectSample {
			continue
		}
		out = append(out, at)
	}
	return out
}

// detectionWindow picks the sample in one stretch of audio (long, its speech chunks
// planned from its silences): the first speech chunk, at most 30 s of it — music and
// silence tell whisper nothing. Without one, the stretch's first 30 s.
func detectionWindow(long time.Duration, chunks []chunk) chunk {
	if len(chunks) > 0 {
		c := chunks[0]
		return chunk{c.start, min(c.end, c.start+detectSample)}
	}
	return chunk{0, min(long, detectSample)}
}

// voteLanguage settles what the samples heard: the language most of them heard wins, as
// sure as the mean of their probabilities. A language no more than half of them agree on
// isn't an answer, and comes back with Prob 0 ("listened, couldn't tell"), so the track
// stays unknown rather than taking a guess. Every sample must have been heard (detectVote
// doesn't vote on a partial set).
func voteLanguage(heard []DetectedLang) DetectedLang {
	votes, sum := map[string]int{}, map[string]float64{}
	for _, d := range heard {
		if d.Lang != "" {
			votes[d.Lang]++
			sum[d.Lang] += d.Prob
		}
	}
	best := ""
	for l, n := range votes {
		if best == "" || n > votes[best] || (n == votes[best] && (sum[l] > sum[best] || (sum[l] == sum[best] && l < best))) {
			best = l
		}
	}
	if best == "" {
		return DetectedLang{}
	}
	d := DetectedLang{Lang: best, Prob: sum[best] / float64(votes[best])}
	if 2*votes[best] <= len(heard) {
		d.Prob = 0
	}
	return d
}

// settleVote is detectVote's answer once every sample was tried: a vote when all of them
// were heard, otherwise an error — a sample that failed (a decode error, a GPU hiccup) is
// worth trying again later, and "couldn't tell" is kept for good.
func settleVote(heard []DetectedLang, tried int, lastErr error) (DetectedLang, error) {
	if len(heard) < tried || tried == 0 {
		if lastErr == nil {
			lastErr = errors.New("no sample to listen to")
		}
		return DetectedLang{}, fmt.Errorf("%d of %d samples couldn't be listened to: %w", tried-len(heard), tried, lastErr)
	}
	return voteLanguage(heard), nil
}

// errGaveWay is a background detection that stopped for a subtitle job (identify.go): not
// a failure, and nothing is recorded.
var errGaveWay = errors.New("gave way to a subtitle job")

// detectArgs is whisper-cli's command line for language detection: -dl stops after
// detecting, -l auto asks it to. Nothing else — no -ml, -sow or --vad.
func detectArgs(model, wav string) []string {
	return []string{"-m", model, "-f", wav, "-dl", "-l", "auto", "-t", strconv.Itoa(threads())}
}

// detect asks whisper which language is spoken in a 16 kHz mono WAV (the job's shared
// extraction): a sample from each of detectionMarks, put to a vote.
func (w *whisperGen) detect(ctx context.Context, ffmpeg, wav string) (DetectedLang, error) {
	return w.detectVote(ctx, ffmpeg, wavDuration(wav), false, nil, func(ctx context.Context, c chunk, dst string) error {
		return cutChunk(ctx, ffmpeg, wav, c, dst)
	})
}

// detectFile is detect straight from a video's audio stream (0:a:N) of the given
// runtime, for the background identification (identify.go): each stretch is decoded on
// its own, so a file is never extracted whole to be listened to for a minute and a half.
// It runs as background work: before each sample it asks stop, and gives way (errGaveWay)
// when a subtitle job is waiting; and it never probes or sets aside the oneAPI build,
// which only a subtitle job's own run may decide.
func (w *whisperGen) detectFile(ctx context.Context, ffmpeg, video string, stream int, total time.Duration, stop func() bool) (DetectedLang, error) {
	return w.detectVote(ctx, ffmpeg, total, true, stop, func(ctx context.Context, c chunk, dst string) error {
		out, err := toolrun.CommandTimeout(ctx, toolrun.SampleTimeout, toolrun.Background, ffmpeg, stretchArgs(video, stream, c, dst)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("extract audio: %w: %s", err, tailStr(out, 200))
		}
		if fi, err := os.Stat(dst); err != nil || fi.Size() < 1024 {
			return fmt.Errorf("extract audio: empty output")
		}
		return nil
	})
}

// stretchArgs is ffmpeg's command line for one stretch of one audio stream as 16 kHz mono
// PCM. -ss before -i seeks the input, so nothing before the stretch is decoded.
func stretchArgs(video string, stream int, c chunk, dst string) []string {
	return []string{"-y", "-hide_banner", "-nostats",
		"-ss", fmt.Sprintf("%.3f", c.start.Seconds()), "-t", fmt.Sprintf("%.3f", (c.end - c.start).Seconds()),
		"-i", video, "-map", fmt.Sprintf("0:a:%d", stream), "-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", dst}
}

// detectVote listens at each of detectionMarks: cut writes the stretch of audio from
// there as a 16 kHz mono WAV, its first speech is the sample, and settleVote settles the
// answers. turbo is used when it's installed (it detects as well as large-v3 and loads
// faster), else large-v3. background and stop are detectFile's.
func (w *whisperGen) detectVote(ctx context.Context, ffmpeg string, total time.Duration, background bool, stop func() bool, cut func(ctx context.Context, c chunk, dst string) error) (DetectedLang, error) {
	model := w.modelPath(false)
	if model == "" {
		return DetectedLang{}, fmt.Errorf("no whisper model installed")
	}
	if total <= 0 {
		return DetectedLang{}, fmt.Errorf("no audio to listen to")
	}
	dir, err := os.MkdirTemp("", "whisper-dl-*")
	if err != nil {
		return DetectedLang{}, err
	}
	defer os.RemoveAll(dir)
	marks := detectionMarks(total)
	var heard []DetectedLang
	var lastErr error
	for i, at := range marks {
		if stop != nil && stop() {
			return DetectedLang{}, errGaveWay
		}
		stretch := filepath.Join(dir, fmt.Sprintf("stretch-%d.wav", i))
		sample := filepath.Join(dir, fmt.Sprintf("sample-%d.wav", i))
		err := cut(ctx, chunk{at, min(total, at+detectStretch)}, stretch)
		if err == nil {
			long := wavDuration(stretch)
			sils, serr := detectSilences(ctx, ffmpeg, stretch, long)
			if serr != nil && ctx.Err() != nil {
				return DetectedLang{}, serr
			}
			err = cutChunk(ctx, ffmpeg, stretch, detectionWindow(long, planChunks(long, sils)), sample)
		}
		var d DetectedLang
		if err == nil {
			d, err = w.detectSample(ctx, model, sample, background)
		}
		if ctx.Err() != nil {
			return DetectedLang{}, ctx.Err()
		}
		if err != nil {
			lastErr = err
			continue
		}
		heard = append(heard, d)
	}
	return settleVote(heard, len(marks), lastErr)
}

// detectSample runs whisper's detection on one sample. A subtitle job's detection uses the
// build it would transcribe with, down the same fallbacks (probing the oneAPI build first,
// and setting it aside for good when it fails). A background one never decides that: it
// uses the oneAPI build only once a job's probe has passed it, and when it fails there the
// sample is asked of the Vulkan/CPU build instead, without retiring the GPU build.
func (w *whisperGen) detectSample(ctx context.Context, model, sample string, background bool) (DetectedLang, error) {
	var bin string
	if background {
		bin = w.settledBin()
	} else {
		w.probeSycl(ctx, model)
		bin = w.pickBin()
	}
	run := func(b string, noGPU bool) ([]byte, error) {
		args := detectArgs(model, sample)
		if noGPU {
			args = append(args, "--no-gpu")
		}
		if b == w.sycl && w.syclDev > 0 {
			args = append(args, "-dev", strconv.Itoa(w.syclDev))
		}
		return runWhisper(ctx, b, args, nil)
	}
	out, err := run(bin, false)
	if err != nil && bin == w.sycl && ctx.Err() == nil {
		// The oneAPI build failed. A job's detection sets it aside for good; a background
		// one leaves that to the jobs and just asks the Vulkan/CPU build this once.
		if !background {
			w.disableSycl("it failed: " + tailStr(out, 300))
		}
		bin = w.bin
		out, err = run(bin, false)
	}
	if err != nil && w.noGPUFlag && ctx.Err() == nil {
		out, err = run(bin, true)
	}
	if err != nil {
		return DetectedLang{}, fmt.Errorf("whisper: %w: %s", err, tailStr(out, 300))
	}
	d, ok := parseDetectedLanguage(out)
	if !ok {
		return DetectedLang{}, fmt.Errorf("whisper reported no language: %s", tailStr(out, 200))
	}
	return d, nil
}

// settledBin is the build a background run uses: the oneAPI one only when a subtitle
// job's probe has already passed it (and nothing has set it aside since), else the
// Vulkan/CPU one. It never probes.
func (w *whisperGen) settledBin() string {
	w.backendMu.Lock()
	defer w.backendMu.Unlock()
	if w.sycl != "" && w.syclProbed && !w.syclOff {
		return w.sycl
	}
	return w.bin
}
