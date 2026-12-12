package jobs

import "strings"

// kindLabels names the kinds of work in words, for whoever shows jobs to people (Recent
// jobs, the sidebar's running-jobs list, the job.updated event). A kind missing here is
// spelled out from its key ("movie.media-backfill" → "Movie media backfill"); a test in
// internal/httpapi reads the source so a kind the code submits can't go without one.
var kindLabels = map[string]string{
	"movie.search":              "Search for a movie",
	"movie.upgrade":             "Look for a better release",
	"movie.regrab":              "Replace a movie download",
	"movie.scan":                "Scan the movies folder",
	"movie.organize":            "Organise movie files",
	"movie.media-backfill":      "Read movie file details",
	"series.search":             "Search for a show",
	"series.grab-scope":         "Grab episodes",
	"series.regrab-episode":     "Replace an episode",
	"series.scan":               "Scan the TV folder",
	"series.refresh-all":        "Refresh every show",
	"series.import-folder":      "Import a show's folder",
	"series.numbering-apply":    "Apply new episode numbering",
	"book.search":               "Search for a book",
	"book.search-version":       "Search for a book edition",
	"book.merge-audiobook":      "Merge audiobook editions",
	"books.scan":                "Scan the books folder",
	"books.backfill-series":     "Fill in book series",
	"books.add-author-search":   "Search an author's books",
	"books.refresh-new":         "Look for new books in a series",
	"books.search-missing":      "Search for missing books",
	"books.upgrade":             "Look for better book releases",
	"album.search":              "Search for an album",
	"music.scan":                "Scan the music folder",
	"album.edition":             "Switch an album's edition",
	"download.block":            "Block a download and search again",
	"download.failover":         "Replace a stalled download",
	"review.import":             "Import a reviewed download",
	"download.import":           "Import a download Arrmada didn't grab",
	"review.map":                "Import a reviewed download", // older rows: mapping imports are review.import now
	"indexer.caps":              "Read Prowlarr's indexer capabilities",
	"health.check":              "Run health checks",
	"library.apply-folders":     "Apply new library folders",
	"convert.reindex":           "Re-read the Convert library",
	"subtitles.sync-check":      "Check subtitle timing",
	"requests.import-overseerr": "Import from Overseerr",
	"request.preview":           "Check what a request would grab",
	"insights.import-tautulli":  "Import from Tautulli",
	"insights.remove-import":    "Remove a Tautulli import",
	"insights.remove-overlaps":  "Remove overlapping plays",
	"audioserver.warm":          "Prepare the audiobook server",
	"kindle.send":               "Send to Kindle",
	"book.organize":             "Organise book files",
	"music.organize":            "Organise music files",
	"music.retag":               "Retag an album",
	"music.search-missing":      "Search for missing albums",
	"artist.search":             "Search for an artist's albums",
	"import.arr":                "Import from Radarr or Sonarr",
	"library.move":              "Move to another library folder",
	"subtitles.sync-fix":        "Fix subtitle timing",
	"subtitles.sync-fix-series": "Fix a show's subtitle timing",
	"debrid.torbox_pick":        "Take from TorBox",
	"debrid.delete_local":       "Delete (Locally)",
	"debrid.delete_local_bulk":  "Delete (Locally) on a selection",
	"debrid.sweep":              "Check the library on TorBox",
	"task":                      "Run now", // scheduler.JobKind: a task's Run now
}

// KindLabel is a job kind in words.
func KindLabel(kind string) string {
	if l, ok := kindLabels[kind]; ok {
		return l
	}
	s := strings.NewReplacer(".", " ", "-", " ", "_", " ").Replace(kind)
	if s == "" {
		return "Background work"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// Labelled reports whether a kind has words of its own (not spelled out from its key).
func Labelled(kind string) bool {
	_, ok := kindLabels[kind]
	return ok
}
