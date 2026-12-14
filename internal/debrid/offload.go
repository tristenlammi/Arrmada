package debrid

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/store"
	"github.com/tristenlammi/arrmada/internal/toolrun"
)

// Delete (Locally), Phase 4 of docs/roadmap/DEBRID.md: an admin frees the disk a film or
// episode uses when TorBox has the very same file cached. Its local file is swapped for a
// link at the same path, so the media server sees the same name, and the local file goes
// the way the normal delete sends it (the recycle bin when it's on).
//
// This is the only code in Arrmada that moves a local media file out of its library path
// because of TorBox, and only for an admin's explicit request, file by file. Each step is
// checked, and every failure before the delete leaves the local file exactly where and as
// it was:
//
//  1. ExactSource: the torrent the file came from is cached right now, listing a file of
//     the local file's exact size (the caller re-checks; the badge may be a day old).
//  2. The caller adds the torrent to the account or reuses it (Acquire's ownership rules)
//     and picks the file of that size.
//  3. Offload: the TorBox file is recorded so Arrmada's WebDAV lists it, a link to it is
//     made at a temp name beside the local file, and the link is waited for and probed
//     (ffprobe: the same duration, within 1%, and the same streams as the local file).
//  4. The link is swapped in with an atomic exchange, checked; the rows are recorded as
//     served from TorBox; then the local file goes through the normal delete. A failed
//     record or delete swaps the local file straight back.
//
// A journal entry is written before the swap and cleared after the delete, so a crash or
// a panic in between is put right: the local file goes back to its path (RecoverOffloads).

// KeyOffloadJournal holds the Delete (Locally) swaps in flight (JSON, no secrets).
const KeyOffloadJournal = "debrid.offload_journal"

// Errors Delete (Locally) answers with. Each leaves the local file as it was.
var (
	ErrNotOn       = errors.New("Delete (Locally) needs TorBox switched On (it's paused or off)")
	ErrNotExact    = errors.New("TorBox doesn't have this exact file cached")
	ErrNotLocal    = errors.New("the file isn't a local file at its recorded path")
	ErrProbe       = errors.New("TorBox's copy doesn't play like the local file")
	ErrLinkTimeout = errors.New("TorBox's copy didn't show up in the mount in time (is the rclone mount running?)")
)

// RowRef is one film track or episode row.
type RowRef struct {
	Kind RowKind `json:"kind"`
	ID   int64   `json:"id"`
}

// OffloadOn reports whether Delete (Locally) may run: the switch On (not Paused, not Off)
// with a key saved.
func (s *Service) OffloadOn(ctx context.Context) bool { return s.RequestsOn(ctx) }

// ExactPick is the cached torrent a local file came from, as re-checked just now.
type ExactPick struct {
	Hash string // the torrent's info hash
	Name string // the matching file's name in the cached torrent's list
	Size int64  // the local file's size, which that file matches exactly
	Path string // the local file
	// Info is the local file as the re-check saw it; the swap only goes ahead while it's
	// still that very file (OffloadRequest.Checked).
	Info fs.FileInfo
}

// ExactSource re-checks that row's local file is cached exactly, now: one of the torrents
// it came from is cached and lists a file of its exact size. It answers ErrNotExact
// otherwise, and ErrNotLocal for a row with no local file. Only while On.
func (s *Service) ExactSource(ctx context.Context, row RowRef) (ExactPick, error) {
	if !s.OffloadOn(ctx) {
		return ExactPick{}, ErrNotOn
	}
	sc, err := s.scopeOf(ctx, row)
	if err != nil {
		return ExactPick{}, err
	}
	files, err := s.gather(ctx, sc)
	if err != nil {
		return ExactPick{}, err
	}
	idx := slices.IndexFunc(files, func(f libFile) bool { return f.kind == kindOf(row.Kind) && f.id == row.ID })
	if idx < 0 {
		return ExactPick{}, ErrNotLocal
	}
	f := files[idx]
	fi, err := os.Lstat(f.path)
	if err != nil || !fi.Mode().IsRegular() {
		return ExactPick{}, ErrNotLocal
	}
	if fi.Size() != f.size || len(f.cands) == 0 {
		// The recorded size isn't the file's (it changed since), or nothing says where it
		// came from: it can't be matched.
		return ExactPick{}, ErrNotExact
	}
	hashes := make([]string, 0, len(f.cands))
	for _, c := range f.cands {
		hashes = append(hashes, c.hash)
	}
	cctx, cancel := context.WithTimeout(ctx, pickTimeout)
	defer cancel()
	cached, err := s.Provider.CheckCached(cctx, hashes)
	if err != nil {
		return ExactPick{}, fmt.Errorf("TorBox cache check: %w", err)
	}
	for _, h := range hashes {
		cd, ok := cached[h]
		if !ok {
			continue
		}
		for _, cf := range cd.Files {
			if cf.Size == f.size {
				return ExactPick{Hash: h, Name: cf.Name, Size: f.size, Path: f.path, Info: fi}, nil
			}
		}
	}
	return ExactPick{}, ErrNotExact
}

func kindOf(k RowKind) fileKind {
	switch k {
	case RowVersion:
		return kindVersion
	case RowEpisode:
		return kindEpisode
	}
	return kindMovie
}

