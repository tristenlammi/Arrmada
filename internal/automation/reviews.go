package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
	"github.com/tristenlammi/arrmada/internal/extract"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/parser"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/series"
)

// ErrDownloadGone means the review's files are no longer on disk. Distinguished from a
// real failure so the API can answer with "this download is gone" rather than a 500.
var ErrDownloadGone = errors.New("the download is no longer on disk — it was removed or cleaned up since this was held for review")

// ErrNothingToImport means the download held nothing this show could place. The request
// was fine and so is the server, so it must not answer 500 — the user needs to know it's
// the file's naming, not a fault to report.
var ErrNothingToImport = errors.New("nothing in this download could be imported")

// ErrWrongTargetKind means the item picked to import into is a different kind of thing
// from the download (a movie id sent for a book review). Ids are only unique per table,
// so without this check a movie's id filed the audiobook under whichever book happened
// to share that number.
var ErrWrongTargetKind = errors.New("that isn't the right kind of library item for this download")

// ErrNeedsTarget means the review isn't tied to any library item and no target was
// given, so there is nowhere to import it. Unmatched book and music reviews carry id 0,
// and "Import anyway" on one used to look up item 0 and answer 500.
var ErrNeedsTarget = errors.New("this download isn't tied to a library item — choose one")

// ErrModuleOff means the review belongs to a module that isn't running, so nothing of
// its kind can be listed or imported into.
var ErrModuleOff = errors.New("that module is turned off")

// ErrReviewNotFound means the review id doesn't exist (another tab already resolved and
// it was cleaned up, or a stale link).
var ErrReviewNotFound = errors.New("review not found")

// reviewKindLabel is what the user calls each kind of library item, for messages.
var reviewKindLabel = map[string]string{"series": "show", "movie": "movie", "book": "book", "music": "album"}

// reviewModuleLabel names the module a review kind belongs to, for "turn on X" messages.
var reviewModuleLabel = map[string]string{"series": "Series", "movie": "Movies", "book": "Books", "music": "Music"}

// ReviewTarget is one library item a held download could be imported into, shaped for
// the reassign picker: one list type for every media kind.
type ReviewTarget struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	Year      int    `json:"year,omitempty"`
	Subtitle  string `json:"subtitle,omitempty"` // author for books, artist for albums
	PosterURL string `json:"poster_url,omitempty"`
}

// reviewTargetCap bounds the picker list. The filter narrows it; nobody scrolls 2,000 rows.
const reviewTargetCap = 200

// moduleOffError is ErrModuleOff with the module named, so the message tells the user
// what to switch on rather than just that something is off.
type moduleOffError struct{ module string }

func (e moduleOffError) Error() string   { return "Turn on " + e.module + " to import this" }
func (e moduleOffError) Is(t error) bool { return t == ErrModuleOff }

// needsTargetError is ErrNeedsTarget naming the kind of item to choose.
type needsTargetError struct{ kind string }

func (e needsTargetError) Error() string {
	return "this download isn't tied to a library " + e.kind + " — choose one"
}
func (e needsTargetError) Is(t error) bool { return t == ErrNeedsTarget }

// kindLabel is reviewKindLabel with a fallback for a kind it doesn't know.
func kindLabel(kind string) string {
	if l, ok := reviewKindLabel[kind]; ok {
		return l
	}
	return kind
}

// Review is a finished download held back from import because its content doesn't
// match what it was grabbed for (e.g. a "Below Deck Mediterranean" pack grabbed
// for "Below Deck"). The admin resolves it: reject, import anyway, import into a
// different library item, or dismiss.
type Review struct {
	ID            int64  `json:"id"`
	Hash          string `json:"hash"`
	Name          string `json:"name"`
	ContentPath   string `json:"content_path"`
	MediaType     string `json:"media_type"` // series | movie | book | music
	ExpectedID    int64  `json:"expected_id"`
	ExpectedTitle string `json:"expected_title"`
	ParsedTitle   string `json:"parsed_title"`
	Reason        string `json:"reason"`
	// ReasonCode is which kind of problem held it (Reason* below); the Review page offers
	// only the actions that can work for it.
	ReasonCode string `json:"reason_code"`
	SizeBytes  int64  `json:"size_bytes"`
	Indexer    string `json:"indexer"`
	CreatedAt  string `json:"created_at"`
	// Match is the music matcher's explanation (music.MatchReport as JSON): the
	// candidates it weighed and each one's per-field breakdown. Absent otherwise.
	Match json.RawMessage `json:"match,omitempty"`
	// Source is "library_scan" for a folder the music library scan couldn't place (MUS-37):
	// already in the library, so it is matched where it is and never rejected.
	Source string `json:"source,omitempty"`

	status string // pending | resolved; read by getReview only
}

// ReviewSourceLibraryScan marks a review the library scan wrote.
const ReviewSourceLibraryScan = "library_scan"

// Why a download was held for review.
const (
	// ReasonMismatch: grabbed for one title, but the content looks like another.
	ReasonMismatch = "mismatch"
	// ReasonUnmatched: tied to no library item — it matches nothing, or what it was
	// grabbed for has been deleted.
	ReasonUnmatched = "unmatched"
	// ReasonNumbering: the right show, but no file's episode numbering could be read.
	ReasonNumbering = "numbering"
	// ReasonTitleConflict: the right show, but its files' episode titles and numbers
	// disagree, so placing it would put a file on the wrong episode (titleConflict).
	// Offers the same Map files… as ReasonNumbering.
	ReasonTitleConflict = "title_conflict"
	// ReasonSameName: grabbed for a show another library show shares its name with, and
	// the release doesn't say which of them it is (#81). Offers what ReasonMismatch does;
	// importing it confirms the show, not the quality, so the import gate still applies.
	ReasonSameName = "same_name"
	// ReasonImportFailed: the import itself keeps failing (a folder it can't write, a full disk).
	ReasonImportFailed = "import_failed"
	// ReasonNoMedia: nothing importable inside — still archived, or unreadable.
	ReasonNoMedia = "no_media"
	// ReasonReplaceCheck: grabbed to replace a film's file with a smaller one ("Find a
	// smaller release"), but the download isn't what its name said in a way that matters —
	// another resolution, no HDR, another length (smaller.go). The file there is untouched.
	ReasonReplaceCheck = "replace_check"
)

const reviewCols = `id, hash, name, content_path, media_type, expected_id, expected_title, parsed_title, reason, reason_code, size_bytes, indexer, created_at, status, match_json`

func scanReview(row interface{ Scan(...any) error }) (Review, error) {
	var r Review
	var match string
	err := row.Scan(&r.ID, &r.Hash, &r.Name, &r.ContentPath, &r.MediaType, &r.ExpectedID, &r.ExpectedTitle,
		&r.ParsedTitle, &r.Reason, &r.ReasonCode, &r.SizeBytes, &r.Indexer, &r.CreatedAt, &r.status, &match)
	if match != "" && json.Valid([]byte(match)) {
		r.Match = json.RawMessage(match)
	}
	if r.ReasonCode == "" { // a row written by a build without codes, after 0133 ran
		r.ReasonCode = defaultReasonCode(r)
	}
	if IsLibraryScanReview(r) {
		r.Source = ReviewSourceLibraryScan
	}
	return r, err
}

// defaultReasonCode is the code for a review whose caller named none.
func defaultReasonCode(r Review) string {
	if r.ExpectedID <= 0 {
		return ReasonUnmatched
	}
	return ReasonMismatch
}

// hasReview reports whether a download hash has a PENDING review — the import loop
// must leave it alone while a human decision is outstanding.
//
// Resolved rows deliberately don't count anymore. They used to, which meant a
// DISMISSED review held its download in limbo forever: the sweep re-held it every
// 30 seconds, it never imported, and seed cleanup never removed it. Each resolution
// path now leaves the download unambiguous instead — ImportReview and DismissReview
// record the hash as handled, RejectReview removes the download outright.
func (c *Coordinator) hasReview(ctx context.Context, hash string) bool {
	if hash == "" {
		return false
	}
	var n int
	_ = c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM import_reviews WHERE hash = ? AND status = 'pending'`, hash).Scan(&n)
	return n > 0
}

// lastReviewDismissed reports whether the latest review of this download for this show was
// dismissed and nothing has happened to it since: the user took it over, so the import
// sweep leaves it alone.
//
// A grab made after the dismissal ends it. Dismiss moves the download's grabs to
// 'dismissed', so while the dismissal stands the newest grab of the hash says so; a re-grab
// by hand adds a newer one, which is imported, held or still downloading — and an import
// writes no review, so the dismissal would otherwise read as the last word for good and
// stop that import's gaps ever being filled. Grabs, not timestamps, order the two: both
// are stamped to the second, and a re-grab often lands within it.
func (c *Coordinator) lastReviewDismissed(ctx context.Context, hash string, seriesID int64) bool {
	if hash == "" {
		return false
	}
	var resolution sql.NullString
	err := c.db.QueryRowContext(ctx,
		`SELECT resolution FROM import_reviews WHERE hash = ? AND media_type = 'series' AND expected_id = ?
		 ORDER BY id DESC LIMIT 1`, hash, seriesID).Scan(&resolution)
	if err != nil || resolution.String != ResolutionDismissed {
		return false
	}
	var newest string
	err = c.db.QueryRowContext(ctx,
		`SELECT status FROM grabs WHERE media_type = 'series' AND info_hash != '' AND lower(info_hash) = lower(?)
		 ORDER BY id DESC LIMIT 1`, hash).Scan(&newest)
	if errors.Is(err, sql.ErrNoRows) {
		return true // never grabbed by Arrmada: only the review speaks for it
	}
	return err == nil && newest == grabStatusDismissed
}

// How a review was settled, recorded on import_reviews.resolution.
const (
	ResolutionImported  = "imported"  // imported into the item it was grabbed for, or another
	ResolutionDismissed = "dismissed" // left for the user to handle; files kept
	ResolutionRejected  = "rejected"  // removed with its files and blocklisted
	ResolutionRemoved   = "removed"   // the download was removed from the client
	// ResolutionKept: Import anyway on a same-name hold (#81), and the quality gate kept
	// every file already there — the release isn't better than any of them.
	ResolutionKept = "kept_existing"
)

// KeptExistingMessage is what Import anyway says when it kept the files already there.
const KeptExistingMessage = "Kept the existing file — this release isn't better"

// keptExistingError: importContentInto placed nothing because the import gate judged every
// file it could match no better than what's there (a same-name hold's Import anyway).
// Unmatched counts the files it couldn't match to an episode, left in the download.
type keptExistingError struct{ Unmatched int }

func (e keptExistingError) Error() string { return KeptExistingText(e.Unmatched) }

// KeptExistingText is Import anyway's message when it kept the files already there, naming
// the files it couldn't match.
func KeptExistingText(unmatched int) string {
	if unmatched == 0 {
		return KeptExistingMessage
	}
	return fmt.Sprintf("%s; %d file%s couldn't be matched and %s left in the download",
		KeptExistingMessage, unmatched, plural(unmatched), map[bool]string{true: "was", false: "were"}[unmatched == 1])
}

// ReviewImportOutcome is what an ImportReview came to beyond succeeding: KeptExisting when
// nothing replaced the files already there (ResolutionKept), Unmatched the files it couldn't
// match to an episode.
type ReviewImportOutcome struct {
	KeptExisting bool
	Unmatched    int
}

type reviewOutcomeKey struct{}

// WithReviewImportOutcome collects what an ImportReview under the returned ctx came to.
func WithReviewImportOutcome(ctx context.Context) (context.Context, *ReviewImportOutcome) {
	o := &ReviewImportOutcome{}
	return context.WithValue(ctx, reviewOutcomeKey{}, o), o
}

func (c *Coordinator) addReview(ctx context.Context, r Review) {
	if c.hasReview(ctx, r.Hash) {
		return
	}
	if r.ReasonCode == "" {
		r.ReasonCode = defaultReasonCode(r)
	}
	res, err := c.db.ExecContext(ctx,
		`INSERT INTO import_reviews (hash, name, content_path, media_type, expected_id, expected_title, parsed_title, reason, reason_code, size_bytes, indexer, match_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Hash, r.Name, r.ContentPath, r.MediaType, r.ExpectedID, r.ExpectedTitle, r.ParsedTitle, r.Reason, r.ReasonCode, r.SizeBytes, r.Indexer, string(r.Match))
	if err != nil {
		c.log.Warn("review: record failed", "name", r.Name, "err", err)
		return
	}
	id, _ := res.LastInsertId()
	c.noteImportError(ctx, r.Hash, r.Reason)
	// The grab is no longer downloading, and not imported either: 'held' keeps the release
	// from being grabbed again while the review is pending, and keeps seed cleanup off it.
	c.setGrabStatusByHash(ctx, r.Hash, r.Name, r.MediaType, grabStatusHeld)
	c.log.Info("import held for review", "name", r.Name, "reason", r.Reason, "reason_code", r.ReasonCode)
	c.reviewsChanged()
	if c.bus != nil {
		// Enough for an open Review page to refresh and for an alert to say what's held and
		// why, without another read.
		c.bus.Publish("import.held", map[string]any{
			"id": id, "kind": r.MediaType, "expected_id": r.ExpectedID, "expected_title": r.ExpectedTitle,
			"reason_code": r.ReasonCode, "reason": r.Reason, "name": r.Name,
		})
	}
}