// scopeOf is the title a row belongs to, for gather.
func (s *Service) scopeOf(ctx context.Context, row RowRef) (Scope, error) {
	var id int64
	var err error
	switch row.Kind {
	case RowMovie:
		return Scope{MovieID: row.ID}, nil
	case RowVersion:
		err = s.DB.QueryRowContext(ctx, `SELECT movie_id FROM movie_versions WHERE id = ?`, row.ID).Scan(&id)
		return Scope{MovieID: id}, notFound(err)
	case RowEpisode:
		err = s.DB.QueryRowContext(ctx, `SELECT series_id FROM episodes WHERE id = ?`, row.ID).Scan(&id)
		return Scope{SeriesID: id}, notFound(err)
	}
	return Scope{}, ErrBadLink
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// MatchFile is the file of item that a local file of size bytes is: the only listed file
// of that size, or, among several, the one whose name is want's (the cached list's name).
func MatchFile(files []File, size int64, want string) (File, bool) {
	var same []File
	for _, f := range files {
		if f.Size == size {
			same = append(same, f)
		}
	}
	switch len(same) {
	case 0:
		return File{}, false
	case 1:
		return same[0], true
	}
	for _, f := range same {
		if f.Name == want {
			return f, true
		}
	}
	return File{}, false
}

// Layout is what the probe compares: a file's duration and its streams, in order.
type Layout struct {
	Seconds float64
	Streams []string // "video:h264", "audio:aac", … (cover art left out)
	// The first video stream's frame size, and the audio tracks' language tags (commentary
	// left out; "" for an untagged track). Read for an equivalent's checks (offload_equiv.go).
	Width, Height int
	AudioLangs    []string
	Chapters      int
}

// HasVideo reports whether the layout has a real video stream.
func (l Layout) HasVideo() bool {
	return slices.ContainsFunc(l.Streams, func(s string) bool { return len(s) > 6 && s[:6] == "video:" })
}

// Same reports whether two layouts describe the same media: the same streams, and
// durations within 1% (and a second) of each other.
func (l Layout) Same(o Layout) bool {
	if !slices.Equal(l.Streams, o.Streams) || l.Seconds <= 0 || o.Seconds <= 0 {
		return false
	}
	return math.Abs(l.Seconds-o.Seconds) <= math.Max(1, 0.01*math.Max(l.Seconds, o.Seconds))
}

// FFprobeLayout reads a file's layout with ffprobe (headers only; through a link it reads
// a little of the file over the mount). It is one of the debrid code's own deliberate
// checks (Delete (Locally), the picker, the equivalents check), so it may read a mount
// path (toolrun.AllowServed); the two-minute bound keeps a stalled mount from holding it.
func FFprobeLayout(ctx context.Context, path string) (Layout, error) {
	if _, err := osexec.LookPath("ffprobe"); err != nil {
		return Layout{}, errors.New("ffprobe isn't installed")
	}
	ctx, cancel := context.WithTimeout(toolrun.AllowServed(ctx), toolrun.ProbeTimeout)
	defer cancel()
	out, err := toolrun.Command(ctx, toolrun.Normal, "ffprobe", "-v", "error", "-print_format", "json",
		"-show_format", "-show_streams", "-show_chapters", path).Output()
	if err != nil {
		return Layout{}, fmt.Errorf("ffprobe %s: %w", filepath.Base(path), err)
	}
	return ParseLayout(out)
}

// ParseLayout reads ffprobe's JSON.
func ParseLayout(b []byte) (Layout, error) {
	var o struct {
		Streams []struct {
			CodecType   string `json:"codec_type"`
			CodecName   string `json:"codec_name"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
				Comment     int `json:"comment"`
			} `json:"disposition"`
			Tags map[string]string `json:"tags"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Chapters []json.RawMessage `json:"chapters"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return Layout{}, err
	}
	var l Layout
	for _, st := range o.Streams {
		if st.Disposition.AttachedPic == 1 {
			continue
		}
		l.Streams = append(l.Streams, st.CodecType+":"+st.CodecName)
		switch {
		case st.CodecType == "video" && l.Width == 0 && l.Height == 0:
			l.Width, l.Height = st.Width, st.Height
		case st.CodecType == "audio" && st.Disposition.Comment != 1:
			lang := strings.ToLower(strings.TrimSpace(st.Tags["language"]))
			if lang == "und" {
				lang = ""
			}
			l.AudioLangs = append(l.AudioLangs, lang)
		}
	}
	l.Seconds, _ = strconv.ParseFloat(o.Format.Duration, 64)
	l.Chapters = len(o.Chapters)
	return l, nil
}

func (s *Service) probe(ctx context.Context, path string) (Layout, error) {
	if s.Probe != nil {
		return s.Probe(ctx, path)
	}
	return FFprobeLayout(ctx, path)
}

// linkWait is how long a fresh link may take to show up through the mount (rclone caches
// its folder listing for --dir-cache-time, 30 s in the setup docs), and linkPoll how often
// it's looked at meanwhile. Tests shorten both.
var (
	linkWait = 90 * time.Second
	linkPoll = 2 * time.Second
)

// SetLinkWaitForTest shortens Offload's wait for a fresh link. Tests only.
func SetLinkWaitForTest(wait, poll time.Duration) (restore func()) {
	w, p := linkWait, linkPoll
	linkWait, linkPoll = wait, poll
	return func() { linkWait, linkPoll = w, p }
}

// offloadStep, when set (tests only), runs at each step of Offload so a test can make it
// fail or panic there.
var offloadStep func(step string)

// SetOffloadStepForTest installs fn as Offload's step hook. Tests only.
func SetOffloadStepForTest(fn func(step string)) (restore func()) {
	offloadStep = fn
	return func() { offloadStep = nil }
}

func step(name string) {
	if offloadStep != nil {
		offloadStep(name)
	}
}

// OffloadRequest is one local file to swap for its TorBox copy.
type OffloadRequest struct {
	// Rows are the film track or episode rows recorded at LibraryPath (two for a double
	// episode); each must be local with its file there.
	Rows        []RowRef
	LibraryPath string
	// Item and File are the TorBox copy (Acquire's item, MatchFile's file); Reused as for
	// LinkFile: the item was already in the account and isn't Arrmada's to remove.
	Item   Item
	File   File
	Reused bool
	// RecordedSeconds is the duration the library recorded for the file (0: unknown); the
	// link's must match it too.
	RecordedSeconds int
	// Checked is the local file as the re-check saw it (ExactPick.Info): when set, the swap
	// only goes ahead while the path is still that very file (an import may have replaced
	// it with another of the same size since).
	Checked fs.FileInfo
	// Remove is the normal delete of the local file, now at aside, belonging at orig
	// (library.RemoveToBinAs with the library's bin). An error puts the file back.
	Remove func(aside, orig string) error
	// Equivalent, when set, swaps the file for another release's (offload_equiv.go): the
	// rows must read equivalent, not exact, and get that release's record.
	Equivalent *EquivalentSwap
}

// OffloadResult is a finished swap.
type OffloadResult struct {
	FileID int64  `json:"file_id"`
	Target string `json:"target"`
	Freed  int64  `json:"freed"`
	// Shared: the file had other names (a torrent client's copy, still seeding), so its
	// space isn't free until those go too.
	Shared bool `json:"shared,omitempty"`
}

// journalEntry is one swap in flight.
type journalEntry struct {
	Path   string   `json:"path"`
	Aside  string   `json:"aside"`
	Target string   `json:"target"`
	Size   int64    `json:"size"`
	FileID int64    `json:"file_id"`
	Rows   []RowRef `json:"rows"`
	At     int64    `json:"at"`
	// An equivalent's swap (offload_equiv.go): the rows' columns before the record, put
	// back when the swap is undone. NewPath is the link's library path when the new
	// release's name differs from Path: the link is then made there (Aside is its temp
	// name, beside NewPath) and the local file, set aside at OldAside beside Path, goes
	// last.
	Restore  []RowValues `json:"restore,omitempty"`
	NewPath  string      `json:"new_path,omitempty"`
	OldAside string      `json:"old_aside,omitempty"`
}

// moved reports an equivalent's swap to another library path.
func (e journalEntry) moved() bool { return e.NewPath != "" && e.NewPath != e.Path }

// offloadState is the service's in-memory side of Delete (Locally).
type offloadState struct {
	mu      sync.Mutex
	pending map[int64]int   // debrid_files rows recorded for a swap not finished yet
	running map[string]bool // library paths being swapped now (recovery leaves them alone)
	jmu     sync.Mutex      // the journal setting's read-modify-write
}

func (s *Service) markPending(id int64, on bool) {
	s.off.mu.Lock()
	defer s.off.mu.Unlock()
	if s.off.pending == nil {
		s.off.pending = map[int64]int{}
	}
	if on {
		s.off.pending[id]++
	} else if s.off.pending[id]--; s.off.pending[id] <= 0 {
		delete(s.off.pending, id)
	}
}

func (s *Service) isPending(id int64) bool {
	s.off.mu.Lock()
	defer s.off.mu.Unlock()
	return s.off.pending[id] > 0
}

func (s *Service) setRunning(p string, on bool) {
	s.off.mu.Lock()
	defer s.off.mu.Unlock()
	if s.off.running == nil {
		s.off.running = map[string]bool{}
	}
	if on {
		s.off.running[p] = true
	} else {
		delete(s.off.running, p)
	}
}

func (s *Service) isRunning(p string) bool {
	s.off.mu.Lock()
	defer s.off.mu.Unlock()
	return s.off.running[p]
}

// Offload swaps one local file for its TorBox copy (steps 3 and 4 above) and deletes the
// local file the normal way. Any failure leaves the local file where and as it was and
// returns the error; nothing it recorded is left behind.
func (s *Service) Offload(ctx context.Context, req OffloadRequest) (res OffloadResult, err error) {
	if !s.OffloadOn(ctx) {
		return res, ErrNotOn
	}
	lib := filepath.Clean(req.LibraryPath)
	if !filepath.IsAbs(lib) || len(req.Rows) == 0 || req.Remove == nil {
		return res, fmt.Errorf("%w: incomplete request", ErrBadLink)
	}
	rel, ok := davRel(req.Item.ID, req.File.Name)
	if !ok || req.File.ID == "" || req.File.Size <= 0 {
		return res, fmt.Errorf("%w: TorBox item %q file %q", ErrBadLink, req.Item.ID, req.File.Name)
	}
	roots := s.Roots(ctx)
	if debridpath.Within(lib, roots) {
		return res, fmt.Errorf("%w: the library path is inside a TorBox mount", ErrBadLink)
	}
	target := filepath.Join(roots.Arrmada, filepath.FromSlash(rel))
	if twin, ok := torboxTwin(roots.TorBox, req.Item.Name, req.File.Name, req.File.Size); ok {
		target = twin
	}
	eq := req.Equivalent
	wantState := CacheExact
	if eq != nil {
		if eq.Check == nil || eq.NewPath == "" || !filepath.IsAbs(eq.NewPath) {
			return res, fmt.Errorf("%w: incomplete request", ErrBadLink)
		}
		if np := filepath.Clean(eq.NewPath); np != lib {
			return s.offloadMoved(ctx, req, lib, np, target)
		}
		wantState = eq.state()
	}

	unlock := debridpath.Lock(lib)
	defer unlock()
	s.setRunning(lib, true)
	defer s.setRunning(lib, false)

	// The local file as it is now. It must be the size TorBox's file is.
	want, err := os.Lstat(lib)
	if err != nil || !want.Mode().IsRegular() {
		return res, fmt.Errorf("%s: %w", filepath.Base(lib), ErrNotLocal)
	}
	if req.Checked != nil && !debridpath.SameFile(want, req.Checked) {
		return res, fmt.Errorf("%s changed since it was checked: %w", filepath.Base(lib), ErrNotLocal)
	}
	if eq == nil && want.Size() != req.File.Size {
		return res, fmt.Errorf("%s is %d bytes, TorBox's file %d: %w", filepath.Base(lib), want.Size(), req.File.Size, ErrNotExact)
	}
	if err := s.rowsLocalAt(ctx, req.Rows, lib, want.Size(), wantState); err != nil {
		return res, err
	}

	// The TorBox file is recorded first (no row uses it yet; it's pending, so no sweep
	// forgets it), so Arrmada's WebDAV lists it and the link can be read.
	fileRow, err := s.recordPending(ctx, req)
	if err != nil {
		return res, err
	}
	// This swap's hold on the file is let go exactly once, however it ends: another swap
	// of the same TorBox file keeps its own.
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { s.markPending(fileRow, false) }) }
	defer release()
	forget := func() {
		release()
		s.dropFile(fileRow)
	}

	tmp, err := debridpath.MakeOffloadLink(lib, target)
	if err != nil {
		forget()
		return res, err
	}
	// Until the swap, a failure only has the temp link and the record to take back.
	pre := func(e error) (OffloadResult, error) {
		_ = debridpath.RemoveOffloadLink(tmp)
		forget()
		return OffloadResult{}, e
	}
	step("linked")
	if err := s.waitLink(ctx, tmp, req.File.Size); err != nil {
		return pre(err)
	}
	var vals []RowValues
	if eq != nil {
		if vals, err = eq.Check(ctx, lib, tmp); err != nil {
			return pre(err)
		}
	} else if err := s.compare(ctx, lib, tmp, req.RecordedSeconds); err != nil {
		return pre(err)
	}
	step("probed")

	// From here on nothing may stop half way because the caller gave up: the swap, the
	// record and the delete run to the end (or are undone) on their own context.
	ctx = context.WithoutCancel(ctx)
	entry := journalEntry{Path: lib, Aside: tmp, Target: target, Size: want.Size(), FileID: fileRow, Rows: req.Rows, At: s.now().Unix()}
	if eq != nil {
		snap, err := s.snapshotRows(ctx, req.Rows, vals)
		if err != nil {
			return pre(err)
		}
		entry.Restore = snap
	}
	if err := s.journal(ctx, &entry); err != nil {
		return pre(fmt.Errorf("write the journal: %w", err))
	}
	if err := debridpath.SwapInLink(lib, tmp, target, want); err != nil {
		// Only when the very file is back at its path is everything undone and forgotten.
		// Otherwise (a fallback rename failed part way, leaving it at a temp name) the
		// journal entry and the record stay, and the recovery puts it back, now if it can.
		if fi, lerr := os.Lstat(lib); lerr == nil && debridpath.SameFile(fi, want) {
			s.journal(ctx, nil, lib)
			return pre(err)
		}
		release()
		s.log().Error("debrid: a Delete (Locally) swap failed part way; putting the local file back", "path", lib, "err", err)
		settled, back := s.recoverLocked(ctx, entry, want)
		switch {
		case settled && back:
			return res, fmt.Errorf("%w (the local file was put back)", err)
		case settled:
			return res, fmt.Errorf("%w (another file took its path meanwhile, so the local file went the way Delete file sends it)", err)
		}
		switch found, ferr := debridpath.FindAsideChecked(lib, tmp, want.Size()); {
		case found != "":
			return res, fmt.Errorf("%w (the local file is safe beside its path and will be put back)", err)
		case ferr != nil:
			return res, fmt.Errorf("%w (the folder couldn't be read to check on the local file; nothing was deleted, and the Debrid card lists this unfinished delete)", err)
		}
		return res, fmt.Errorf("%w (the local file couldn't be found beside its path; nothing was deleted, and the Debrid card lists this unfinished delete)", err)
	}
	// The link is in place and the local file at tmp. Anything from here on that fails,
	// panics included, puts the local file back.
	swapped := true
	defer func() {
		r := recover()
		if !swapped {
			if r != nil {
				panic(r)
			}
			return
		}
		if r != nil {
			s.log().Error("debrid: Delete (Locally) failed part way; putting the local file back", "path", lib, "panic", fmt.Sprint(r))
			err = fmt.Errorf("Delete (Locally) failed part way: %v", r)
		}
		release() // let go before the undo, which forgets the file when nothing else holds it
		if uerr := s.undoSwap(ctx, entry, want); uerr != nil && !s.recovered(ctx, entry, want) {
			if fi, lerr := os.Lstat(lib); lerr == nil && debridpath.SameFile(fi, want) {
				// The file is back; only its record couldn't be put back yet.
				s.log().Error("debrid: a failed Delete (Locally) put the local file back, but its record couldn't be; the next sweep fixes it",
					"path", lib, "err", uerr)
				err = fmt.Errorf("%w (the local file is back at its path; its record is fixed on the next sweep)", err)
			} else {
				s.log().Error("debrid: couldn't put a local file back after a failed Delete (Locally); it's safe beside its path and will be put back by the next sweep",
					"path", lib, "aside", tmp, "err", uerr)
				err = fmt.Errorf("%w (the local file is safe at %s and will be put back)", err, tmp)
			}
		}
		res = OffloadResult{}
	}()
	step("swapped")
	if eq != nil {
		err = s.recordEquivRows(ctx, req.Rows, lib, lib, fileRow, want.Size(), vals, eq.state())
	} else {
		err = s.recordRows(ctx, req.Rows, lib, fileRow, want.Size())
	}
	if err != nil {
		return res, err
	}
	step("recorded")
	if err = req.Remove(tmp, lib); err != nil {
		return res, fmt.Errorf("the normal delete refused the local file: %w", err)
	}
	if fi, lerr := os.Lstat(tmp); lerr == nil && fi.Mode().IsRegular() {
		err = errors.New("the normal delete left the local file in place")
		return res, err
	}
	swapped = false
	step("deleted")
	s.journal(ctx, nil, lib)
	s.bumpDAV()
	s.log().Info("debrid: deleted a local file; it's served from TorBox now", "path", lib, "torrent_id", req.Item.ID, "bytes", want.Size())
	// A file with other names (a torrent client's copy still seeding) frees nothing until
	// those go too.
	return OffloadResult{FileID: fileRow, Target: target, Freed: want.Size(), Shared: debridpath.LinkCount(want) > 1}, nil
}

// ErrSharedFile is a file other rows record too (a double episode, two tracks) that the
// request didn't include, or one of which isn't cached exactly: the swap would change them
// all, so it's refused.
var ErrSharedFile = errors.New("another episode or track uses the same file and can't go with it")

// rowsLocalAt checks that rows are every row recording a file at lib (a double episode's
// both episodes), each local, of cache state state (exact, or equivalent for another
// release; "" for a manual pick: any) and recorded at size bytes. Paths are compared as
// stored, as recordRows does.
func (s *Service) rowsLocalAt(ctx context.Context, rows []RowRef, lib string, size int64, state string) error {
	asked := map[RowRef]bool{}
	for _, r := range rows {
		if _, _, ok := rowTable(r.Kind); !ok {
			return ErrBadLink
		}
		asked[r] = true
	}
	found := 0
	for _, k := range []RowKind{RowMovie, RowVersion, RowEpisode} {
		table, col, _ := rowTable(k)
		q, err := s.DB.QueryContext(ctx, `SELECT id, source, has_file, cache_state, `+sizeExpr(k)+` FROM `+table+` WHERE `+col+` = ?`, lib)
		if err != nil {
			return err
		}
		for q.Next() {
			var id, recorded int64
			var source, cs string
			var has int
			if err := q.Scan(&id, &source, &has, &cs, &recorded); err != nil {
				q.Close()
				return err
			}
			r := RowRef{Kind: k, ID: id}
			switch {
			case !asked[r]:
				q.Close()
				return fmt.Errorf("%s: %w", filepath.Base(lib), ErrSharedFile)
			case source != "local" || has != 1 || recorded != size:
				q.Close()
				return fmt.Errorf("%s: %w", filepath.Base(lib), ErrNotLocal)
			case state == "":
				// A manual pick: the admin chose the release, whatever the indicator says.
			case cs != state && state == CacheExact:
				q.Close()
				return fmt.Errorf("%s: %w", filepath.Base(lib), ErrNotExact)
			case cs != state:
				q.Close()
				return fmt.Errorf("%s: %w", filepath.Base(lib), ErrNoEquivalent)
			}
			found++
		}
		q.Close()
	}
	if found != len(asked) {
		return fmt.Errorf("%s: %w", filepath.Base(lib), ErrNotLocal)
	}
	return nil
}

// sizeExpr is a row's recorded file size (a film's default track keeps it in media_json).
func sizeExpr(k RowKind) string {
	if k == RowMovie {
		return `COALESCE(CASE WHEN json_valid(media_json) THEN json_extract(media_json, '$.size_bytes') END, 0)`
	}
	return `size_bytes`
}

func rowTable(k RowKind) (table, col string, ok bool) {
	switch k {
	case RowMovie:
		return "movies", "movie_file_path", true
	case RowVersion:
		return "movie_versions", "file_path", true
	case RowEpisode:
		return "episodes", "file_path", true
	}
	return "", "", false
}

// recordPending records the item and file rows, marked pending.
func (s *Service) recordPending(ctx context.Context, req OffloadRequest) (int64, error) {
	var fileRow int64
	err := func() error {
		s.cleanupMu.Lock()
		defer s.cleanupMu.Unlock()
		return store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
			var err error
			fileRow, err = recordItemFile(ctx, tx, LinkRequest{Item: req.Item, File: req.File, Reused: req.Reused}, s.now().Unix())
			return err
		})
	}()
	if err != nil {
		return 0, err
	}
	s.markPending(fileRow, true)
	s.bumpDAV()
	return fileRow, nil
}

// dropFile forgets a file a swap recorded and didn't use (its item is removed once unused,
// and only when Arrmada added it).
func (s *Service) dropFile(id int64) {
	ctx, cancel := bookkeeping()
	defer cancel()
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	if err := s.dropUnusedFileLocked(ctx, id); err != nil {
		s.log().Warn("debrid: couldn't forget an unused TorBox file", "err", err)
	}
	s.bumpDAV()
}

// recordRows marks the rows served by fileRow, each only while it's still local at lib with
// size bytes recorded.
func (s *Service) recordRows(ctx context.Context, rows []RowRef, lib string, fileRow, size int64) error {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	return store.WithTx(ctx, s.DB, func(tx *sql.Tx) error {
		for _, r := range rows {
			table, col, _ := rowTable(r.Kind)
			up, err := tx.ExecContext(ctx, `UPDATE `+table+` SET source = 'debrid', debrid_file_id = ? WHERE id = ? AND source = 'local' AND has_file = 1 AND `+col+` = ? AND `+sizeExpr(r.Kind)+` = ?`,
				fileRow, r.ID, lib, size)
			if err != nil {
				return err
			}
			if n, _ := up.RowsAffected(); n != 1 {
				return fmt.Errorf("%s changed meanwhile: %w", filepath.Base(lib), ErrNotLocal)
			}
		}
		return nil
	})
}

// waitLink waits for the link at tmp to resolve to a file of size bytes.
func (s *Service) waitLink(ctx context.Context, tmp string, size int64) error {
	deadline := time.Now().Add(linkWait)
	for {
		if fi, err := os.Stat(tmp); err == nil && fi.Mode().IsRegular() && fi.Size() == size {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrLinkTimeout
		}
		t := time.NewTimer(linkPoll)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// compare probes the local file and the link: they must be the same media, with a video
// stream, and the link's duration must match the recorded one when there is one.
func (s *Service) compare(ctx context.Context, local, link string, recorded int) error {
	a, err := s.probe(ctx, local)
	if err != nil {
		return fmt.Errorf("%w: the local file can't be read (%v)", ErrProbe, err)
	}
	b, err := s.probe(ctx, link)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProbe, err)
	}
	if !a.HasVideo() || !a.Same(b) {
		return fmt.Errorf("%w: %.0fs %v here, %.0fs %v on TorBox", ErrProbe, a.Seconds, a.Streams, b.Seconds, b.Streams)
	}
	if recorded > 0 && !(Layout{Seconds: float64(recorded), Streams: b.Streams}).Same(b) {
		return fmt.Errorf("%w: %.0fs on TorBox, %ds recorded", ErrProbe, b.Seconds, recorded)
	}
	return nil
}

// undoSwap puts the local file back over the link and the rows back to local, forgetting
// the TorBox file. The journal entry is cleared only once the file is back.
func (s *Service) undoSwap(ctx context.Context, e journalEntry, want fs.FileInfo) error {
	if err := debridpath.SwapBack(e.Path, e.Aside, e.Target, e.Size, want); err != nil {
		return err
	}
	if err := s.unrecord(ctx, e); err != nil {
		return err // the journal entry stays: the recovery puts the record back
	}
	s.journal(ctx, nil, e.Path)
	return nil
}

// unrecord makes the rows local again (only those still served by the swap's file) and
// forgets that file. An equivalent's rows get their old record back (e.Restore). A row it
// couldn't put back answers an error, and the file isn't forgotten then (a row may still
// use it).
func (s *Service) unrecord(ctx context.Context, e journalEntry) error {
	var err error
	func() {
		s.cleanupMu.Lock()
		defer s.cleanupMu.Unlock()
		if len(e.Restore) > 0 {
			err = s.restoreRowsLocked(ctx, e)
			return
		}
		for _, r := range e.Rows {
			table, _, ok := rowTable(r.Kind)
			if !ok {
				continue
			}
			if _, uerr := s.DB.ExecContext(ctx, `UPDATE `+table+` SET source = 'local', debrid_file_id = 0 WHERE id = ? AND source = 'debrid' AND debrid_file_id = ?`, r.ID, e.FileID); uerr != nil {
				s.log().Warn("debrid: couldn't put a row back to local", "path", e.Path, "err", uerr)
				err = uerr
			}
		}
	}()
	if err != nil {
		return err
	}
	s.dropFile(e.FileID)
	return nil
}

// journal adds e (when not nil) or removes the entries for paths.
func (s *Service) journal(ctx context.Context, e *journalEntry, paths ...string) error {
	s.off.jmu.Lock()
	defer s.off.jmu.Unlock()
	m := s.journalRead(ctx)
	if e != nil {
		m[e.Path] = *e
	}
	for _, p := range paths {
		delete(m, p)
	}
	raw := ""
	if len(m) > 0 {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	err := s.Settings.Set(ctx, KeyOffloadJournal, raw)
	if err != nil {
		s.log().Warn("debrid: couldn't write the Delete (Locally) journal", "err", err)
	}
	return err
}

func (s *Service) journalRead(ctx context.Context) map[string]journalEntry {
	m := map[string]journalEntry{}
	if raw := s.Settings.Get(ctx, KeyOffloadJournal, ""); raw != "" {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	return m
}

// RecoverOffloads puts right any Delete (Locally) a crash interrupted between the swap
// and the delete: the local file goes back to its path and its rows back to local. A link
// made but never swapped in is removed. Swaps running now are left alone. It runs at
// start and with every repoint sweep, while On or Paused.
func (s *Service) RecoverOffloads(ctx context.Context) {
	if !s.Active(ctx) || s.Settings == nil {
		return
	}
	for p, e := range s.journalRead(ctx) {
		if s.isRunning(p) {
			continue
		}
		s.recoverOne(ctx, e)
	}
}

func (s *Service) recoverOne(ctx context.Context, e journalEntry) {
	if e.moved() {
		unlock := lockPair(e.Path, e.NewPath)
		defer unlock()
		if s.isRunning(e.Path) {
			return
		}
		s.recoverMovedLocked(ctx, e)
		return
	}
	unlock := debridpath.Lock(e.Path)
	defer unlock()
	if s.isRunning(e.Path) {
		return
	}
	s.recoverLocked(ctx, e, nil)
}

// recovered is recoverLocked's "settled".
func (s *Service) recovered(ctx context.Context, e journalEntry, want fs.FileInfo) bool {
	settled, _ := s.recoverLocked(ctx, e, want)
	return settled
}

// recoverLocked puts right one interrupted swap; the caller holds Lock(e.Path). want is
// the original file as Delete (Locally) checked it, when the swap is still in hand (nil at
// start-up recovery: then the size recorded in the journal stands for it). It reports
// whether the entry is settled (and cleared; false leaves it for the next sweep), and
// whether the original local file is at its path now (back). "Put back" is only ever said
// with back true.
func (s *Service) recoverLocked(ctx context.Context, e journalEntry, want fs.FileInfo) (settled, back bool) {
	// Only an entry naming one of our temp names beside its path is acted on.
	if e.Path == "" || !filepath.IsAbs(e.Path) || filepath.Dir(e.Aside) != filepath.Dir(e.Path) || !debridpath.IsAsideName(filepath.Base(e.Aside)) {
		s.log().Warn("debrid: ignored a Delete (Locally) journal entry that doesn't name its own temp file", "path", e.Path)
		s.journal(ctx, nil, e.Path)
		return true, false
	}
	li, lerr := os.Lstat(e.Path)
	pathFile := lerr == nil && li.Mode().IsRegular()
	// The original set aside, at the swap's temp name or a fallback exchange's: looked for
	// first, so a file that took the path while the original sits beside it is never taken
	// for the original.
	local, ferr := debridpath.FindAsideChecked(e.Path, e.Aside, e.Size)
	if ferr != nil {
		// Couldn't look: never settled on a guess. The next sweep looks again.
		s.noteStuck(e.Path, ferr)
		return false, false
	}
	original := pathFile && li.Size() == e.Size && (want == nil || debridpath.SameFile(li, want))
	// The link made but never swapped in, and the original still at its path: only the
	// link goes.
	if fi, err := os.Lstat(e.Aside); err == nil && fi.Mode()&fs.ModeSymlink != 0 && local == "" && original {
		_ = debridpath.RemoveOffloadLink(e.Aside)
		return s.settle(ctx, e), true
	}
	if local == "" {
		if pathFile && !original {
			// A file that isn't the original is at the path and the original is nowhere
			// beside it: nothing is put back or deleted; the entry stays for a look later
			// (an exchange may still be finishing). The admin may forget it on the card.
			s.log().Error("debrid: an interrupted Delete (Locally) left another file at its path and the original can't be found beside it; leaving both as they are",
				"path", e.Path)
			s.noteStuck(e.Path, errOriginalNotFound)
			return false, false
		}
		_ = debridpath.RemoveOffloadLink(e.Aside)
		if original {
			// The original is back at its path (a swap back whose record didn't follow):
			// the rows are put back too.
			return s.settle(ctx, e), true
		}
		// The delete finished (the rows were recorded before it): nothing to put back.
		s.journal(ctx, nil, e.Path)
		return true, false
	}
	lf, err := os.Lstat(local)
	if err != nil {
		return false, false
	}
	switch {
	case pathFile && os.SameFile(li, lf):
		// A swap back on a filesystem without atomic renames stopped after linking the file
		// back to its path: both names are the same file, and the extra name goes.
		if err := os.Remove(local); err != nil {
			return false, false
		}
		_ = debridpath.RemoveOffloadLink(e.Aside)
		s.log().Warn("debrid: finished putting back a local file an interrupted Delete (Locally) left", "path", e.Path)
		return s.settle(ctx, e), true
	case pathFile:
		// Another file took the path meanwhile (an import). The admin asked for the file set
		// aside to be deleted: it goes the normal way (the recycle bin), never over anything.
		if s.RemoveLocal == nil {
			s.log().Error("debrid: an interrupted Delete (Locally) left a local file beside its path, and another file is at the path now; it stays",
				"path", e.Path, "file", local)
			s.noteStuck(e.Path, errors.New("the local file set aside is beside its path, and another file is at the path now"))
			return false, false
		}
		if err := s.RemoveLocal(local, e.Path); err != nil {
			s.log().Error("debrid: an interrupted Delete (Locally) left a local file beside its path; the normal delete refused it", "path", e.Path, "file", local, "err", err)
			s.noteStuck(e.Path, fmt.Errorf("the local file set aside (%s) couldn't go to the recycle bin: %w", filepath.Base(local), err))
			return false, false
		}
		_ = debridpath.RemoveOffloadLink(e.Aside)
		s.log().Warn("debrid: another file is at the path now, so the file an interrupted Delete (Locally) set aside went the normal way (as asked)", "path", e.Path)
		return s.settle(ctx, e), false
	}
	if err := debridpath.PutBack(e.Path, local, e.Size); err != nil {
		s.log().Error("debrid: an interrupted Delete (Locally) left a local file beside its path, and it couldn't be put back",
			"path", e.Path, "file", local, "err", err)
		s.noteStuck(e.Path, fmt.Errorf("the local file is safe at %s but couldn't be put back: %w", filepath.Base(local), err))
		return false, false // the entry stays; the next sweep tries again
	}
	_ = debridpath.RemoveOffloadLink(e.Aside)
	s.log().Warn("debrid: put back a local file an interrupted Delete (Locally) left aside", "path", e.Path)
	return s.settle(ctx, e), true
}

// offloadsPending reports whether an interrupted Delete (Locally) is still recorded (a
// local file may sit beside its path under a temp name). Turning off waits for none.
func (s *Service) offloadsPending(ctx context.Context) bool {
	return s.Settings != nil && len(s.journalRead(ctx)) > 0
}

// settle sets an interrupted swap's rows back to local and clears its entry. A record it
// can't put back keeps the entry (the next sweep tries again): it reports whether it
// settled.
func (s *Service) settle(ctx context.Context, e journalEntry) bool {
	if err := s.unrecord(ctx, e); err != nil {
		s.noteStuck(e.Path, fmt.Errorf("the record couldn't be put back: %w", err))
		return false
	}
	if err := s.journal(ctx, nil, e.Path); err != nil {
		return false
	}
	s.noteStuck(e.Path, nil)
	return true
}

// errOriginalNotFound is an unfinished Delete (Locally) whose original file can't be
// found beside its path, with another file at the path.
var errOriginalNotFound = errors.New("the original file can't be found beside its path, and another file is at the path; nothing was changed")

// ErrNotForgettable is a request to forget an unfinished Delete (Locally) that can still
// settle (its original is beside the path, or at it).
var ErrNotForgettable = errors.New("that unfinished delete can still be put right (its file was found); Arrmada finishes it by itself")

// UnfinishedDeletes is the Delete (Locally)s still recorded as unfinished, with the last
// error and whether the admin may forget one. Only while On or Paused.
func (s *Service) UnfinishedDeletes(ctx context.Context) []UnfinishedDelete {
	if !s.Active(ctx) || s.Settings == nil {
		return nil
	}
	var out []UnfinishedDelete
	for p, e := range s.journalRead(ctx) {
		if s.isRunning(p) {
			continue
		}
		out = append(out, UnfinishedDelete{Path: p, Error: s.stuckErr(p), Forgettable: forgettable(e)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// forgettable reports whether an unfinished Delete (Locally) can't settle by itself: the
// original is nowhere beside its path, and the file at the path isn't it.
func forgettable(e journalEntry) bool {
	aside := e.Aside
	if e.moved() {
		aside = e.OldAside // where a moved swap sets the original aside
	}
	if found, err := debridpath.FindAsideChecked(e.Path, aside, e.Size); err != nil || found != "" {
		return false // the original is there, or it can't be told: not forgettable
	}
	li, err := os.Lstat(e.Path)
	return err == nil && li.Mode().IsRegular() && li.Size() != e.Size
}

// ForgetUnfinishedDelete clears the journal entry of an unfinished Delete (Locally) that
// can't settle by itself (forgettable), at the admin's word. It never touches a file: the
// file at the path stays, and the original, wherever it is, is out of Arrmada's hands.
func (s *Service) ForgetUnfinishedDelete(ctx context.Context, path string) error {
	if !s.Active(ctx) {
		return ErrOff
	}
	unlock := debridpath.Lock(path)
	defer unlock()
	e, ok := s.journalRead(ctx)[path]
	if !ok || s.isRunning(path) {
		return ErrNotFound
	}
	if !forgettable(e) {
		return ErrNotForgettable
	}
	if err := s.journal(ctx, nil, path); err != nil {
		return err
	}
	s.noteStuck(path, nil)
	s.log().Warn("debrid: the admin forgot an unfinished Delete (Locally); no file was touched", "path", path)
	return nil
}