// ListReviews returns the pending review items, newest first.
func (c *Coordinator) ListReviews(ctx context.Context) ([]Review, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT `+reviewCols+` FROM import_reviews WHERE status = 'pending' ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Review
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetReview returns one review, pending or not.
func (c *Coordinator) GetReview(ctx context.Context, id int64) (Review, error) {
	return c.getReview(ctx, id)
}

func (c *Coordinator) getReview(ctx context.Context, id int64) (Review, error) {
	r, err := scanReview(c.db.QueryRowContext(ctx, `SELECT `+reviewCols+` FROM import_reviews WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrReviewNotFound
	}
	return r, err
}

// pendingReview is getReview for an action: a review someone already settled (another
// tab, a bulk action, the download removed meanwhile) is gone as far as acting on it goes.
// Acting twice used to run the second decision over the first — rejecting, say, a
// download that had just been imported, which deleted its files.
func (c *Coordinator) pendingReview(ctx context.Context, id int64) (Review, error) {
	r, err := c.getReview(ctx, id)
	if err == nil && r.status != "pending" {
		return r, ErrReviewNotFound
	}
	return r, err
}

// resolveReview settles a review and records how.
func (c *Coordinator) resolveReview(ctx context.Context, id int64, resolution string) error {
	_, err := c.db.ExecContext(ctx,
		`UPDATE import_reviews SET status = 'resolved', resolution = ?, resolved_at = CURRENT_TIMESTAMP WHERE id = ?`,
		resolution, id)
	if err == nil {
		c.reviewsChanged()
	}
	return err
}

// reviewEvent puts a line in the history of a review's library item. A review tied to
// no item has nowhere to write it.
func (c *Coordinator) reviewEvent(ctx context.Context, kind string, id int64, event, detail string) {
	if id <= 0 {
		return
	}
	c.addMediaEvent(ctx, &grab{MediaType: kind, MovieID: id}, event, detail)
}

// grabbedMediaFor finds the media a finished download was grabbed for, by name only.
// Prefer grabbedMediaForHash wherever the torrent hash is available — names are the
// unreliable key (see matchGrab).
func (c *Coordinator) grabbedMediaFor(ctx context.Context, name, mediaType string) (id int64, indexer string, ok bool) {
	return c.grabbedMediaForHash(ctx, "", name, mediaType)
}

// grabbedMediaForHash finds the media a finished download was grabbed for: info hash
// first (the torrent's real identity), then the normalized name, with the extension
// stripped like matchGrab does — a single-file torrent is "<release>.mkv" while the
// grab records "<release>", and the raw normTitle comparison used here silently never
// matched those, letting wrong-movie content sail past the review gate.
func (c *Coordinator) grabbedMediaForHash(ctx context.Context, hash, name, mediaType string) (id int64, indexer string, ok bool) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT movie_id, title, indexer, info_hash FROM grabs WHERE media_type = ? ORDER BY id DESC LIMIT 1000`, mediaType)
	if err != nil {
		return 0, "", false
	}
	defer rows.Close()
	wantHash := strings.ToLower(hash)
	target := normRelease(name)
	var nameID int64
	var nameIdx string
	var nameHit bool
	for rows.Next() {
		var mid int64
		var title, idx, ihash string
		if rows.Scan(&mid, &title, &idx, &ihash) != nil {
			continue
		}
		if wantHash != "" && ihash != "" && strings.ToLower(ihash) == wantHash {
			return mid, idx, true // exact identity — no better answer exists
		}
		if !nameHit && normRelease(title) == target {
			nameID, nameIdx, nameHit = mid, idx, true
		}
	}
	return nameID, nameIdx, nameHit
}

// grabIndex is grabbedMediaForHash for a sweep that looks up many downloads: the recent
// grabs are read once, and each lookup gives the same answer the per-download query would
// (the info hash first, then the newest grab with the same normalized name). When the read
// fails, each lookup falls back to its own query.
func (c *Coordinator) grabIndex(ctx context.Context, mediaType string) func(hash, name string) (int64, string, bool) {
	type hit struct {
		id  int64
		idx string
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT movie_id, title, indexer, info_hash FROM grabs WHERE media_type = ? ORDER BY id DESC LIMIT 1000`, mediaType)
	if err != nil {
		return func(hash, name string) (int64, string, bool) {
			return c.grabbedMediaForHash(ctx, hash, name, mediaType)
		}
	}
	defer rows.Close()
	byHash, byName := map[string]hit{}, map[string]hit{}
	for rows.Next() {
		var mid int64
		var title, idx, ihash string
		if rows.Scan(&mid, &title, &idx, &ihash) != nil {
			continue
		}
		if h := strings.ToLower(ihash); h != "" {
			if _, seen := byHash[h]; !seen {
				byHash[h] = hit{mid, idx}
			}
		}
		if n := normRelease(title); n != "" {
			if _, seen := byName[n]; !seen {
				byName[n] = hit{mid, idx}
			}
		}
	}
	return func(hash, name string) (int64, string, bool) {
		if h := strings.ToLower(hash); h != "" {
			if g, ok := byHash[h]; ok {
				return g.id, g.idx, true
			}
		}
		if g, ok := byName[normRelease(name)]; ok {
			return g.id, g.idx, true
		}
		return 0, "", false
	}
}

// HoldMovieImport is the import gate for the generic movie importer: it holds a
// finished movie download for review when it was grabbed for one movie but its
// content parses to a different one, or when it was grabbed to replace a file with a
// smaller one and isn't what its name said (smaller.go). Returns (reason, hold).
func (c *Coordinator) HoldMovieImport(ctx context.Context, hash, name, contentPath string) (string, bool) {
	if reason, hold := c.holdMovieImportByTitle(ctx, hash, name, contentPath); hold {
		return reason, hold
	}
	return c.holdSmallerMismatch(ctx, hash, name, contentPath)
}

// holdMovieImportByTitle is HoldMovieImport's title check.
func (c *Coordinator) holdMovieImportByTitle(ctx context.Context, hash, name, contentPath string) (string, bool) {
	if c.movies == nil {
		return "", false
	}
	if c.hasReview(ctx, hash) {
		return "held for review", true // a pending review — never auto-import
	}
	if c.hashAlreadyImported(ctx, hash) {
		return "", false // already handled (e.g. imported via review) — nothing to gate
	}
	mid, indexer, grabbed := c.grabbedMediaForHash(ctx, hash, name, "movie")
	if !grabbed {
		return "", false // not something we grabbed for a specific movie — import as usual
	}
	expected, err := c.movies.Get(ctx, mid)
	if errors.Is(err, movies.ErrNotFound) {
		// The movie was deleted while this was downloading. Importing by name would put
		// the film the user just removed straight back into the library (and Plex) as an
		// untracked folder, so it waits in Review for them to decide.
		reason := "Grabbed for a movie you deleted"
		parsed := parser.Parse(name)
		c.addReview(ctx, Review{
			Hash: hash, Name: name, ContentPath: contentPath, MediaType: "movie", ReasonCode: ReasonUnmatched,
			ExpectedID: 0, ParsedTitle: parsed.Title, Reason: reason, Indexer: indexer,
		})
		return reason, true
	}
	if err != nil {
		// Can't tell which movie it was for right now: hold it this sweep rather than fall
		// through to importing by name, and look again on the next one.
		return "couldn't check the movie it was grabbed for", true
	}
	parsed := parser.Parse(name)
	m, matched := c.movies.Match(ctx, parsed.Title, parsed.Year)
	if matched && m.ID == expected.ID {
		return "", false // content matches the movie it was grabbed for
	}
	if !matched && c.movieGrabbedByHash(ctx, hash, expected.ID) && !c.movies.NamedInLibrary(ctx, parsed.Title) {
		// No library film goes by this name, in any year. A download named in another
		// language — a German tracker's "Der.grosse.Trip.Wild" grabbed for Wild — is still
		// the film it was grabbed for when the name is one of that film's in any language.
		// This only confirms the grab's own film; it can never pick another one.
		//
		// Not when a library film's own or alternative title is the name (Match decided:
		// a year-less "Cinderella" with two Cinderellas stays held), and only for a grab
		// found by its info hash — the importer places the file by hash, so a grab known
		// only by its name would pass here and then land nowhere. When the names can't be
		// read it's held for review as before.
		if bare, ok := movies.SagaBareName(expected, parsed.Title, parsed.Year); ok {
			// Not when that name is another library film's: the person decides.
			if other, named := c.movies.Match(ctx, bare, parsed.Year); !named || other.ID == expected.ID {
				c.log.Info("movie import: download is the film's own name with a saga number",
					"movie", expected.Title, "release", name)
				return "", false
			}
		}
		ok, err := c.movies.KnownAs(ctx, expected, parsed.Title, parsed.Year)
		if ok {
			c.log.Info("movie import: download is named by one of the film's other titles",
				"movie", expected.Title, "release", name)
			return "", false
		}
		if err != nil {
			c.log.Warn("movie import: couldn't read the film's other titles — holding for review",
				"movie", expected.Title, "release", name, "err", err)
		}
	}
	reason := fmt.Sprintf("Grabbed for %q but the download looks like %q", titleYear(expected.Title, expected.Year), titleYear(parsed.Title, parsed.Year))
	c.addReview(ctx, Review{
		Hash: hash, Name: name, ContentPath: contentPath, MediaType: "movie", ReasonCode: ReasonMismatch,
		ExpectedID: expected.ID, ExpectedTitle: expected.Title, ParsedTitle: parsed.Title,
		Reason: reason, Indexer: indexer,
	})
	return reason, true
}

// HandleMovieImportFailure reacts to a movie download that finished but could not be
// imported. The import sweep runs every 30 seconds, so without this it retried the same
// broken download forever and the release stayed a valid candidate for re-grabbing.
//
// Only a download with NO video is blocklisted and removed. That's junk — a fake, an
// empty folder, an archive set that won't unpack — and can never import. A failure on a
// download that DOES contain video is deliberately left alone: those are far more likely
// transient (disk full, permissions, a file still being moved), and blocklisting a good
// release because of a temporary error would be worse than retrying.
func (c *Coordinator) HandleMovieImportFailure(ctx context.Context, hash, name, contentPath string, cause error) {
	if c.movies == nil {
		return
	}
	if vids, err := library.FindVideos(contentPath); err != nil || len(vids) > 0 {
		return // has video, or we can't tell — treat as transient and retry
	}
	mid, indexerName, grabbed := c.grabbedMediaForHash(ctx, hash, name, "movie")
	if !grabbed {
		m, ok := c.movies.MatchRelease(ctx, name)
		if !ok {
			return // not a release we can attribute to a movie — nothing to blocklist against
		}
		mid = m.ID
	}
	reason := "downloaded but contained no video"
	if hasExecutable(contentPath) {
		reason = "download contained executables and no video (possible fake/malware)"
		// Hostile release — block it library-wide, not just for this movie.
		c.addBlockGlobal(ctx, name, indexerName, reason)
	}
	if err := c.addBlock(ctx, mid, name, indexerName, "", reason); err != nil {
		c.log.Warn("movie: blocklist after failed import failed", "release", name, "err", err)
	}
	c.log.Warn("movie import: nothing importable — blocklisted so it isn't re-grabbed",
		"release", name, "reason", reason, "err", cause)
	c.noteImportError(ctx, hash, reason)
	c.removeIfNoVideo(ctx, hash, name, contentPath)
}

// HandleMovieImportStuck holds a movie download for review after its import has
// failed repeatedly on the import itself — a library folder that can't be created, a
// full disk. The reason carries the error, so the fix is obvious, and Import from the
// review retries once it's fixed. The sweep keeps backing off meanwhile.
func (c *Coordinator) HandleMovieImportStuck(ctx context.Context, hash, name, contentPath string, attempts int, cause error) {
	if c.movies == nil || c.hasReview(ctx, hash) {
		return
	}
	mid, indexerName, grabbed := c.grabbedMediaForHash(ctx, hash, name, "movie")
	title := ""
	if grabbed {
		if m, err := c.movies.Get(ctx, mid); err == nil {
			title = m.Title
		}
	} else if m, ok := c.movies.MatchRelease(ctx, name); ok {
		mid, title = m.ID, m.Title
	}
	parsed := parser.Parse(name)
	c.addReview(ctx, Review{
		Hash: hash, Name: name, ContentPath: contentPath, MediaType: "movie", ReasonCode: ReasonImportFailed,
		ExpectedID: mid, ExpectedTitle: title, ParsedTitle: parsed.Title, Indexer: indexerName,
		Reason: fmt.Sprintf("Import failed %d times: %v — fix the cause (a folder Arrmada can't write to, a full disk), then Import", attempts, cause),
	})
	c.log.Warn("movie import: giving up retrying for now — held for review",
		"release", name, "attempts", attempts, "err", cause)
}

// --- review actions -------------------------------------------------------

// RejectReview removes the download (and its files), blocklists the release so
// auto-search won't grab it again, and resolves the review.
func (c *Coordinator) RejectReview(ctx context.Context, id int64) error {
	r, err := c.pendingReview(ctx, id)
	if err != nil {
		return err
	}
	if IsLibraryScanReview(r) {
		// The "download" is a folder already in the music library: rejecting would delete
		// library files. Dismiss leaves it as it is; Match… records it.
		return fmt.Errorf("%w: this folder is already in your music folder, so it can't be rejected (that would delete it) — dismiss it, or match it to an album", ErrWrongReason)
	}
	if r.Hash != "" && c.downloads != nil {
		if err := c.downloads.Remove(ctx, r.Hash, true); err != nil {
			c.log.Warn("review: remove download failed", "hash", r.Hash, "err", err)
		}
	}
	// The download is gone, so its grab is over: 'failed' lets the pending guard go (the
	// blocklist now does that job) and keeps it out of seed cleanup.
	moved := c.setGrabStatusByHash(ctx, r.Hash, r.Name, r.MediaType, grabStatusFailed)
	// The review is named after the download as the client shows it, which is often not
	// the title the indexer listed it under: MyAnonaMouse's "Hugh Howey - The Wool Trilogy:
	// Wool, Shift, Dust [EPUB]" lands as "The Wool Trilogy by Hugh Howey.epub". Searches
	// check the blocklist against indexer titles, so blocking only the client's name let
	// "Reject & find another" grab the very release just rejected. Block the grab's own
	// title as well.
	type blockRow struct{ title, indexer string }
	rows := []blockRow{{r.Name, r.Indexer}}
	seen := map[string]bool{normTitle(r.Name): true}
	for _, g := range moved {
		if k := normTitle(g.Title); g.Title != "" && !seen[k] {
			seen[k] = true
			rows = append(rows, blockRow{g.Title, g.Indexer})
		}
	}
	for _, b := range rows {
		switch {
		case r.ExpectedID == 0:
			// The review wasn't tied to a specific library item ("matches no series/movie").
			// A blocklist row against id 0 is inert — nothing ever reads it — so a rejected
			// junk release stayed grabbable everywhere. The user just called it junk: block
			// it library-wide.
			c.addBlockGlobal(ctx, b.title, b.indexer, "rejected in review")
		case r.MediaType == "series":
			c.addBlockSeries(ctx, r.ExpectedID, b.title, b.indexer, "rejected in review")
		case r.MediaType == "movie":
			_ = c.addBlock(ctx, r.ExpectedID, b.title, b.indexer, "", "rejected in review")
		case r.MediaType == "music":
			c.addBlockMusic(ctx, r.ExpectedID, b.title, b.indexer, "rejected in review")
		case r.MediaType == "book":
			// Book reviews now carry the book they were grabbed for, so they reach this switch
			// with a real ExpectedID. Without a case of their own they would match nothing and
			// rejecting would blocklist nothing at all, leaving the release free to be re-grabbed
			// for the same book on the next sweep.
			c.addBlockBook(ctx, r.ExpectedID, b.title, b.indexer, "rejected in review")
		}
	}
	c.reviewEvent(ctx, r.MediaType, r.ExpectedID, "rejected", "Rejected in review — removed and blocklisted: "+r.Name)
	return c.resolveReview(ctx, id, ResolutionRejected)
}

// DismissReview resolves the review without touching the download (admin will
// handle it manually). The hash is recorded as handled so the sweep stops
// re-scanning the download every 30 seconds — resolving alone left it in limbo:
// held forever, never imported, never seed-cleaned.
//
// Its grab becomes 'dismissed': seed cleanup takes the torrent out of the client at its
// goal but keeps the files, which Arrmada never imported and may be the only copy.
func (c *Coordinator) DismissReview(ctx context.Context, id int64) error {
	r, err := c.pendingReview(ctx, id)
	if err != nil {
		return err
	}
	if IsLibraryScanReview(r) {
		// A library folder the scan couldn't place: nothing to settle in the client. The
		// scan remembers the folder and leaves it alone until it changes.
		return c.resolveReview(ctx, id, ResolutionDismissed)
	}
	c.recordImportedHash(ctx, r.Hash, r.Name, r.SizeBytes)
	c.setGrabStatusByHash(ctx, r.Hash, r.Name, r.MediaType, grabStatusDismissed)
	c.reviewEvent(ctx, r.MediaType, r.ExpectedID, "dismissed",
		"Dismissed in review — left in the downloads folder for you to handle: "+r.Name)
	return c.resolveReview(ctx, id, ResolutionDismissed)
}

// ReviewTargets lists the library items a review's download could be imported into:
// always items of the review's own kind, filtered by q (title, or author/artist).
// The picker used to load the movie list for anything that wasn't a show, so a book or
// album review offered movies — and the chosen movie's id was then used as a book id.
//
// truncated reports that more items matched than limit allows, so the picker can say
// "type to narrow" — otherwise a big library's empty filter shows the first 200 titles
// and anything later in the alphabet looks like it isn't in the library at all.
func (c *Coordinator) ReviewTargets(ctx context.Context, reviewID int64, q string, limit int) (targets []ReviewTarget, truncated bool, err error) {
	r, err := c.getReview(ctx, reviewID)
	if err != nil {
		return nil, false, err
	}
	return c.ImportTargets(ctx, r.MediaType, q, limit)
}

// ImportTargets lists the library items of one kind (series | movie | book | music) a
// download could be imported into, filtered by q — the picker behind a review's "Choose
// different…" and Needs you's "Import into…" for a torrent Arrmada didn't grab.
func (c *Coordinator) ImportTargets(ctx context.Context, kind, q string, limit int) (targets []ReviewTarget, truncated bool, err error) {
	r := Review{MediaType: kind}
	if limit <= 0 || limit > reviewTargetCap {
		limit = reviewTargetCap
	}
	q = strings.TrimSpace(q)
	needle := strings.ToLower(q)
	matches := func(fields ...string) bool {
		if needle == "" {
			return true
		}
		for _, f := range fields {
			if strings.Contains(strings.ToLower(f), needle) {
				return true
			}
		}
		return false
	}
	out := []ReviewTarget{}
	switch r.MediaType {
	case "movie":
		if c.movies == nil {
			return nil, false, moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		list, err := c.movies.List(ctx)
		if err != nil {
			return nil, false, err
		}
		for _, m := range list {
			if matches(m.Title) {
				out = append(out, ReviewTarget{ID: m.ID, Kind: "movie", Title: m.Title, Year: m.Year, PosterURL: m.PosterURL})
			}
		}
	case "series":
		if c.series == nil {
			return nil, false, moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		list, err := c.series.List(ctx)
		if err != nil {
			return nil, false, err
		}
		for _, s := range list {
			if matches(s.Title) {
				out = append(out, ReviewTarget{ID: s.ID, Kind: "series", Title: s.Title, Year: s.Year, PosterURL: s.PosterURL})
			}
		}
	case "book":
		if c.books == nil {
			return nil, false, moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		list, err := c.books.List(ctx)
		if err != nil {
			return nil, false, err
		}
		for _, b := range list {
			if matches(b.Title, b.Author) {
				out = append(out, ReviewTarget{ID: b.ID, Kind: "book", Title: b.Title, Year: b.Year, Subtitle: b.Author, PosterURL: b.CoverURL})
			}
		}
	case "music":
		if c.music == nil {
			return nil, false, moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		// Albums are searched in SQL: a library of a few hundred artists holds thousands
		// of albums, and one searchable list replaces the artist-then-album two-step.
		hits, err := c.music.SearchAlbums(ctx, q, limit+1) // one extra to tell "exactly limit" from "more"
		if err != nil {
			return nil, false, err
		}
		for _, h := range hits {
			out = append(out, ReviewTarget{ID: h.ID, Kind: "music", Title: h.Title, Year: h.Year, Subtitle: h.Artist, PosterURL: h.CoverURL})
		}
	default:
		return nil, false, fmt.Errorf("unknown media type %q", r.MediaType)
	}
	if r.MediaType != "music" { // albums come back already ordered (by artist) from SQL
		sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title) })
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// ImportReview imports a held download into a library item and resolves it. When
// targetID > 0 the content is imported into that item (reassign); otherwise into
// the item it was originally grabbed for (import anyway).
//
// targetKind names what targetID is (series | movie | book | music). It must match the
// review's own kind: ids are per table, so a movie id applied to a book review files the
// download under an unrelated book. Empty means "same kind as the review", which keeps
// a page loaded before this check existed working.
//
// It checks everything CheckReviewImport does first (the job that runs it was queued, and
// the review may have been settled meanwhile). A copy across drives reports its bytes to
// ctx's ImportProgress (WithImportProgress). A failure past the checks is written to the
// item's history; the review stays open.
func (c *Coordinator) ImportReview(ctx context.Context, id, targetID int64, targetKind string) error {
	t, err := c.CheckReviewImport(ctx, id, targetID, targetKind)
	if err != nil {
		return err
	}
	r, dest := t.Review, t.Dest
	if IsLibraryScanReview(r) {
		// Match…: the folder is already in the library; its files are recorded where
		// they are, never staged, moved or retagged.
		if err := c.matchScanFolder(ctx, r, dest); err != nil {
			return err
		}
		return c.resolveReview(ctx, id, ResolutionImported)
	}
	left := &importLeftovers{}
	ctx = context.WithValue(ctx, importLeftoversKey{}, left)
	err = c.importContentInto(withCopyAccounting(ctx, r), r, dest, "review")
	var kept keptExistingError
	if errors.As(err, &kept) {
		// Settled, not failed: the person said which show it is, and the profile said the
		// files there are as good. The download stays as it was ('dismissed' keeps its
		// files through seed cleanup) and isn't imported again by the sweep.
		c.recordImportedHash(ctx, r.Hash, r.Name, r.SizeBytes)
		c.noteImportUnmatched(ctx, r.Hash, r.Name, kept.Unmatched) // while the grab is still live
		c.setGrabStatusByHash(ctx, r.Hash, r.Name, r.MediaType, grabStatusDismissed)
		c.reviewEvent(ctx, r.MediaType, dest, "dismissed", KeptExistingText(kept.Unmatched)+": "+r.Name)
		if o, ok := ctx.Value(reviewOutcomeKey{}).(*ReviewImportOutcome); ok {
			o.KeptExisting, o.Unmatched = true, kept.Unmatched
		}
		return c.resolveReview(ctx, id, ResolutionKept)
	}
	if err != nil {
		c.importFailed(ctx, r, dest, "review", err)
		return err
	}
	// No history line here: every kind's import already writes its own "imported" entry.
	c.closeReviewImported(ctx, r)
	if left.files > 0 {
		// Some files were left in the download (an album's extra or doubtful files): its
		// grab is 'dismissed', so seed cleanup keeps its files at the seed goal.
		c.setGrabStatusByHash(ctx, r.Hash, r.Name, r.MediaType, grabStatusDismissed)
	}
	return c.resolveReview(ctx, id, ResolutionImported)
}

// importContentInto imports a finished download's content (r.ContentPath, of kind
// r.MediaType) into library item dest, by that kind's own import: what a review's import
// and Needs you's "Import into…" share. from names where it was asked for, for the series
// history line ("Imported 3 episodes from review: …").
func (c *Coordinator) importContentInto(ctx context.Context, r Review, dest int64, from string) error {
	// A review can outlive its download: the torrent gets removed, or the folder is
	// cleaned up, long after the item was held. That's an ordinary situation and the user
	// should be told plainly — it surfaced as a bare HTTP 500 with the raw stat error
	// buried in the server log, which tells them nothing about what to do.
	if r.ContentPath == "" {
		return ErrDownloadGone
	}
	if _, serr := os.Stat(r.ContentPath); serr != nil {
		return fmt.Errorf("%w: %s", ErrDownloadGone, r.ContentPath)
	}
	switch r.MediaType {
	case "series":
		if c.series == nil {
			return moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		s, err := c.series.Get(ctx, dest)
		if err != nil {
			return err
		}
		if _, _, ferr := c.seriesImportPlacement(ctx, s); ferr != nil {
			return fmt.Errorf("%w: %w", ErrNothingToImport, ferr)
		}
		force := forceAll
		if r.ReasonCode == ReasonSameName {
			// The person said which show it is; whether it beats the file there is still
			// the profile's call, as for any automatic grab.
			force = forceRule{Target: WholeShow}
		}
		placed, matched, unresolved, failed, conflict, scanErr := c.importSeriesInto(ctx, s, r.ContentPath, force)
		if scanErr != nil {
			// "No video files were found" sent people looking at the release when the
			// folder (or one inside it) is one Arrmada can't read.
			return fmt.Errorf("%w: %s", ErrNothingToImport, unreadableFolder(r.ContentPath, scanErr))
		}
		if conflict != "" {
			// Importing it anyway would still misplace a file; mapping by hand won't.
			return fmt.Errorf("%w: %s", ErrNothingToImport, conflict)
		}
		n := len(placed)
		if r.ReasonCode == ReasonSameName && n == 0 && matched > 0 && failed == 0 {
			return keptExistingError{Unmatched: unresolved} // the gate kept every file it matched
		}
		if matched == 0 {
			// Wrapped in ErrNothingToImport so the API answers 422 rather than 500: the
			// request was understood and the server is fine, the download just doesn't
			// contain anything placeable.
			// Say WHICH failure it was. "No episode files could be imported" reads as a
			// bug in the app, when the usual cause is that the filename carries no
			// episode number this show's numbering can place.
			switch {
			case unresolved > 0:
				return fmt.Errorf("%w: couldn't work out which episode of %q %d file%s belong%s to — no season/episode or absolute number could be read from the filename",
					ErrNothingToImport, s.Title, unresolved, plural(unresolved), map[bool]string{true: "s", false: ""}[unresolved == 1])
			case failed > 0:
				return fmt.Errorf("%w: %d file(s) matched an episode of %q but could not be moved into the library — check the folder is writable", ErrNothingToImport, failed, s.Title)
			}
			return fmt.Errorf("%w: no video files were found in that download to import into %q", ErrNothingToImport, s.Title)
		}
		// Files it couldn't place stay only in the download: seed cleanup must keep it.
		c.noteImportUnmatched(ctx, r.Hash, r.Name, unresolved)
		c.series.AddEvent(ctx, s.ID, "imported", fmt.Sprintf("Imported %d episode%s from %s: %s", n, plural(n), from, r.Name))
		c.seriesImported(ctx, s.ID, placed)
	case "movie":
		if c.movies == nil {
			return moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		// ManualImport goes through MarkImported, which queues the same durable side
		// effects as an automatic import (Convert, Subtitles, the requester's "ready") and
		// announces movie.downloaded.
		// A download grabbed for one of this movie's extra tracks goes into that track;
		// anything else is routed by its name, as a manual import is.
		version := int64(-1)
		if g, ok := c.MovieGrabForHash(ctx, r.Hash); ok && g.MovieID == dest && g.VersionID > 0 {
			version = g.VersionID
		}
		if err := c.movies.ManualImportTo(ctx, dest, version, r.ContentPath); err != nil {
			if errors.Is(err, movies.ErrVersionNotFound) && version > 0 {
				err = c.movies.ManualImport(ctx, dest, r.ContentPath) // the track was removed since
			}
			if err != nil {
				return err
			}
		}
		c.keepReplacedBaseline(ctx, dest, r.Hash) // a "Find a smaller release" grab (smaller.go)
	case "music":
		// Books shipped with reviews their own ImportReview couldn't handle, so every
		// "Import anyway" failed with "unknown media type". Music gets its case up front.
		if c.music == nil {
			return moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		al, err := c.music.GetAlbum(ctx, dest)
		if err != nil {
			return err
		}
		art, err := c.music.GetArtist(ctx, al.ArtistID)
		if err != nil {
			return err
		}
		if fe := musicEditionFrom(ctx); fe != 0 {
			// The edition a person picked must be usable, or the import says why rather
			// than quietly using another.
			if _, err := c.music.EditionCandidate(ctx, al.ID, fe); err != nil {
				return fmt.Errorf("the chosen edition of %q can't be used: %w", al.Title, err)
			}
		}
		res := c.importAlbumContent(ctx, art, al, r.ContentPath, r.Name)
		switch {
		case !res.found:
			return fmt.Errorf("no audio files found in the download for %q", al.Title)
		case res.refused > 0:
			return fmt.Errorf("the recycle bin couldn't take the files %d better track(s) would replace in %q", res.refused, al.Title)
		case res.taken > 0:
			return fmt.Errorf("%d track(s) would land on a file another track of %q already has; nothing was replaced", res.taken, al.Title)
		case res.splitFailed > 0:
			return fmt.Errorf("the disc image for %q couldn't be split into tracks: %s; the download is untouched", al.Title, res.splitWhy)
		case res.tagFailed > 0:
			return fmt.Errorf("house tags couldn't be written into %d file(s) of %q (%s); the download is untouched", res.tagFailed, al.Title, res.tagWhy)
		case res.placed == 0 && res.kept == 0:
			return fmt.Errorf("no track could be placed into %q", al.Title)
		}
		if left, ok := ctx.Value(importLeftoversKey{}).(*importLeftovers); ok {
			// A track that failed to place left its file in the download too.
			left.files += res.unmatched + res.failed
		}
		c.afterAlbumImport(ctx, art, al)
	case "book":
		// The books sweep creates reviews with MediaType "book", but this switch only knew
		// series and movie — so every book review's "Import anyway" hit the default branch
		// and failed with "unknown media type". The escalation path books built led to a
		// queue whose primary action could not work.
		if c.books == nil {
			return moduleOffError{reviewModuleLabel[r.MediaType]}
		}
		b, err := c.books.Get(ctx, dest)
		if err != nil {
			return err
		}
		imported, hadFiles, waiting := c.importBookContentWaiting(ctx, b, r.ContentPath, r.Hash, r.Name)
		if waiting {
			return ErrBookBusy
		}
		if !imported {
			if !hadFiles {
				return fmt.Errorf("no ebook or audiobook files found in the download for %q", b.Title)
			}
			return fmt.Errorf("no edition could be imported into %q", b.Title)
		}
	default:
		return fmt.Errorf("unknown media type %q", r.MediaType)
	}
	return nil
}

// closeReviewImported settles a review's download after its content went into the
// library: the hash is recorded as handled so the sweep doesn't re-scan it (and, with the
// review resolved, re-hold or mis-blocklist it as "fully imported"), and its grab is
// 'imported' — for every kind, and for a movie imported into a different title too — so
// seed cleanup removes the torrent at its goal and the requester stops seeing "Importing".
func (c *Coordinator) closeReviewImported(ctx context.Context, r Review) {
	c.recordImportedHash(ctx, r.Hash, r.Name, r.SizeBytes)
	c.setGrabStatusByHash(ctx, r.Hash, r.Name, r.MediaType, grabStatusImported)
}

// importSeriesInto hardlinks every episode file in contentPath into the given series'
// library, marking each episode present. It returns three counts: placed is the number of
// episodes newly written to disk (for the "imported N" notification), matched is the
// number recognized as belonging to a known episode (placed OR already present at
// equal-or-better quality), and unresolved is the number of video files whose numbering
// couldn't be mapped onto a known episode at all. matched drives whether the download is
// considered handled — a pack whose episodes are all already on disk still counts as done
// so it drops out of the downloads view instead of being re-scanned forever.
//
// unresolved is what separates "this release's numbering doesn't line up with the
// metadata" from "this release simply doesn't contain the rest of the season". Both look
// identical from placed/matched alone, and conflating them told users a perfectly good
// partial pack had a numbering fault.
// failed counts files that resolved to wanted episodes but couldn't be placed
// (link/copy error, disk full). The sweep must NOT mark the download handled while
// failed > 0 — a swallowed transient error used to leave the episode permanently
// unimported with the torrent recorded as done.
// force skips the per-episode quality gate: the file goes in whatever it scores against
// what's already there. Set for a release the user chose themselves — an interactive-search
// grab, an uploaded torrent, a manual import, an approved review. The gate exists to stop
// the AUTOMATION downgrading a file; when the user picked the release, "is it better" was
// already answered by them choosing it.
//
// But only for what they chose it FOR. A complete-series pack picked from the Season 3
// modal, or landed by Replace on one episode, carries every other season too, and the user
// said nothing about those — so force.Scope limits the say-so, and every episode outside
// it goes through the gate like an automatic grab.
//
// placed lists the episodes that got a new file, so callers can act on exactly those
// (the subtitles hook used to be handed only the series and queued the whole show).
//
// conflict is set, and nothing is placed, when a file's episode title moved it onto an
// episode another file of the same download claims (titleConflict). The download needs
// a person: callers hold it in Needs you with conflict as the reason.
//
// scanErr is set, and nothing is placed, when the download couldn't be read: the folder is
// missing or unreadable, or any folder inside it is (library.FindVideos). That isn't a
// release with no video, and it mustn't look like one: an empty result is what sends a
// download to the junk branch, to be blocklisted and its grab failed. The usual causes (a
// qBittorrent incomplete folder Arrmada doesn't mount, a share that dropped, a folder with
// the wrong owner) are the setup's, so callers wait or say so; they never act on it. The
// caller logs it, since only the sweep knows how often it has said so already.
func (c *Coordinator) importSeriesInto(ctx context.Context, s series.Series, contentPath string, force forceRule) (placed []series.EpisodeRef, matched, unresolved, failed int, conflict string, scanErr error) {
	// Unpack any archives first (scene releases ship the episode inside a RAR set — this
	// is the Unpackerr job). Recursive, so a season pack's per-episode subfolders unpack.
	if fi, err := os.Stat(contentPath); err == nil && fi.IsDir() {
		if n, xerr := extract.ExtractTree(contentPath); xerr != nil {
			c.log.Warn("series: archive extraction failed", "path", contentPath, "err", xerr)
		} else if n > 0 {
			c.log.Info("series: extracted archives before import", "count", n, "path", contentPath)
		}
	}
	// Some of a pack may have been read when part of it couldn't be: nothing is placed from
	// it. The unread part may hold episodes, and a download imported in part is recorded
	// as handled, so seed cleanup would later delete what was never looked at.
	videos, err := library.FindVideos(contentPath)
	if err != nil {
		return nil, 0, 0, 0, "", err
	}
	if len(videos) == 0 {
		c.log.Warn("series import: no video files found in the download (all archives? nested oddly?)", "series", s.Title, "content_path", contentPath)
		return nil, 0, 0, 0, "", nil
	}
	c.log.Info("series import: scanning download", "series", s.Title, "videos", len(videos), "content_path", contentPath)
	// Route episodes into the show's existing on-disk folder when it has one, so a
	// show already stored as "Below Deck" doesn't spawn a duplicate "Below Deck
	// (2013)" folder on the next grab.
	//
	// Never into a folder another show's files are in, or one named like a season folder:
	// two shows in one directory merge their season folders, and any episode number they
	// share overwrites ("Teen Titans Go!" writing into "Teen Titans"; every show with an
	// "S01" folder importing into <TV folder>/S01, #56). That used to be a warning and the
	// import went ahead; now nothing is placed. Callers check seriesPlacement first and
	// hold the download for review with its reason; this is the backstop.
	imp, folder, ferr := c.seriesImportPlacement(ctx, s)
	if ferr != nil {
		c.log.Warn("series import: not importing — no safe folder for the show",
			"series", s.Title, "content_path", contentPath, "err", ferr)
		return nil, 0, 0, len(videos), "", nil
	}
	// Quality lives on the RELEASE, not always on each file. Packs routinely name files
	// "Show - 1x01 - Title.mkv" and put "1080p BDRip x265" only on the folder, so every
	// file parsed to unknown resolution, lost the upgrade comparison against whatever was
	// already on disk, and the whole pack was skipped as "already has an equal-or-better
	// file" — 120 of 122 episodes in one case.
	release := parser.Parse(filepath.Base(contentPath))
	// A file that resolves to an episode the show's metadata doesn't have yet is, far
	// more often than a numbering fault, an episode TMDB listed after the show was last
	// refreshed. Refresh once per import and look again before calling it unresolved.
	refreshed := false
	// refreshUntrusted: that refresh couldn't trust the listing it got — a numbering source
	// failed, or (anime) the listing numbers the show differently from what's stored and an
	// unattended refresh won't apply that — so an episode it didn't add may well exist. The
	// file is retried next sweep instead of sent to Review, but only for
	// metadataRetryReviewAfter sweeps: a renumber waiting on the owner, or a source that
	// stays down, won't clear by itself, and retrying forever kept the download out of sight.
	refreshUntrusted := false
	retries := 0 // this download's retry count, taken once per import when it's needed
	defer func() {
		if retries == 0 {
			c.forgetMetadataRetry(contentPath) // checked properly this time — start over
		}
	}()
	knownEpisode := func(ref series.EpisodeRef) bool {
		if c.series.EpisodeExists(ctx, s.ID, ref.Season, ref.Episode) {
			return true
		}
		if refreshed {
			return false
		}
		refreshed = true
		c.log.Info("series import: file resolves to an episode the metadata doesn't have yet — refreshing the show",
			"series", s.Title, "season", ref.Season, "episode", ref.Episode)
		// Never a rebuild: an import mustn't renumber the show under the files it's placing.
		_, rr, err := c.series.Refresh(ctx, s.ID, series.RefreshOptions{})
		if err != nil {
			c.log.Warn("series import: refresh failed", "series", s.Title, "err", err)
			return false
		}
		refreshUntrusted = rr.Fallback || rr.ModelChanged
		return c.series.EpisodeExists(ctx, s.ID, ref.Season, ref.Episode)
	}
	// Every file is resolved before any is placed, so the download can be judged as a
	// whole: a title that moves one file onto an episode another file of the same
	// download claims is only visible once both are known (titleConflict).
	var resolved, beyond []resolvedVideo
	for _, v := range videos {
		rel := inheritQuality(parser.Parse(filepath.Base(v.Path)), release)
		// Alias numbering first, exactly as the search side resolves it. Without this a
		// file the search found and grabbed on purpose — "Bleach Thousand Year Blood War
		// - 19 ..." — arrives with no season, no episode and no absolute number, and the
		// import can't place the very thing it was told to fetch.
		refs, ok := c.series.AliasEpisodes(ctx, s.ID, rel)
		if !ok {
			refs = c.series.ResolveEpisodes(ctx, s.ID, rel)
		}
		if len(refs) == 0 {
			// A special released by its title has no numbering to place it by, but its grab
			// named the special. The quality gate below still applies.
			if ref, ok := grabTargetSpecial(len(videos), rel, force.Target); ok {
				c.log.Info("series import: placed by the grab's target episode",
					"series", s.Title, "file", filepath.Base(v.Path), "episode", refsLabel([]series.EpisodeRef{ref}))
				refs = []series.EpisodeRef{ref}
			}
		}
		if len(refs) == 0 {
			unresolved++
			c.log.Warn("series import: couldn't place file",
				"file", filepath.Base(v.Path), "season", rel.Season, "episodes", rel.Episodes,
				"absolute", rel.AbsoluteEpisodes, "anime", s.IsAnime())
			continue
		}
		numbered := refs
		refs = c.correctRefsByTitle(ctx, s, filepath.Base(v.Path), refs)
		c.warnAnimeTitleMismatch(ctx, s, filepath.Base(v.Path), refs)
		// Phantom guard: only keep refs the metadata actually has. The anime resolver
		// already refuses phantoms; the standard path passed any (season, episode)
		// through, hardlinked the file, and then "marked" an episode row that doesn't
		// exist — an orphan library file counted as a successful import.
		known := refs[:0:0]
		for _, ref := range refs {
			if knownEpisode(ref) {
				known = append(known, ref)
			}
		}
		if len(known) == 0 {
			if refreshUntrusted {
				if retries == 0 {
					retries = c.noteMetadataRetry(contentPath)
				}
				if retries < metadataRetryReviewAfter {
					// The metadata couldn't be checked properly, so "doesn't exist" isn't
					// known yet. Counted as failed, the download stays unhandled and the
					// next sweep tries again; unresolved would send a perfectly good new
					// episode to Review.
					failed++
					c.log.Warn("series import: the show's episode listing couldn't be trusted — will retry this file next sweep",
						"series", s.Title, "file", filepath.Base(v.Path), "resolved_to", refsLabel(refs), "attempt", retries)
					continue
				}
				// Out of retries: fall through to unresolved, so a human sees it. The
				// show's History says why its listing is stuck.
				c.log.Warn("series import: the show's episode listing still can't be trusted — giving up on retrying",
					"series", s.Title, "file", filepath.Base(v.Path), "attempts", retries)
			}
			unresolved++
			c.log.Warn("series import: file resolves to episodes the metadata doesn't have — not placing",
				"series", s.Title, "file", filepath.Base(v.Path),
				"resolved_to", refsLabel(refs))
			if len(numbered) == 1 && sameRefs(refs, numbered) {
				beyond = append(beyond, resolvedVideo{v: v, rel: rel, numbered: numbered, beyond: true})
			}
			continue
		}
		resolved = append(resolved, resolvedVideo{v: v, rel: rel, refs: known, numbered: numbered,
			byTitle: !sameRefs(refs, numbered)})
	}
	// An episode the release cut into parts is joined back into one file, and the files
	// after it are placed that much earlier (splitparts.go). Anime is numbered by other
	// rules and left alone.
	if !s.IsAnime() {
		seasonTitles := map[int]map[int]string{}
		titles := func(season int) map[int]string {
			t, ok := seasonTitles[season]
			if !ok {
				t = c.series.SeasonEpisodeTitles(ctx, s.ID, season)
				seasonTitles[season] = t
			}
			return t
		}
		all := append(append([]resolvedVideo(nil), resolved...), beyond...)
		if groups := findSplitParts(all, titles); len(groups) > 0 {
			var moved []string
			var rescued int
			resolved, moved, rescued = applySplitParts(all, groups, titles, func(ref series.EpisodeRef) bool {
				return c.series.EpisodeExists(ctx, s.ID, ref.Season, ref.Episode)
			})
			unresolved -= rescued // files whose number was past the season, now placed
			c.log.Info("series import: the release split episodes into parts and counted each as an episode — the parts will be joined, and the files after them placed that much earlier",
				"series", s.Title, "split_episodes", len(groups), "moved", strings.Join(moved, "; "))
		}
	}
	if conflict = c.titleConflict(ctx, s, resolved); conflict != "" {
		// Placing any of it would put at least one file on the wrong episode, and its
		// sibling would then be skipped as "already has an equal-or-better file" — the
		// slot filled moments earlier by the misplaced file. Nothing is placed; a person
		// maps the files.
		c.log.Warn("series import: episode titles and numbers disagree within the download — holding it, nothing placed",
			"series", s.Title, "content_path", contentPath, "why", conflict)
		return nil, 0, unresolved, failed, conflict, nil
	}
	// The quality gate, per episode. Gating the whole file on refs[0] alone let a
	// multi-episode file downgrade its second episode (E01 missing → whole file accepted →
	// E02's better file superseded too), and conversely blocked E02 entirely when E01
	// already had the better file.
	// The name that actually carries the quality tags — a pack's per-file names often carry
	// none, so fall back to the release folder. SCORING the candidate needs the same name
	// that gets recorded.
	// escapes are the wanted episodes the gate took as their one language escape (#137):
	// each is recorded by the statement that places it (supersede).
	type gateAnswer struct {
		sourceName              string
		wanted, forced, escapes []series.EpisodeRef
	}
	gate := func(rv resolvedVideo) gateAnswer {
		g := gateAnswer{sourceName: filepath.Base(rv.v.Path)}
		if parser.Parse(g.sourceName).StatedResolution() == "" && release.StatedResolution() != "" {
			g.sourceName = filepath.Base(contentPath)
		}
		g.wanted, g.forced = refsToPlace(rv.refs, force, func(ref series.EpisodeRef) bool {
			want, escape := c.episodeGate(ctx, s, ref.Season, ref.Episode, rv.rel, g.sourceName, rv.v.Size, len(rv.refs))
			if want && escape {
				g.escapes = append(g.escapes, ref)
			}
			return want
		})
		return g
	}
	// Episodes the release split into parts are joined first, and only those the gate
	// wants: a join that can't be done holds the whole download before anything of it is
	// placed, as a disagreement does.
	gated := map[int]gateAnswer{}
	joined := map[int]string{}
	for ri, rv := range resolved {
		if len(rv.parts) < 2 {
			continue
		}
		g := gate(rv)
		gated[ri] = g
		if len(g.wanted) == 0 {
			continue
		}
		path, cleanup, hold, jerr := c.joinSplitParts(ctx, imp, rv)
		switch {
		case hold != "":
			c.log.Warn("series import: an episode's parts can't be joined — holding the download, nothing placed",
				"series", s.Title, "content_path", contentPath, "why", hold)
			return nil, 0, unresolved, failed, hold, nil
		case jerr != nil:
			// Nothing was written. The rest is placed; this episode is tried again next sweep.
			failed++
			c.log.Warn("series import: couldn't join an episode's parts this time — will try again next sweep",
				"series", s.Title, "file", filepath.Base(rv.v.Path), "err", jerr)
		default:
			defer cleanup()
			joined[ri] = path
		}
	}
	for ri, rv := range resolved {
		v, rel, refs := rv.v, rv.rel, rv.refs
		switch {
		case rv.byShift:
			c.log.Info("series import: placed earlier than the number in the filename — the release counted an episode's parts as episodes",
				"series", s.Title, "file", filepath.Base(v.Path),
				"season", rv.numbered[0].Season, "filename_said", refEpisodes(rv.numbered), "placed_on", refEpisodes(refs))
		case len(rv.parts) > 1:
		case rv.byTitle:
			c.log.Info("series import: placed by episode title, not the number in the filename — the release numbers episodes differently from the metadata",
				"series", s.Title, "file", filepath.Base(v.Path), "title", parser.EpisodeTitleFrom(filepath.Base(v.Path)),
				"season", rv.numbered[0].Season, "filename_said", refEpisodes(rv.numbered), "metadata_says", refEpisodes(refs))
		}
		matched += len(refs) // recognized — counts as handled even if we don't re-place it
		g, ok := gated[ri]
		if !ok {
			g = gate(rv)
		}
		sourceName, wanted, forced := g.sourceName, g.wanted, g.forced
		// supersede records a placed episode's file, and its language escape when the gate
		// took it as one, in one statement.
		supersede := func(season, episode int, path string, size int64) error {
			return c.series.SupersedeEpisodeFileEscaping(ctx, s.ID, season, episode, path, size, sourceName,
				refsContain(g.escapes, season, episode))
		}
		if len(forced) > 0 {
			c.log.Info("series import: replacing on the user's say-so — quality gate skipped",
				"series", s.Title, "file", filepath.Base(v.Path), "resolved_to", refsLabel(forced))
		}
		if len(wanted) == 0 {
			// Say so. Without this a whole pack can resolve onto episodes that already
			// have a file and be skipped in total silence — the download looks handled
			// and nothing explains why nothing appeared. Includes what it resolved TO,
			// which is what tells you a scene-season split was mapped wrongly.
			c.log.Info("series import: skipping file — its episodes already have equal-or-better files",
				"series", s.Title, "file", filepath.Base(v.Path),
				"resolved_to", refsLabel(refs),
				"candidate_resolution", string(rel.Resolution))
			continue
		}
		if len(rv.parts) > 1 {
			path, ok := joined[ri]
			if !ok {
				continue // couldn't be joined this time: counted as failed above
			}
			got, bad := c.placeJoinedEpisode(ctx, s, imp, folder, rv, path, wanted, sourceName, g.escapes)
			placed = append(placed, got...)
			if bad {
				failed++
			}
			continue
		}
		if c.refsAgreeWithFile(ctx, s.ID, rel, refs) {
			// The filename's own numbering is correct — the standard path, which also
			// handles multi-episode naming.
			ei, ok, ierr := imp.ImportEpisodeIntoWith(folder, s.Title, s.Year, v.Path, release)
			if ierr != nil {
				failed++
				c.log.Warn("series import: couldn't place file",
					"series", s.Title, "file", filepath.Base(v.Path), "err", ierr)
				continue
			}
			if !ok {
				// No SxxExx — for anime this is an absolute-numbered file ("Show - 137"):
				// resolve the absolute number and place it under that season/episode.
				placed = append(placed, c.importAbsoluteEpisode(ctx, s, imp, folder, v.Path)...)
				continue
			}
			if ei.Method == "already" {
				// The file is in place and unchanged, so there's nothing to import — but the
				// recorded source release may still be wrong. Anything imported before the
				// pack-quality fix recorded a bare filename carrying no resolution, which
				// leaves the episode looking like unknown quality forever: every future
				// release outranks it, and upgrade scoring has no baseline. Re-running the
				// import is the natural way to repair that, and it did nothing because this
				// short-circuit sits in front of the write.
				c.repairSourceRelease(ctx, s, ei, contentPath, release)
				continue // already imported and unchanged — don't re-count or re-notify
			}
			// A double-episode file marks its episodes present (all point at the one
			// file) — but ONLY the ones the gate approved: a sibling episode whose
			// existing file is better keeps it.
			for _, ep := range episodesOf(ei) {
				rs, re := c.series.ResolveEpisode(ctx, s.ID, ei.Season, ep)
				if !refsContain(wanted, rs, re) {
					continue
				}
				if supersede(rs, re, ei.TargetPath, ei.SizeBytes) == nil {
					placed = append(placed, series.EpisodeRef{Season: rs, Episode: re})
				}
			}
			continue
		}
		// The resolved refs DIFFER from the filename's numbering (episode-title
		// correction, split-season/absolute resolution). Place by the resolved episode,
		// not the filename — the gate, the on-disk name, and the DB row must all agree.
		// Placing by the filename here was the silent mis-file: the gate approved E02,
		// the file landed and was recorded as E03, and E03's legitimate file could be
		// recycled by a supersede the gate never sanctioned.
		ref := wanted[0]
		ei, ok, ierr := imp.ImportEpisodeAs(folder, s.Title, s.Year, ref.Season, ref.Episode, v.Path)
		if ierr != nil || !ok {
			failed++
			c.log.Warn("series import: couldn't place file under its resolved episode",
				"series", s.Title, "file", filepath.Base(v.Path),
				"resolved_to", fmt.Sprintf("S%02dE%02d", ref.Season, ref.Episode), "err", ierr)
			continue
		}
		if ei.Method == "already" {
			c.repairSourceRelease(ctx, s, ei, contentPath, release)
			continue
		}
		if len(wanted) > 1 {
			c.log.Info("series import: multi-episode file placed under its first resolved episode",
				"series", s.Title, "file", filepath.Base(v.Path), "episodes", refsLabel(wanted))
		}
		for _, w := range wanted {
			if supersede(w.Season, w.Episode, ei.TargetPath, ei.SizeBytes) == nil {
				placed = append(placed, w)
			}
		}
	}
	return placed, matched, unresolved, failed, "", nil
}

// refsLabel renders episode refs as "S06E02 S06E03" for logs.
func refsLabel(refs []series.EpisodeRef) string {
	parts := make([]string, 0, len(refs))
	for _, r := range refs {
		parts = append(parts, fmt.Sprintf("S%02dE%02d", r.Season, r.Episode))
	}
	return strings.Join(parts, " ")
}

// refsContain reports whether (season, episode) is in refs.
func refsContain(refs []series.EpisodeRef, season, episode int) bool {
	for _, r := range refs {
		if r.Season == season && r.Episode == episode {
			return true
		}
	}
	return false
}

// refsAgreeWithFile reports whether the resolved refs are exactly what the file's own
// SxxExx numbering resolves to — i.e. no episode-title correction or scene/absolute
// renumbering changed anything. Only then may placement trust the filename.
func (c *Coordinator) refsAgreeWithFile(ctx context.Context, seriesID int64, rel parser.Release, refs []series.EpisodeRef) bool {
	if rel.Season <= 0 || len(rel.Episodes) == 0 || len(refs) != len(rel.Episodes) {
		return false
	}
	for i, ep := range rel.Episodes {
		rs, re := c.series.ResolveEpisode(ctx, seriesID, rel.Season, ep)
		if refs[i].Season != rs || refs[i].Episode != re {
			return false
		}
	}
	return true
}

// importAbsoluteEpisode places an anime file that carries only an absolute episode
// number (no SxxExx). It resolves the number to a (season, episode) via the series'
// metadata, then places + marks it. Returns how many episodes it imported.
func (c *Coordinator) importAbsoluteEpisode(ctx context.Context, s series.Series, imp *library.Importer, folder, path string) []series.EpisodeRef {
	if !s.IsAnime() {
		return nil
	}
	refs := c.series.ResolveEpisodes(ctx, s.ID, parser.Parse(filepath.Base(path)))
	var placed []series.EpisodeRef
	for _, ref := range refs {
		ei, ok, err := imp.ImportEpisodeAs(folder, s.Title, s.Year, ref.Season, ref.Episode, path)
		if err != nil || !ok || ei.Method == "already" {
			continue
		}
		// Same source-name fallback as the SxxExx path: a fansub file often carries no
		// resolution of its own — recording it verbatim left the episode with unknown
		// quality forever, so every future release outranked it.
		sourceName := filepath.Base(ei.SourcePath)
		if parser.Parse(sourceName).StatedResolution() == "" {
			if parent := filepath.Base(filepath.Dir(path)); parser.Parse(parent).StatedResolution() != "" {
				sourceName = parent
			}
		}
		if c.series.SupersedeEpisodeFile(ctx, s.ID, ref.Season, ref.Episode, ei.TargetPath, ei.SizeBytes, sourceName) == nil {
			placed = append(placed, ref)
		}
	}
	return placed
}

// episodesOf returns every episode number an imported file covers (a double-
// episode file covers two), falling back to the single Episode field.
func episodesOf(ei *library.EpisodeImport) []int {
	if len(ei.Episodes) > 0 {
		return ei.Episodes
	}
	return []int{ei.Episode}
}

// recordImportedHash notes a finished download as imported in the shared imports
// table, so the downloads view drops it once it's in the library (it keeps
// seeding in the client). Series/book imports run outside the movie import flow,
// which is the only one that records automatically.
func (c *Coordinator) recordImportedHash(ctx context.Context, hash, title string, size int64) {
	if hash == "" {
		return
	}
	_, _ = c.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO imports (download_hash, source_path, target_path, title, size_bytes)
		 VALUES (?, '', '', ?, ?)`,
		hash, title, size)
}

// hashAlreadyImported reports whether a finished download has already been imported
// (its hash is recorded). Guards the series import loop from re-importing the same
// torrent every cycle — which, with quality-upgrade supersede, otherwise ping-pongs
// two packs for the same episodes and floods the recycle bin.
func (c *Coordinator) hashAlreadyImported(ctx context.Context, hash string) bool {
	if hash == "" {
		return false
	}
	var one int
	_ = c.db.QueryRowContext(ctx, `SELECT 1 FROM imports WHERE download_hash = ? LIMIT 1`, hash).Scan(&one)
	return one == 1
}

func titleYear(title string, year int) string {
	if year > 0 {
		return fmt.Sprintf("%s (%d)", title, year)
	}
	return title
}

// inheritQuality fills in quality attributes a pack states only once, on the release,
// rather than on every file inside it.
//
// A file that names its own resolution always wins — a pack can hold mixed quality, and
// the file is the more specific claim. Only genuinely-absent fields are borrowed.
func inheritQuality(file, release parser.Release) parser.Release {
	// An inferred resolution (an HDTV file read as SD) yields to one the release states:
	// the files of a "Show S01 720p HDTV" pack are 720p.
	if file.Resolution == "" || (file.ResolutionInferred && release.StatedResolution() != "") {
		file.Resolution, file.ResolutionInferred = release.Resolution, release.ResolutionInferred
	}
	// A source the file only implied (a fansub name that says nothing) yields to one the
	// release states: the episodes of a "[Group] Show (BD 1080p)" batch are BluRay.
	if file.Source == "" || (file.SourceInferred && release.Source != "" && !release.SourceInferred) {
		file.Source, file.SourceInferred = release.Source, release.SourceInferred
	}
	// Codec too: the bitrate-margin gate converts sizes to H.264-equivalent bitrates
	// via codec efficiency, and an x265 pack that states the codec only on the folder
	// had its files' bitrates understated by ~37% — the gate then refused the very
	// upgrade the searcher (which parses the full release name) deliberately grabbed.
	if file.Codec == "" {
		file.Codec = release.Codec
	}
	return file
}

// wantsEpisodeFile decides whether a downloaded file should replace what an episode
// already holds, applying the SAME rule the searcher used when it decided to grab.
//
// series.WantsFile can only compare resolution — it sees a filename and nothing else. But
// a profile may also say "upgrade when a release is at least N Mbps better", and the
// upgrade searcher honours that. With the import gate ignoring it, a bitrate upgrade was
// grabbed, downloaded, and then refused for not raising the resolution: bandwidth spent,
// file discarded, episode unchanged, and free to happen again on the next sweep.
//
// Resolution still governs first — it must never DROP, and a genuine resolution increase
// is always taken unless it's over the profile's bitrate ceiling. The bitrate margin only
// decides the equal-resolution case, which is exactly where the old rule said "no" to
// everything.
//
// fileEpisodes is how many episodes the file holds. Its bytes are shared between them: an
// E01E02 file costed against one episode's runtime read at twice its real bitrate.
func (c *Coordinator) wantsEpisodeFile(ctx context.Context, s series.Series, season, episode int, cand parser.Release, candName string, candBytes int64, fileEpisodes int) bool {
	want, _ := c.episodeGate(ctx, s, season, episode, cand, candName, candBytes, fileEpisodes)
	return want
}

// episodeGate is wantsEpisodeFile, and whether placing the file is the episode's one
// language escape (#137): the placement then records it in the same statement that
// records the file (SupersedeEpisodeFileEscaping), so the escape is spent exactly when it
// is taken — a placement that fails leaves it untaken, and a retry passes again.
func (c *Coordinator) episodeGate(ctx context.Context, s series.Series, season, episode int, cand parser.Release, candName string, candBytes int64, fileEpisodes int) (want, escape bool) {
	res := cand.Resolution
	cur := c.series.CurrentEpisodeFile(ctx, s.ID, season, episode)
	if cur.Path == "" {
		return true, false // nothing there yet
	}
	if _, err := debridpath.Stat(cur.Path); err != nil && !errors.Is(err, debridpath.ErrMissing) {
		return true, false // recorded file is gone from disk — re-import it
	}
	// Served from TorBox and being brought back locally: the local copy is what was asked
	// for, whatever its quality next to TorBox's (debrid_offload.go).
	if c.episodeBringBack(ctx, s.ID, season, episode, cur.Path) {
		return true, false
	}
	// Kept as it is when its profile changed: nothing replaces it on the importer's own
	// initiative. A release the user picked for this episode, an upload or an approved
	// review still can (they skip this gate — see forceRule), and Resume lifts the hold.
	if cur.Held {
		c.log.Info("series import: keeping the episode's file — upgrades are paused for it",
			"series", s.Title, "episode", fmt.Sprintf("S%02dE%02d", season, episode))
		return false, false
	}

	const bytesPerGB = 1 << 30
	candShareGB := float64(candBytes) / bytesPerGB / float64(max(1, fileEpisodes))
	profile := c.effectiveProfile(ctx, s.QualityProfile, "series")
	epLabel := fmt.Sprintf("S%02dE%02d", season, episode)
	// Never replace a file with one over the profile's ceiling — not even for a higher
	// resolution. The searcher already refuses those, so this only catches grabs from
	// before series candidates carried a runtime, or from outside the planner. A first
	// import (nothing there yet) is never refused: something beats nothing.
	if over, why := c.quality.ExceedsCeiling(ctx, profile, candName, candShareGB, cur.RuntimeMin); over {
		c.log.Info("series import: refusing an over-ceiling replacement",
			"series", s.Title, "episode", epLabel, "candidate", candName, "reason", why)
		return false, false
	}

	// The library file is renamed on import, so its name often carries neither the
	// resolution nor the codec. The release it came from does, so prefer that and fall
	// back to the filename.
	curParsed := parser.Parse(filepath.Base(cur.Path))
	if cur.SourceRelease != "" {
		src := parser.Parse(cur.SourceRelease)
		if curParsed.Resolution == "" || (curParsed.ResolutionInferred && src.StatedResolution() != "") {
			curParsed.Resolution = src.Resolution
		}
		if curParsed.Codec == "" {
			curParsed.Codec = src.Codec
		}
	}
	// What Convert's analysis found in the file beats both names: a converted file is
	// AV1 or HEVC whatever it was released as, and its real resolution is known.
	curFile := c.episodeFileOf(ctx, s, season, episode, cur)
	if curFile.Facts != nil {
		probed := quality.ReleaseWithFacts(curParsed, *curFile.Facts)
		curParsed.Resolution, curParsed.Codec = probed.Resolution, probed.Codec
	}
	curRes := curParsed.Resolution
	// An accept the quality rules read as the language escape though this gate reads the
	// resolution as equal or higher — a converted file whose original had the higher
	// resolution, a name the probe contradicts — spends the episode's one escape like the
	// lower-resolution branch below. Every other accept spends nothing.
	escapes := func() bool {
		return cur.SourceRelease != "" && c.quality.IsLanguageEscape(ctx, profile, candName, candShareGB, curFile)
	}
	switch {
	case parser.ResolutionRank(res) > parser.ResolutionRank(curRes):
		return true, escapes() // a real resolution upgrade
	case parser.ResolutionRank(res) < parser.ResolutionRank(curRes):
		// Never downgrade — but for the one downgrade the upgrade sweep grabs (#137): a
		// file whose every audio language the profile avoids, for a release in a language
		// it wants. Judged on the recorded release, like the quality verdict below, and on
		// the name this file is recorded under: a file whose name doesn't say the wanted
		// language would read as avoided again once placed, and be replaced again.
		// At most once per episode, ever: the placement records it (episodeGate).
		if cur.SourceRelease != "" && c.quality.IsLanguageUpgrade(ctx, profile, candName, candShareGB, curFile) {
			c.log.Info("series import: replacing a higher-resolution file — it has only audio languages the profile avoids, and this one has a language it wants",
				"series", s.Title, "episode", epLabel,
				"current", cur.SourceRelease, "candidate", candName)
			return true, true
		}
		return false, false
	}

	// Equal resolution. Two ways to win, and they're the same two the SEARCHER uses in
	// UpgradeCandidate — the profile resolved identically, so a release it chose can't be
	// turned away on arrival. That mismatch cost a full download and then left the torrent
	// seeding in the client, which froze the show's sweeps for as long as it sat there.
	// A converted file is measured as what it was before Convert shrank it, or the release
	// it came from (or another group's of the same size) passes as a big bitrate upgrade.
	curEncode := quality.Encode{SizeGB: float64(cur.SizeBytes) / bytesPerGB, Codec: curParsed.Codec}
	if orig, ok := curFile.OriginalEncode(); ok {
		curEncode = orig
	}
	// The bitrate margin reads no language, so under a profile that avoids one it never
	// puts a release whose name says only avoided languages over a file that isn't
	// all-avoided (#137) — the sweep's intoAvoid would never have grabbed it as an upgrade,
	// and it would leave the language escape's Italian file English again. The quality
	// verdict below still judges it, as the sweep does.
	// Nor, under a "Replace for: language" profile, one that meets its audio languages
	// worse than the file (#125): the sweep would upgrade the language back.
	if !c.quality.IntoAvoidedLanguage(ctx, profile, candName, curFile) &&
		!c.quality.LosesLanguage(ctx, profile, candName, candShareGB, curFile) && c.quality.IsBitrateUpgrade(ctx, profile,
		quality.Encode{SizeGB: candShareGB, Codec: cand.Codec},
		curEncode, cur.RuntimeMin) {
		c.log.Info("series import: replacing an equal-resolution file — the profile's bitrate margin is met",
			"series", s.Title, "episode", epLabel,
			"current_gb", float64(cur.SizeBytes)/bytesPerGB, "candidate_gb", candShareGB)
		return true, escapes()
	}
	// Scoring needs the release the current file came FROM. The library file is renamed to
	// a tagless scheme, so scoring its name would rate every candidate an upgrade and
	// re-import the same episode forever — the loop upgradeSeries guards against the same
	// way. Without it, fall through to the resolution/bitrate answer above.
	if cur.SourceRelease != "" && c.quality.IsQualityUpgrade(ctx, profile,
		candName, candShareGB, curFile) {
		c.log.Info("series import: replacing an equal-resolution file — it scores higher on this profile",
			"series", s.Title, "episode", epLabel,
			"current", cur.SourceRelease, "candidate", candName)
		return true, escapes()
	}
	return false, false
}

// repairSourceRelease upgrades an episode's recorded source release when the stored one
// carries no resolution and a better name is available.
//
// Only ever adds information: if the stored name already states a resolution it's left
// alone, since it's the faithful record of what the file actually came from.
func (c *Coordinator) repairSourceRelease(ctx context.Context, s series.Series, ei *library.EpisodeImport, contentPath string, release parser.Release) {
	better := filepath.Base(ei.SourcePath)
	if parser.Parse(better).StatedResolution() == "" {
		if release.StatedResolution() == "" {
			return // nothing better to record
		}
		better = filepath.Base(contentPath)
	}
	for _, ep := range episodesOf(ei) {
		rs, re := c.series.ResolveEpisode(ctx, s.ID, ei.Season, ep)
		cur := c.series.CurrentEpisodeFile(ctx, s.ID, rs, re)
		if parser.Parse(cur.SourceRelease).StatedResolution() != "" {
			continue // already records a resolution — leave the faithful record alone
		}
		if err := c.series.SetEpisodeSourceRelease(ctx, s.ID, rs, re, better); err != nil {
			continue
		}
		c.log.Info("series import: recorded the release name for an already-imported episode",
			"series", s.Title, "episode", fmt.Sprintf("S%02dE%02d", rs, re), "source_release", better)
	}
}

// warnAnimeTitleMismatch surfaces — without ever moving anything — an anime file whose own
// episode title disagrees with the episode its number resolved to.
//
// Anime is placed by absolute number and TheXEM, and has no title safety net:
// correctRefsByTitle deliberately skips it, because fansub titles are romanized too
// inconsistently to place by. But that also means a release whose absolute scheme diverges
// from TVDB's (a group counting recaps TVDB doesn't, say) would be renamed to the wrong
// episode in silence. So when a fansub file DOES carry a title and it clearly doesn't match
// the resolved episode, log a warning to make a suspected misnumber visible. It never
// re-places the file — the title isn't trustworthy enough to act on, only to flag.
func (c *Coordinator) warnAnimeTitleMismatch(ctx context.Context, s series.Series, fileName string, refs []series.EpisodeRef) {
	if !s.IsAnime() || len(refs) != 1 {
		return // scoped to a single clear placement; packs/multi-refs are out of scope
	}
	fileTitle := parser.EpisodeTitleFrom(fileName)
	if fileTitle == "" {
		return // most fansub files carry no title — nothing to check against
	}
	got := c.series.EpisodeTitle(ctx, s.ID, refs[0].Season, refs[0].Episode)
	if got == "" || titlesAlike(fileTitle, got) {
		return
	}
	c.log.Warn("series import: anime file's title doesn't match the episode its number resolved to — the release may number episodes differently than TVDB; verify this placement",
		"series", s.Title, "file", fileName, "file_title", fileTitle,
		"resolved_to", fmt.Sprintf("S%02dE%02d", refs[0].Season, refs[0].Episode), "resolved_title", got)
}

// correctRefsByTitle re-points a file at the episode its own TITLE identifies, when the
// number it carries resolves somewhere else.
//
// Metadata sources genuinely disagree about episode numbering. TMDB merges Parks and
// Recreation's two-part "London" into one 44-minute episode 1; TVDB — which nearly every
// release is numbered against — splits it into episodes 1 and 2. Everything after it is
// therefore one slot apart, so a release numbered 6x03 lands on TMDB's episode 3 when it
// is really TMDB's episode 2, and the whole rest of the season shifts with it.
//
// The number is ambiguous between sources; the title is not. When a file names an episode
// and exactly one episode in that season carries that title, the title wins.
//
// Deliberately conservative: it needs a title in the filename, a unique match, and does
// nothing when the resolved episode already agrees. Most releases carry no title at all
// and are untouched.
func (c *Coordinator) correctRefsByTitle(ctx context.Context, s series.Series, fileName string, refs []series.EpisodeRef) []series.EpisodeRef {
	if len(refs) == 0 {
		return refs
	}
	// Anime is resolved through absolute numbering and TheXEM scene maps, which are
	// purpose-built and far more authoritative than a fuzzy title match — and fansub
	// titles are romanized inconsistently, so they'd match badly. Leave that path alone.
	if s.IsAnime() {
		return refs
	}
	// Single-episode files only. A multi-episode file spans several metadata episodes and
	// its one title can legitimately match just the first of them — "Space House" against
	// TMDB's "Space House (1)" — so acting on that would collapse a file covering four
	// episodes down to one and lose the other three.
	//
	// The shifted season still comes out right without it: the two-part file keeps its
	// number-derived episodes, and the correctly-titled single that belongs on the second
	// of those supersedes it a moment later.
	if len(refs) != 1 {
		return refs
	}
	fileTitle := parser.EpisodeTitleFrom(fileName)
	if fileTitle == "" {
		return refs // no title to reason from
	}
	season := refs[0].Season
	titles := c.series.SeasonEpisodeTitles(ctx, s.ID, season)
	if len(titles) == 0 {
		return refs
	}

	var match int
	hits := 0
	for num, t := range titles {
		if titlesAlike(fileTitle, t) {
			match, hits = num, hits+1
		}
	}
	if hits != 1 {
		return refs // ambiguous or unknown — the number is all we have
	}
	if refs[0].Episode == match {
		return refs // already right
	}
	// Logged by the import once it knows the move holds up across the whole download.
	return []series.EpisodeRef{{Season: season, Episode: match}}
}

// resolvedVideo is one video of a series download with the episodes it will be placed on.
// numbered is what its own numbering resolved to; byTitle says its episode title moved it
// off that (correctRefsByTitle).
type resolvedVideo struct {
	v        library.FoundVideo
	rel      parser.Release
	refs     []series.EpisodeRef
	numbered []series.EpisodeRef
	byTitle  bool
	// parts: the files of one episode the release split in two or three, in order, to be
	// joined into one (splitparts.go). v is then the first of them, with all their sizes.
	parts []library.FoundVideo
	// byShift: moved off its number by the parts before it in the season, not by its title.
	byShift bool
	// beyond: its number is one the show doesn't have (refs is empty). Counted as
	// unresolved unless the parts before it in the season account for it: a release that
	// counts an episode's two parts as two numbers its last episode one past the season.
	beyond bool
}

// titleConflict reports, in words for Needs you, whether placing a download by its
// episode titles would put two of its files on one episode. "" means it holds up.
//
// A title moves a file only on the evidence of the metadata's episode list, and that list
// can be wrong: Nobody Wants This S03 dropped all at once while the metadata still had its
// pre-release listing, so "S03E04 Brian's Wedding" moved onto E05 — whose own file, "S03E05
// The Love Card", then found E05 taken and was skipped. Two episodes got the wrong file and
// two got none. One
// file can't show that the listing is stale; its siblings can. When a file moved by its
// title lands on an episode another file of the download also claims, the title and the
// numbers disagree and neither is safe to act on.
//
// Not a conflict: a pack shifted as a whole (every moved file lands where nothing else
// does), and the second half of a two-part file. Parks and Recreation's "6x01 & 6x02 -
// London" keeps both its numbers while TMDB counts London once, so "6x03" moves onto
// episode 2 beside it — the shape title placement exists for, unchanged here. Two copies of
// one episode aren't a title disagreement either, whether they keep their number or move
// together by their title (a REPACK beside the original): the quality gate chooses between
// them as before.
func (c *Coordinator) titleConflict(ctx context.Context, s series.Series, files []resolvedVideo) string {
	byRef := map[series.EpisodeRef][]int{}
	var order []series.EpisodeRef
	for i, f := range files {
		for j, ref := range f.refs {
			if j > 0 {
				continue // a multi-episode file's later halves (see above)
			}
			if byRef[ref] == nil {
				order = append(order, ref)
			}
			byRef[ref] = append(byRef[ref], i)
		}
	}
	var clashes []string
	for _, ref := range order {
		claimants := byRef[ref]
		if len(claimants) < 2 {
			continue
		}
		moved := -1
		for _, i := range claimants {
			if files[i].byTitle {
				moved = i
				break
			}
		}
		if moved < 0 {
			continue // all by number: copies of one episode, for the gate
		}
		for _, i := range claimants {
			// Another copy of the moved file (a REPACK or PROPER beside it, numbered the same)
			// moved with it: one episode twice, which the quality gate chooses between.
			if i != moved && !sameRefs(files[i].numbered, files[moved].numbered) {
				clashes = append(clashes, c.describeTitleClash(ctx, s, ref, files[moved], files[i]))
			}
		}
	}
	if len(clashes) == 0 {
		return ""
	}
	const shown = 3
	more := ""
	if len(clashes) > shown {
		more = fmt.Sprintf(" (and %d more)", len(clashes)-shown)
		clashes = clashes[:shown]
	}
	return fmt.Sprintf("The episode titles in this download's filenames disagree with the show's episode list, so its files can't be placed safely: %s%s. "+
		"The episode list may be out of date — refresh the show, or map the files to episodes by hand.",
		strings.Join(clashes, "; "), more)
}

// describeTitleClash says how two files of one download both came to claim ref: moved by
// its title, other by its number (or title).
func (c *Coordinator) describeTitleClash(ctx context.Context, s series.Series, ref series.EpisodeRef, moved, other resolvedVideo) string {
	reading := func(f resolvedVideo) string {
		name := filepath.Base(f.v.Path)
		if t := parser.EpisodeTitleFrom(name); t != "" {
			return fmt.Sprintf("%s (numbered %s, titled %q)", name, refsLabel(f.numbered), t)
		}
		return fmt.Sprintf("%s (numbered %s)", name, refsLabel(f.numbered))
	}
	how := "by its number"
	if other.byTitle {
		how = "by its title"
	}
	target := refsLabel([]series.EpisodeRef{ref})
	if t := c.series.EpisodeTitle(ctx, s.ID, ref.Season, ref.Episode); t != "" {
		target = fmt.Sprintf("%s %q", target, t)
	}
	return fmt.Sprintf("%s would go to %s by its title, which %s also claims %s", reading(moved), target, reading(other), how)
}

// titleConflictRefreshEvery is how often one download whose titles and numbers disagree may
// have its show refreshed for it.
const titleConflictRefreshEvery = time.Hour

// refreshForTitleConflict refreshes a show's metadata once before its download is held for
// a title disagreement, and reports whether it did — the import is then worth retrying.
//
// The disagreement is nearly always an episode list from before the season was out: Nobody
// Wants This S03's listing was corrected later the same day. A fresh listing lets the pack
// import as it is instead of waiting on a person. At most once an hour per download, so a
// disagreement that a refresh doesn't settle never asks the metadata source every sweep.
// It runs between the two imports, in no transaction, under the series module's own
// per-show lock, the way an import's refresh for a not-yet-listed episode does.
func (c *Coordinator) refreshForTitleConflict(ctx context.Context, s series.Series, hash, name string) bool {
	now := c.clock()
	c.unmatchedMu.Lock()
	if last, ok := c.titleRefreshed[hash]; ok && now.Sub(last) < titleConflictRefreshEvery {
		c.unmatchedMu.Unlock()
		return false
	}
	if c.titleRefreshed == nil {
		c.titleRefreshed = map[string]time.Time{}
	}
	c.titleRefreshed[hash] = now
	c.unmatchedMu.Unlock()
	c.log.Info("series import: episode titles and numbers disagree — refreshing the show's episode list before holding it",
		"series", s.Title, "release", name)
	_, rr, err := c.series.Refresh(ctx, s.ID, series.RefreshOptions{})
	if err == nil {
		err = rr.FetchErr // the source couldn't be read: the listing is as stale as it was
	}
	if err != nil {
		c.log.Warn("series import: refresh failed — holding the download as it is", "series", s.Title, "err", err)
		return false
	}
	return true
}

// sameRefs reports whether a and b are the same episodes in the same order.
func sameRefs(a, b []series.EpisodeRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// refEpisodes is refs' episode numbers, for logs.
func refEpisodes(refs []series.EpisodeRef) []int {
	out := make([]int, len(refs))
	for i, r := range refs {
		out[i] = r.Episode
	}
	return out
}

// minPrefixTitleLen is how much of a title must be present before a PREFIX counts as a
// match. Releases truncate long titles, so a prefix has to be allowed — but "Go" is a
// prefix of "Go Big or Go Home", and acting on that would move a file onto an episode it
// has nothing to do with. Long enough to be evidence, short enough to accept a real
// truncation.
const minPrefixTitleLen = 12

// titlesAlike reports whether a filename's episode title and a metadata title name the
// same episode. Punctuation, case and accents differ freely between the two and none of
// that is a real disagreement.
//
// This decides where a file is PLACED, so it errs toward saying no. An empty side means
// no evidence, not a match — an episode whose title is punctuation only ("!!!") normalizes
// to nothing, and treating that as alike made it match every file in the season.
//
// Episode titles keep their bracketed parts ("The Return (Part 1)" is not "(Part 2)"),
// so this joins parser.TitleWords rather than using the bracket-dropping titleKey.
func titlesAlike(a, b string) bool {
	ka, kb := strings.Join(parser.TitleWords(a), ""), strings.Join(parser.TitleWords(b), "")
	if ka == "" || kb == "" {
		return false // nothing to compare — not evidence of anything
	}
	if ka == kb {
		return true
	}
	short, long := ka, kb
	if len(short) > len(long) {
		short, long = long, short
	}
	return len(short) >= minPrefixTitleLen && strings.HasPrefix(long, short)
}
