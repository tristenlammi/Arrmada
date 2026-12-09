// Package httpapi wires Arrmada's HTTP surface: a versioned JSON API plus the
// embedded web UI, both served from one port. M0 ships the skeleton — health,
// status, request logging, and panic recovery — that later modules hang off.
package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/tristenlammi/arrmada/internal/apikeys"
	"github.com/tristenlammi/arrmada/internal/applog"
	"github.com/tristenlammi/arrmada/internal/attention"
	"github.com/tristenlammi/arrmada/internal/audioserver"
	"github.com/tristenlammi/arrmada/internal/auth"
	"github.com/tristenlammi/arrmada/internal/automation"
	"github.com/tristenlammi/arrmada/internal/backup"
	"github.com/tristenlammi/arrmada/internal/books"
	"github.com/tristenlammi/arrmada/internal/buildinfo"
	"github.com/tristenlammi/arrmada/internal/config"
	"github.com/tristenlammi/arrmada/internal/connstatus"
	"github.com/tristenlammi/arrmada/internal/convert"
	"github.com/tristenlammi/arrmada/internal/debrid"
	"github.com/tristenlammi/arrmada/internal/download"
	"github.com/tristenlammi/arrmada/internal/eventbus"
	"github.com/tristenlammi/arrmada/internal/flaresolverr"
	"github.com/tristenlammi/arrmada/internal/health"
	"github.com/tristenlammi/arrmada/internal/indexer"
	"github.com/tristenlammi/arrmada/internal/insights"
	"github.com/tristenlammi/arrmada/internal/issues"
	"github.com/tristenlammi/arrmada/internal/jellyfinsvc"
	"github.com/tristenlammi/arrmada/internal/kepub"
	"github.com/tristenlammi/arrmada/internal/libfolders"
	"github.com/tristenlammi/arrmada/internal/library"
	"github.com/tristenlammi/arrmada/internal/mediaserver"
	"github.com/tristenlammi/arrmada/internal/metadata"
	"github.com/tristenlammi/arrmada/internal/movies"
	"github.com/tristenlammi/arrmada/internal/music"
	"github.com/tristenlammi/arrmada/internal/notify"
	"github.com/tristenlammi/arrmada/internal/plexscan"
	"github.com/tristenlammi/arrmada/internal/push"
	"github.com/tristenlammi/arrmada/internal/quality"
	"github.com/tristenlammi/arrmada/internal/realtime"
	"github.com/tristenlammi/arrmada/internal/recyclebin"
	"github.com/tristenlammi/arrmada/internal/requests"
	"github.com/tristenlammi/arrmada/internal/safego"
	"github.com/tristenlammi/arrmada/internal/scheduler"
	"github.com/tristenlammi/arrmada/internal/series"
	"github.com/tristenlammi/arrmada/internal/settings"
	"github.com/tristenlammi/arrmada/internal/store"
	"github.com/tristenlammi/arrmada/internal/subtitles"
	"github.com/tristenlammi/arrmada/internal/updatecheck"
	"github.com/tristenlammi/arrmada/internal/webui"
)

// Deps bundles everything the HTTP layer needs. Grouping them keeps New's
// signature stable as more subsystems come online.
type Deps struct {
	Config    config.Config
	Log       *slog.Logger
	Store     *store.Store
	Bus       *eventbus.Bus
	Auth      *auth.Service
	Realtime  *realtime.Hub
	Indexers  *indexer.Service
	Downloads *download.Service
	// DiskGuard holds downloads while the downloads volume is too full. Optional:
	// nil simply means the health panel can't report on it.
	DiskGuard  *download.DiskGuard
	Library    *library.Manager
	Movies     *movies.Service
	Quality    *quality.Service
	Settings   *settings.Service
	Automation *automation.Coordinator
	Notify     *notify.Service
	Series     *series.Service
	Requests   *requests.Service
	Discovery  metadata.DiscoveryProvider
	Ratings    metadata.RatingProvider
	Books      *books.Service
	Music      *music.Service
	// MusicBrainz is the process's one MusicBrainz client, for its Settings card (address,
	// Test, cache size). nil: the card reports it isn't available.
	MusicBrainz *metadata.MusicBrainz
	Subtitles   *subtitles.Service
	Convert     *convert.Service
	Insights    *insights.Service
	Push        *push.Service
	Recycle     *recyclebin.Service
	Logs        *applog.Ring
	APIKeys     *apikeys.Store
	// LogLevel is the level every log line is checked against; the Logs page raises it
	// for a while (GET/PUT /logs/level). nil = the level can't be changed from the app.
	LogLevel *applog.LevelSwitch
	// Resolver checks the hosts in requesters' Apprise URLs (nil: the system resolver).
	Resolver notify.Resolver
	// FlareSolverr, whose URL is the "flaresolverr" API key (read on every use).
	FlareSolverr *flaresolverr.Client
	// ConnStatus is the integration status tracker the indexers and download clients
	// record into; Settings → Connections reads it, and records the Tests it runs for
	// Prowlarr and the metadata keys. nil = nothing recorded, every card "unknown".
	ConnStatus *connstatus.Tracker
	// KeyVerifiers back the API key Test button, by key id: each makes one real request
	// with candidate (a value typed and not yet saved) or, when that's empty, the saved
	// key, and answers in words. Built in main; the saved Hardcover key is tested through
	// Books (search and fetch too), a typed one through its entry here.
	KeyVerifiers map[string]func(ctx context.Context, candidate string) (string, error)
	// SubtitleLoginVerifier is the OpenSubtitles Test with a username and password typed
	// alongside the key (first-run setup): each empty one means the saved value. nil = a
	// typed login can't be tested.
	SubtitleLoginVerifier func(ctx context.Context, key, username, password string) (string, error)
	// Kepub converts EPUBs for Kobo's stock reader on demand (the shelf's Kobo download and
	// the OPDS feeds). nil = no KEPUBs: everyone gets the EPUB.
	Kepub *kepub.Service
	// The audiobook server for listening apps, and its listener.
	AudioServer  *audioserver.Server
	AudioManager *audioserver.Manager
	// Restart shuts the app down cleanly so Docker's restart policy starts it again
	// (first-run setup uses it to apply new library folders). nil = not offered.
	Restart func()
	// Snapshot copies the database to <data>/backups/arrmada-<kind>-<UTC>.db before an
	// action that erases data a backup is the only way back from (deleting a user takes
	// their audiobook places with it). nil = no copy possible, so those actions refuse.
	Snapshot func(ctx context.Context, kind string) (string, error)
	// RunGroup holds the work requests start in the background: it carries the run
	// context that shutdown cancels and names whatever is still going at exit. nil (tests)
	// runs that work panic-safe but untracked.
	RunGroup *safego.Group
	// Backups makes the nightly and manual database copies. nil = no backups wired: the
	// manual action answers 503 and the health panel says nothing about them.
	Backups *backup.Service
	// Updates is the "Update available" check on System → Status. nil = Status says
	// nothing about updates and its routes answer 503.
	Updates *updatecheck.Checker
	// Health holds the background health checks; New registers the ones built from these
	// deps, and /health/system serves its cached results. nil = an empty, healthy report.
	Health *health.Registry
	// OnFoldersChanged runs in the background after Settings → Library saves folders
	// whose resolved path changed ("movies", "downloads", …), with a context that
	// outlives the request but not shutdown. Everything else reads the folders live;
	// this is for what has to be told, like qBittorrent's default save path. nil = none.
	OnFoldersChanged func(ctx context.Context, changed []string)
	// Scheduler runs the recurring tasks; the Tasks API reads and triggers it. nil = the
	// task list is empty and Run now answers 503.
	Scheduler *scheduler.Scheduler
	// Jobs runs and records the work requests start (searches, scans, imports). nil
	// (tests, tools) runs that work untracked on the run group instead.
	Jobs JobRunner
	// Attention is the Needs-you feed: GET /attention serves its snapshot (the services
	// whose changes it reports kick its refresh themselves). nil = an empty, stale answer.
	Attention *attention.Service
	// PlexScan tells Plex which folder changed; the Plex settings card reads and edits
	// its toggle and path mappings. nil = the card's routes answer 503.
	PlexScan *plexscan.Scanner
	// PlexLinks finds titles in Plex for Watch on Plex links. nil = no links anywhere.
	PlexLinks PlexLinker
	// Jellyfin is the Jellyfin connection (its card on Connections, its health check).
	// nil = its routes answer 503 and it has no card.
	Jellyfin *jellyfinsvc.Service
	// JellyfinScan tells Jellyfin which folder changed (its own switch and path mappings).
	// nil = the scan routes answer 503.
	JellyfinScan *plexscan.Scanner
	// Debrid is TorBox as a second source (docs/roadmap/DEBRID.md); off unless an admin
	// turns it on. nil = its card says it isn't available and its routes answer 503/404.
	Debrid *debrid.Service
	// DebridDAV is Arrmada's read-only WebDAV of linked TorBox files (internal/debrid/dav),
	// what rclone mounts at /mnt/debrid/arrmada. It answers 404 while debrid is Off.
	DebridDAV http.Handler
	// MediaServers is every media server (Plex, then Jellyfin) for features that work
	// with whichever is connected. nil = none.
	MediaServers *mediaserver.Registry
	// HomeServer is the media server a person watches on: their Watch links lead with it.
	// nil = Plex first for everyone.
	HomeServer func(ctx context.Context, userID int64) mediaserver.Kind
	// ImportFailures is every download whose import has failed and will be retried (the
	// movie importer's and the series sweep's), for the queue's Finishing stages. nil =
	// the movie importer's alone (Library.Failures).
	ImportFailures func() []library.FailureInfo
	// Issues is "Report a problem" (Requests → Issues). nil = reporting answers 503.
	Issues *issues.Service
	// Folders is the extra Movies and TV library folders (Settings → Library). nil = one
	// folder per library: no folder pickers, and the folder routes answer 503.
	Folders *libfolders.Service
	// FolderMover moves a title's files to another folder of its library (a job). nil =
	// "Move to folder" answers 503.
	FolderMover *libfolders.Mover
	// SeriesByTVDB finds a show's TMDB id from its TVDB id (TMDB's /find), for bringing a
	// Sonarr library over. nil = Sonarr shows without a TMDB id can't be matched.
	SeriesByTVDB func(ctx context.Context, tvdbID int) (int, error)
}

type api struct {
	deps          Deps
	start         time.Time
	loginLimiter  *loginLimiter // throttles auth attempts (login/setup/plex-pin)
	codeLimit     *codeLimiter  // two-factor code attempts per account (twofactor_limit.go)
	icsLimiter    *loginLimiter // throttles calendar feed fetches per address (calendar_ics.go)
	widgetLimiter *loginLimiter // throttles wrong dashboard widget keys per address (widget.go)
	picker        pickerGate    // manual-import folder walks running at once (importpicker.go)
	// keySprayLimiter is the per-address ceiling on wrong personal API keys (auth.go).
	keySprayLimiter *loginLimiter
	plexPins        *plexPinGuard // which browser (and account) started each Plex PIN
	jfQC            *jfQCGuard    // Jellyfin Quick Connect requests in flight (their secrets stay here)
	// turns lets one password check at a time through per address and username; appKnown and
	// appWrong are the app sign-ins' known addresses and counted wrong passwords (signinguard.go).
	turns    *turnGate
	appKnown *knownAddrs
	appWrong *wrongSeen
	// transfers caches the downloads feed's title cards and requester names (transfers.go).
	transfers transferCache
	// wanted caches Activity → Wanted's answer (wantedcache.go).
	wanted wantedCache
	// kindle counts each person's Send to Kindle emails today (kindle.go).
	kindle kindleQuota
	// handImports remembers what each running Needs-you import was asked to do (handimport.go).
	handImports handImports
	// widget keeps the dashboard widget's answer and its disk reading (widget.go).
	widget widgetRuntime
	// search is the command palette's title index (search.go).
	search searchIndex
}

// New builds the HTTP server: JSON API routes, the embedded UI (with SPA
// fallback), and the middleware chain (recover → log → mux).
func New(d Deps) *http.Server {
	a := &api{deps: d, start: time.Now(), loginLimiter: newLoginLimiter(10, 15*time.Minute), codeLimit: newCodeLimiter(), icsLimiter: newLoginLimiter(icsPerMinute, time.Minute), widgetLimiter: newLoginLimiter(widgetFailMax, time.Minute), keySprayLimiter: newLoginLimiter(keySprayMax, 15*time.Minute), plexPins: newPlexPinGuard(), jfQC: newJFQCGuard(),
		turns: newTurnGate(), appKnown: newKnownAddrs(), appWrong: newWrongSeen()}

	// The listening apps' sign-in shares the e-readers' limits and keys (appsignin.go).
	if d.AudioServer != nil {
		d.AudioServer.SetThrottle(appSignIn{a})
	}

	rt := newRouter(a)
	a.registerRoutes(rt)
	if d.Health != nil {
		a.registerHealthChecks(d.Health)
	}
	// Files the daily music file check finds gone may only be renamed: it queues a scan,
	// which links them again (MUS-15).
	if d.Automation != nil {
		d.Automation.SetMusicRescan(a.musicScanFollowUp)
	}

	// Chain: recover → authenticate (resolves the user) → external gate (LAN vs
	// outside) → log → gzip for larger JSON → routes.
	handler := a.recoverPanics(a.securityHeaders(a.authenticate(a.externalGate(a.logRequests(a.compressJSON(rt))))))

	return &http.Server{
		Addr:              d.Config.Addr(),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Keep idle keep-alive connections open well past the UI's 3s poll so the
		// server never closes a connection the browser is about to reuse (which
		// surfaces as a spurious "failed to fetch").
		IdleTimeout: 120 * time.Second,
	}
}

// registerRoutes is the route table. mux is the scoped router, not a bare ServeMux:
// its HandleFunc only takes a guard (public, signedIn or requireRole), so every route
// says who may call it. Anything that isn't part of the requester-facing surface is
// staff (requireRole(auth.RoleManager, …)) or admin; testdata/routes.golden lists the
// result.
func (a *api) registerRoutes(mux *router) {
	mux.HandleFunc("GET /api/health", a.public(a.handleHealth).ext())
	mux.HandleFunc("GET /api/v1/health/system", a.requireRole(auth.RoleManager, a.handleSystemHealth))
	mux.HandleFunc("GET /api/v1/status", a.public(a.handleStatus).ext())
	mux.HandleFunc("GET /api/v1/dashboard", a.requireRole(auth.RoleManager, a.handleDashboard))
	// The Needs-you snapshot behind the sidebar badges and the Dashboard card: staff only
	// (a requester's shell shows none of these counts), served from memory.
	mux.HandleFunc("GET /api/v1/attention", a.requireRole(auth.RoleManager, a.handleAttention))

	// App preferences. API keys are the owner's credentials for outside services, so
	// only an admin sees or changes them. Managers keep the settings they need day to
	// day; handleUpdateSettings refuses them the admin-only fields.
	mux.HandleFunc("GET /api/v1/apikeys", a.requireRole(auth.RoleAdmin, a.handleGetAPIKeys))
	mux.HandleFunc("PUT /api/v1/apikeys/{id}", a.requireRole(auth.RoleAdmin, a.handleSetAPIKey))
	mux.HandleFunc("DELETE /api/v1/apikeys/{id}", a.requireRole(auth.RoleAdmin, a.handleClearAPIKey))
	mux.HandleFunc("POST /api/v1/apikeys/{id}/test", a.requireRole(auth.RoleAdmin, a.handleTestAPIKey))
	mux.HandleFunc("GET /api/v1/settings", a.requireRole(auth.RoleManager, a.handleGetSettings))
	mux.HandleFunc("PUT /api/v1/settings", a.requireRole(auth.RoleManager, a.handleUpdateSettings))
	// The read-only seed check beside the global seed goal (Settings → Downloads, admin).
	mux.HandleFunc("GET /api/v1/seeding/check", a.requireRole(auth.RoleAdmin, a.handleSeedCheck))
	// Outgoing email (Send to Kindle): a mail login, so admin-only like the API keys.
	mux.HandleFunc("GET /api/v1/settings/smtp", a.requireRole(auth.RoleAdmin, a.handleGetSMTP))
	mux.HandleFunc("PUT /api/v1/settings/smtp", a.requireRole(auth.RoleAdmin, a.handleSetSMTP))
	mux.HandleFunc("DELETE /api/v1/settings/smtp", a.requireRole(auth.RoleAdmin, a.handleClearSMTP))
	mux.HandleFunc("POST /api/v1/settings/smtp/test", a.requireRole(auth.RoleAdmin, a.handleTestSMTP))
	// MusicBrainz: the server (public or a self-hosted mirror on the LAN), a mirror's rate
	// and the User-Agent contact. An address Arrmada will call is the owner's call.
	mux.HandleFunc("GET /api/v1/settings/musicbrainz", a.requireRole(auth.RoleAdmin, a.handleGetMusicBrainz))
	mux.HandleFunc("PUT /api/v1/settings/musicbrainz", a.requireRole(auth.RoleAdmin, a.handleSetMusicBrainz))
	mux.HandleFunc("POST /api/v1/settings/musicbrainz/test", a.requireRole(auth.RoleAdmin, a.handleTestMusicBrainz))
	// Library folders + filesystem browser (in-app folder picker). Managers can read the
	// folders (Settings → Library shows them, and they scan from there) but only an admin
	// may move a library or walk the host's filesystem.
	mux.HandleFunc("GET /api/v1/system/library", a.requireRole(auth.RoleManager, a.handleGetLibraryPaths))
	mux.HandleFunc("PUT /api/v1/system/library", a.requireRole(auth.RoleAdmin, a.handleSetLibraryPaths))
	mux.HandleFunc("GET /api/v1/system/library/check", a.requireRole(auth.RoleAdmin, a.handleCheckLibraryFolder))
	// Extra Movies and TV folders: staff read them (pickers on add/approve/detail), only
	// admins change them, like every folder setting.
	mux.HandleFunc("GET /api/v1/library/folders", a.requireRole(auth.RoleManager, a.handleLibraryFolders))
	mux.HandleFunc("GET /api/v1/library/folders/suggest", a.requireRole(auth.RoleManager, a.handleSuggestFolder))
	mux.HandleFunc("POST /api/v1/system/library/folders", a.requireRole(auth.RoleAdmin, a.handleAddLibraryFolder))
	mux.HandleFunc("PUT /api/v1/system/library/folders/order", a.requireRole(auth.RoleAdmin, a.handleOrderLibraryFolders))
	mux.HandleFunc("PUT /api/v1/system/library/folders/downloads", a.requireRole(auth.RoleAdmin, a.handleSetFolderDownloads))
	mux.HandleFunc("PUT /api/v1/system/library/folders/{id}", a.requireRole(auth.RoleAdmin, a.handleUpdateLibraryFolder))
	mux.HandleFunc("DELETE /api/v1/system/library/folders/{id}", a.requireRole(auth.RoleAdmin, a.handleRemoveLibraryFolder))
	// Import & migrate: a Radarr's or Sonarr's root folders, matched to Arrmada's (reads only).
	mux.HandleFunc("POST /api/v1/import/arr/roots", a.requireRole(auth.RoleAdmin, a.handleArrRoots))
	// …and their titles: what an import would do (reads only), then the import (a job).
	mux.HandleFunc("POST /api/v1/import/arr/preview", a.requireRole(auth.RoleAdmin, a.handleArrPreview))
	mux.HandleFunc("POST /api/v1/import/arr/run", a.requireRole(auth.RoleAdmin, a.handleArrImport))
	// System → Status: build, database size, last backup and drive space (CFG-26).
	mux.HandleFunc("GET /api/v1/system/status", a.requireRole(auth.RoleAdmin, a.handleSystemStatus))
	// Its "Update available" check: switch it on or off, or check now (CFG-29).
	mux.HandleFunc("PUT /api/v1/system/update-check", a.requireRole(auth.RoleAdmin, a.handleSetUpdateCheck))
	mux.HandleFunc("POST /api/v1/system/update-check", a.requireRole(auth.RoleAdmin, a.handleUpdateCheckNow))
	// The dashboard widget (widget.go): counts for gethomepage.dev, opened only by the
	// install's widget key (checked in the handler, so the route is public in the table).
	// LAN-only like the rest. Making, showing and turning off that key is admin-only.
	mux.HandleFunc("GET /api/v1/widget/homepage", a.public(a.handleHomepageWidget))
	mux.HandleFunc("GET /api/v1/system/widget-key", a.requireRole(auth.RoleAdmin, a.handleWidgetKey))
	mux.HandleFunc("POST /api/v1/system/widget-key", a.requireRole(auth.RoleAdmin, a.handleRotateWidgetKey))
	mux.HandleFunc("DELETE /api/v1/system/widget-key", a.requireRole(auth.RoleAdmin, a.handleRevokeWidgetKey))
	mux.HandleFunc("GET /api/v1/system/pending-restart", a.requireRole(auth.RoleManager, a.handlePendingRestart))
	mux.HandleFunc("GET /api/v1/system/browse", a.requireRole(auth.RoleAdmin, a.handleBrowse))
	// First-run setup wizard + restart to apply new folders.
	mux.HandleFunc("GET /api/v1/setup", a.requireRole(auth.RoleAdmin, a.handleSetupState))
	mux.HandleFunc("POST /api/v1/setup/complete", a.requireRole(auth.RoleAdmin, a.handleSetupComplete))
	// Getting started: the self-ticking checklist on the Dashboard and the wizard's last step.
	mux.HandleFunc("GET /api/v1/setup/checklist", a.requireRole(auth.RoleAdmin, a.handleSetupChecklist))
	mux.HandleFunc("POST /api/v1/setup/checklist/dismiss", a.requireRole(auth.RoleAdmin, a.handleDismissSetupChecklist))
	mux.HandleFunc("POST /api/v1/system/restart", a.requireRole(auth.RoleAdmin, a.handleRestart))
	// Recurring tasks: staff can see how they're doing; starting one by hand (a backup, a
	// whole-library sweep) is a system action, so Run now is admin-only.
	mux.HandleFunc("GET /api/v1/system/tasks", a.requireRole(auth.RoleManager, a.handleListTasks))
	mux.HandleFunc("POST /api/v1/system/tasks/{name}/run", a.requireRole(auth.RoleAdmin, a.handleRunTask))
	// Recent jobs under the Tasks table, in words and linked to their titles.
	mux.HandleFunc("GET /api/v1/system/jobs", a.requireRole(auth.RoleManager, a.handleRecentJobs))
	// Background jobs (searches, scans, imports, Run now): staff follow and cancel them.
	mux.HandleFunc("GET /api/v1/jobs", a.requireRole(auth.RoleManager, a.handleListJobs))
	mux.HandleFunc("GET /api/v1/jobs/{id}", a.requireRole(auth.RoleManager, a.handleGetJob))
	mux.HandleFunc("POST /api/v1/jobs/{id}/cancel", a.requireRole(auth.RoleManager, a.handleCancelJob))
	// What each title search found and why nothing was taken (search_attempts).
	mux.HandleFunc("GET /api/v1/searches", a.requireRole(auth.RoleManager, a.handleListSearches))
	// The command palette's library lookup (search.go): titles, years and posters only.
	// Staff only, like the libraries it reads, and not on the personal API key list.
	mux.HandleFunc("GET /api/v1/library/search", a.requireRole(auth.RoleManager, a.handleLibrarySearch))

	// Audiobook server (listening apps): admin panel + each user's own connection card.
	mux.HandleFunc("GET /api/v1/audioserver", a.requireRole(auth.RoleAdmin, a.handleAudioServer))
	mux.HandleFunc("PUT /api/v1/audioserver", a.requireRole(auth.RoleAdmin, a.handleSetAudioServer))
	mux.HandleFunc("PUT /api/v1/audioserver/users/{id}", a.requireRole(auth.RoleAdmin, a.handleSetAudioUser))
	mux.HandleFunc("DELETE /api/v1/audioserver/devices/{family}", a.requireRole(auth.RoleAdmin, a.handleRevokeAudioDevice))
	mux.HandleFunc("GET /api/v1/audioserver/listening", a.requireRole(auth.RoleAdmin, a.handleAudioListening))
	mux.HandleFunc("POST /api/v1/audioserver/import", a.requireRole(auth.RoleAdmin, a.handleAudioImportUpload).uploads())
	mux.HandleFunc("POST /api/v1/audioserver/import/apply", a.requireRole(auth.RoleAdmin, a.handleAudioImportApply))
	mux.HandleFunc("GET /api/v1/me/audio", a.signedIn(a.handleMyAudio).ext())
	mux.HandleFunc("PUT /api/v1/me/audio/password", a.signedIn(a.handleSetMyAudioPassword).ext())
	mux.HandleFunc("DELETE /api/v1/me/audio/password", a.signedIn(a.handleRemoveMyAudioPassword).ext())
	mux.HandleFunc("GET /api/v1/me/audio/listening", a.signedIn(a.handleMyAudioListening).ext())
	mux.HandleFunc("POST /api/v1/me/audio/accept", a.signedIn(a.handleMyAudioAccept).ext())
	mux.HandleFunc("DELETE /api/v1/me/audio/devices/{family}", a.signedIn(a.handleRevokeMyDevice).ext())
	mux.HandleFunc("GET /api/v1/me/audio/history", a.signedIn(a.handleMyAudioHistory).ext())
	mux.HandleFunc("POST /api/v1/me/audio/restore", a.signedIn(a.handleMyAudioRestore).ext())
	mux.HandleFunc("POST /api/v1/me/audio/undiscard", a.signedIn(a.handleMyAudioUndiscard).ext())
	mux.HandleFunc("POST /api/v1/me/audio/dismiss", a.signedIn(a.handleMyAudioDismiss).ext())
	// Arrmada's own listening API (the web player; audioplayer.go).
	mux.HandleFunc("GET /api/v1/me/audio/shelves", a.signedIn(a.handleAudioShelves).ext())
	mux.HandleFunc("GET /api/v1/me/audio/library", a.signedIn(a.handleAudioLibrary).ext())
	mux.HandleFunc("GET /api/v1/me/audio/items/{key}", a.signedIn(a.handleAudioItem).ext())
	mux.HandleFunc("GET /api/v1/me/audio/items/{key}/cover", a.signedIn(a.handleAudioCover).ext())
	mux.HandleFunc("POST /api/v1/me/audio/items/{key}/play", a.signedIn(a.handleAudioPlay).ext())
	mux.HandleFunc("POST /api/v1/me/audio/sessions/{sid}/sync", a.signedIn(a.handleAudioSync).ext())
	mux.HandleFunc("POST /api/v1/me/audio/sessions/{sid}/close", a.signedIn(a.handleAudioClose).ext())
	mux.HandleFunc("GET /api/v1/me/audio/items/{key}/file/{ino}", a.signedIn(a.handleAudioFile).ext())
	mux.HandleFunc("GET /api/v1/me/audio/items/{key}/bookmarks", a.signedIn(a.handleAudioBookmarks).ext())
	mux.HandleFunc("POST /api/v1/me/audio/items/{key}/bookmarks", a.signedIn(a.handleAddAudioBookmark).ext())
	mux.HandleFunc("DELETE /api/v1/me/audio/items/{key}/bookmarks/{time}", a.signedIn(a.handleDeleteAudioBookmark).ext())
	mux.HandleFunc("POST /api/v1/me/audio/items/{key}/hide", a.signedIn(a.handleHideAudio).ext())
	mux.HandleFunc("DELETE /api/v1/me/audio/items/{key}/hide", a.signedIn(a.handleUnhideAudio).ext())
	mux.HandleFunc("GET /api/v1/books/{id}/audiobook", a.signedIn(a.handleBookAudiobook).ext())

	// Auth
	// Making the first admin is LAN-only unless ARRMADA_ALLOW_REMOTE_SETUP says otherwise:
	// on a fresh install reachable from the internet, whoever got there first would own it.
	setup := a.public(a.handleSetup)
	if a.deps.Config.AllowRemoteSetup {
		setup = setup.ext()
	}
	mux.HandleFunc("POST /api/v1/auth/setup", setup)
	mux.HandleFunc("POST /api/v1/auth/login", a.public(a.handleLogin).ext())
	// Two-factor sign-in's second step, with the ticket a right password answered (never a
	// session): the code, or (an admin the policy requires it of) setting it up first.
	mux.HandleFunc("POST /api/v1/auth/login/code", a.public(a.handleLoginCode).ext())
	mux.HandleFunc("POST /api/v1/auth/login/setup", a.public(a.handleLoginSetup).ext())
	mux.HandleFunc("POST /api/v1/auth/login/setup/confirm", a.public(a.handleLoginSetupConfirm).ext())
	mux.HandleFunc("POST /api/v1/auth/plex/pin", a.public(a.handlePlexLoginStart).ext())
	mux.HandleFunc("GET /api/v1/auth/plex/pin/{id}", a.public(a.handlePlexLoginPoll).ext())
	// Sign in with Jellyfin: username + password (throttled per address and username), or
	// Quick Connect (the secret stays on the server, bound to the browser that started it).
	mux.HandleFunc("POST /api/v1/auth/jellyfin", a.public(a.handleJellyfinLogin).ext())
	mux.HandleFunc("POST /api/v1/auth/jellyfin/quickconnect", a.public(a.handleJellyfinQCStart).ext())
	mux.HandleFunc("GET /api/v1/auth/jellyfin/quickconnect/{id}", a.public(a.handleJellyfinQCPoll).ext())
	mux.HandleFunc("POST /api/v1/auth/logout", a.public(a.handleLogout).ext())
	mux.HandleFunc("GET /api/v1/auth/me", a.signedIn(a.handleMe).ext())
	// Per-user notifications (in-app inbox + personal Apprise URL).
	mux.HandleFunc("GET /api/v1/me/notifications", a.signedIn(a.handleMyNotifications).ext())
	mux.HandleFunc("POST /api/v1/me/notifications/read-all", a.signedIn(a.handleMarkAllNotificationsRead).ext())
	mux.HandleFunc("POST /api/v1/me/notifications/{id}/read", a.signedIn(a.handleMarkNotificationRead).ext())
	// Web Push (PWA notifications): key + per-device subscribe/unsubscribe.
	mux.HandleFunc("GET /api/v1/me/push/key", a.signedIn(a.handlePushKey).ext())
	mux.HandleFunc("POST /api/v1/me/push/subscribe", a.signedIn(a.handlePushSubscribe).ext())
	mux.HandleFunc("POST /api/v1/me/push/unsubscribe", a.signedIn(a.handlePushUnsubscribe).ext())
	mux.HandleFunc("POST /api/v1/me/push/status", a.signedIn(a.handlePushStatus).ext())
	// Your own Plex link (Discover's recommendations, and where Plex sign-in lands).
	mux.HandleFunc("GET /api/v1/me/plex", a.signedIn(a.handleMyPlex).ext())
	mux.HandleFunc("POST /api/v1/me/plex/link", a.signedIn(a.handlePlexLinkStart).ext())
	mux.HandleFunc("GET /api/v1/me/plex/link/{id}", a.signedIn(a.handlePlexLinkPoll).ext())
	mux.HandleFunc("DELETE /api/v1/me/plex/link", a.signedIn(a.handlePlexUnlink).ext())
	// Your own Jellyfin link: by signing in to Jellyfin once (password or Quick Connect).
	mux.HandleFunc("GET /api/v1/me/jellyfin", a.signedIn(a.handleMyJellyfin).ext())
	mux.HandleFunc("POST /api/v1/me/jellyfin/link", a.signedIn(a.handleJellyfinLink).ext())
	mux.HandleFunc("POST /api/v1/me/jellyfin/link/quickconnect", a.signedIn(a.handleJellyfinLinkQCStart).ext())
	mux.HandleFunc("GET /api/v1/me/jellyfin/link/quickconnect/{id}", a.signedIn(a.handleJellyfinLinkQCPoll).ext())
	mux.HandleFunc("DELETE /api/v1/me/jellyfin/link", a.signedIn(a.handleJellyfinUnlink).ext())
	mux.HandleFunc("GET /api/v1/me/apprise", a.signedIn(a.handleGetMyApprise).ext())
	mux.HandleFunc("GET /api/v1/me/books", a.signedIn(a.handleMyBooks).ext())
	// Send to Kindle: the person's own Kindle address, and the send (an email only ever goes
	// out when its person presses the button).
	mux.HandleFunc("GET /api/v1/me/kindle", a.signedIn(a.handleGetKindle).ext())
	mux.HandleFunc("PUT /api/v1/me/kindle", a.signedIn(a.handleSetKindle).ext())
	mux.HandleFunc("POST /api/v1/me/books/{id}/send-to-kindle", a.signedIn(a.handleSendToKindle).ext())
	mux.HandleFunc("GET /api/v1/me/quota", a.signedIn(a.handleMyQuota).ext())
	mux.HandleFunc("PUT /api/v1/me/apprise", a.signedIn(a.handleSetMyApprise).ext())
	// Which of your notices reach your phones and Apprise link (the inbox keeps them all).
	mux.HandleFunc("GET /api/v1/me/notify-prefs", a.signedIn(a.handleGetNotifyPrefs).ext())
	mux.HandleFunc("PUT /api/v1/me/notify-prefs", a.signedIn(a.handleSetNotifyPrefs).ext())
	// Your own account (every role): password and your other devices.
	mux.HandleFunc("GET /api/v1/me/account", a.signedIn(a.handleMyAccount).ext())
	mux.HandleFunc("POST /api/v1/me/password", a.signedIn(a.handleChangeMyPassword).ext())
	mux.HandleFunc("POST /api/v1/me/sessions/revoke-others", a.signedIn(a.handleRevokeMyOtherSessions).ext())
	mux.HandleFunc("GET /api/v1/me/sessions", a.signedIn(a.handleMySessions).ext())
	mux.HandleFunc("DELETE /api/v1/me/sessions/{id}", a.signedIn(a.handleRevokeMySession).ext())
	// Your personal API keys, for scripts (every role). Never callable with a key.
	mux.HandleFunc("GET /api/v1/me/api-keys", a.signedIn(a.handleMyAPIKeys).ext())
	mux.HandleFunc("POST /api/v1/me/api-keys", a.signedIn(a.handleCreateMyAPIKey).ext())
	mux.HandleFunc("DELETE /api/v1/me/api-keys/{id}", a.signedIn(a.handleRevokeMyAPIKey).ext())
	// Everyone's personal API keys, for the admin to see and revoke (People & access).
	mux.HandleFunc("GET /api/v1/users/api-keys", a.requireRole(auth.RoleAdmin, a.handleListAllAPIKeys))
	mux.HandleFunc("DELETE /api/v1/users/api-keys/{id}", a.requireRole(auth.RoleAdmin, a.handleRevokeAnyAPIKey))
	// Two-factor sign-in for your own password sign-in: set up (password first), confirm
	// with a code, turn off or make new recovery codes (password and a code).
	mux.HandleFunc("GET /api/v1/me/2fa", a.signedIn(a.handleMyTwoFactor).ext())
	mux.HandleFunc("POST /api/v1/me/2fa/setup", a.signedIn(a.handleMyTwoFactorSetup).ext())
	mux.HandleFunc("POST /api/v1/me/2fa/confirm", a.signedIn(a.handleMyTwoFactorConfirm).ext())
	mux.HandleFunc("POST /api/v1/me/2fa/disable", a.signedIn(a.handleMyTwoFactorDisable).ext())
	mux.HandleFunc("POST /api/v1/me/2fa/recovery-codes", a.signedIn(a.handleMyRecoveryCodes).ext())

	// User management (admin only).
	mux.HandleFunc("GET /api/v1/users", a.requireRole(auth.RoleAdmin, a.handleListUsers))
	// Settings → People & access: everyone once, with last seen and audiobook access (CFG-18).
	mux.HandleFunc("GET /api/v1/people", a.requireRole(auth.RoleAdmin, a.handlePeople))
	mux.HandleFunc("POST /api/v1/users", a.requireRole(auth.RoleAdmin, a.handleCreateUser))
	mux.HandleFunc("PUT /api/v1/users/{id}", a.requireRole(auth.RoleAdmin, a.handleUpdateUser))
	mux.HandleFunc("GET /api/v1/users/{id}/impact", a.requireRole(auth.RoleAdmin, a.handleUserImpact))
	mux.HandleFunc("DELETE /api/v1/users/{id}", a.requireRole(auth.RoleAdmin, a.handleDeleteUser))
	// "Sign out everywhere": ends every browser session of the account (a count back only).
	mux.HandleFunc("POST /api/v1/users/{id}/sessions/revoke", a.requireRole(auth.RoleAdmin, a.handleRevokeUserSessions))
	// Turn off someone's two-factor sign-in (lost phone and recovery codes); logged.
	mux.HandleFunc("POST /api/v1/users/{id}/2fa/reset", a.requireRole(auth.RoleAdmin, a.handleResetUserTwoFactor))
	mux.HandleFunc("GET /api/v1/users/plex-blocks", a.requireRole(auth.RoleAdmin, a.handleListPlexBlocks))
	// Merge a duplicate Plex or Jellyfin requester into the account it belongs with (preview
	// first). The /plex/merge paths are the old names of the same two.
	mux.HandleFunc("GET /api/v1/users/{id}/merge", a.requireRole(auth.RoleAdmin, a.handlePlexMergePreview))
	mux.HandleFunc("POST /api/v1/users/{id}/merge", a.requireRole(auth.RoleAdmin, a.handlePlexMerge))
	mux.HandleFunc("GET /api/v1/users/{id}/plex/merge", a.requireRole(auth.RoleAdmin, a.handlePlexMergePreview))
	mux.HandleFunc("POST /api/v1/users/{id}/plex/merge", a.requireRole(auth.RoleAdmin, a.handlePlexMerge))
	mux.HandleFunc("POST /api/v1/users/{id}/block-plex", a.requireRole(auth.RoleAdmin, a.handleBlockUserPlex))
	mux.HandleFunc("DELETE /api/v1/users/plex-blocks/{plexID}", a.requireRole(auth.RoleAdmin, a.handleUnblockPlex))
	mux.HandleFunc("GET /api/v1/users/jellyfin-blocks", a.requireRole(auth.RoleAdmin, a.handleListJellyfinBlocks))
	mux.HandleFunc("POST /api/v1/users/{id}/block-jellyfin", a.requireRole(auth.RoleAdmin, a.handleBlockUserJellyfin))
	mux.HandleFunc("DELETE /api/v1/users/jellyfin-blocks/{jellyfinID}", a.requireRole(auth.RoleAdmin, a.handleUnblockJellyfin))

	// Realtime updates
	mux.HandleFunc("GET /api/v1/ws", a.signedIn(a.handleWS))

	// Acquisition utilities
	mux.HandleFunc("GET /api/v1/parse", a.requireRole(auth.RoleManager, a.handleParse))

	// Quality profiles + custom-format builder
	mux.HandleFunc("GET /api/v1/quality/preview", a.requireRole(auth.RoleManager, a.handleQualityPreview))
	mux.HandleFunc("POST /api/v1/quality/preview", a.requireRole(auth.RoleManager, a.handleQualityPreview))
	mux.HandleFunc("POST /api/v1/quality/test", a.requireRole(auth.RoleManager, a.handleQualityTest))
	mux.HandleFunc("POST /api/v1/quality/explain", a.requireRole(auth.RoleManager, a.handleQualityExplain))
	mux.HandleFunc("POST /api/v1/quality/impact", a.requireRole(auth.RoleManager, a.handleQualityImpact))
	mux.HandleFunc("GET /api/v1/quality/ranking-shadow", a.requireRole(auth.RoleAdmin, a.handleRankingShadow))
	mux.HandleFunc("POST /api/v1/quality/formats/check", a.requireRole(auth.RoleManager, a.handleCheckFormats))
	mux.HandleFunc("POST /api/v1/quality/import-trash", a.requireRole(auth.RoleManager, a.handleImportTrash))
	mux.HandleFunc("GET /api/v1/quality/profiles", a.requireRole(auth.RoleManager, a.handleListQualityProfiles))
	mux.HandleFunc("POST /api/v1/quality/profiles", a.requireRole(auth.RoleManager, a.handleCreateQualityProfile))
	mux.HandleFunc("POST /api/v1/quality/default", a.requireRole(auth.RoleManager, a.handleSetDefaultProfile))
	mux.HandleFunc("GET /api/v1/quality/profiles/{ref}", a.requireRole(auth.RoleManager, a.handleGetQualityProfile))
	mux.HandleFunc("PUT /api/v1/quality/profiles/{id}", a.requireRole(auth.RoleManager, a.handleUpdateQualityProfile))
	mux.HandleFunc("DELETE /api/v1/quality/profiles/{id}", a.requireRole(auth.RoleManager, a.handleDeleteQualityProfile))
	mux.HandleFunc("POST /api/v1/quality/profiles/{id}/hold-existing", a.requireRole(auth.RoleManager, a.handleHoldExisting))
	mux.HandleFunc("POST /api/v1/movies/{id}/resume-upgrades", a.requireRole(auth.RoleManager, a.handleResumeMovieUpgrades))
	mux.HandleFunc("POST /api/v1/series/{id}/resume-upgrades", a.requireRole(auth.RoleManager, a.handleResumeSeriesUpgrades))

	// Indexers + search
	mux.HandleFunc("GET /api/v1/indexers", a.requireRole(auth.RoleManager, a.handleListIndexers))
	mux.HandleFunc("POST /api/v1/indexers", a.requireRole(auth.RoleManager, a.handleCreateIndexer))
	mux.HandleFunc("PUT /api/v1/indexers/{id}", a.requireRole(auth.RoleManager, a.handleUpdateIndexer))
	mux.HandleFunc("DELETE /api/v1/indexers/{id}", a.requireRole(auth.RoleManager, a.handleDeleteIndexer))
	mux.HandleFunc("POST /api/v1/indexers/{id}/test", a.requireRole(auth.RoleManager, a.handleTestIndexer))
	mux.HandleFunc("GET /api/v1/indexers/{id}/categories", a.requireRole(auth.RoleManager, a.handleIndexerCategories))
	mux.HandleFunc("POST /api/v1/indexers/test", a.requireRole(auth.RoleManager, a.handleTestIndexerSettings))
	mux.HandleFunc("GET /api/v1/flaresolverr/status", a.requireRole(auth.RoleManager, a.handleFlareSolverrStatus))
	// Settings → Connections: every integration's status in one list, and a Test for each.
	// Managers run the indexers and clients day to day; the metadata keys are the admin's
	// (like /apikeys), so their Test has its own admin-only route.
	mux.HandleFunc("GET /api/v1/connections", a.requireRole(auth.RoleManager, a.handleConnections))
	mux.HandleFunc("POST /api/v1/connections/{kind}/{ref}/test", a.requireRole(auth.RoleManager, a.handleTestConnection))
	mux.HandleFunc("POST /api/v1/connections/apikey/{ref}/test", a.requireRole(auth.RoleAdmin, a.handleTestConnection))

	// Download clients + queue
	mux.HandleFunc("GET /api/v1/downloadclients", a.requireRole(auth.RoleManager, a.handleListDownloadClients))
	mux.HandleFunc("POST /api/v1/downloadclients", a.requireRole(auth.RoleManager, a.handleCreateDownloadClient))
	mux.HandleFunc("PUT /api/v1/downloadclients/{id}", a.requireRole(auth.RoleManager, a.handleUpdateDownloadClient))
	mux.HandleFunc("DELETE /api/v1/downloadclients/{id}", a.requireRole(auth.RoleManager, a.handleDeleteDownloadClient))
	mux.HandleFunc("POST /api/v1/downloadclients/{id}/test", a.requireRole(auth.RoleManager, a.handleTestDownloadClient))
	mux.HandleFunc("GET /api/v1/downloadclients/{id}/status", a.requireRole(auth.RoleManager, a.handleDownloadClientStatus))
	mux.HandleFunc("POST /api/v1/downloadclients/{id}/categories", a.requireRole(auth.RoleManager, a.handleAddUsenetCategories))
	mux.HandleFunc("GET /api/v1/downloadclients/{id}/settings", a.requireRole(auth.RoleManager, a.handleGetClientSettings))
	mux.HandleFunc("PUT /api/v1/downloadclients/{id}/settings", a.requireRole(auth.RoleManager, a.handleSetClientSettings))
	mux.HandleFunc("POST /api/v1/downloadclients/restore-bundled", a.requireRole(auth.RoleManager, a.handleRestoreBundledClient))
	// The all-in-one image's qBittorrent web UI login: a credential, so admins only.
	mux.HandleFunc("GET /api/v1/downloadclients/bundled-login", a.requireRole(auth.RoleAdmin, a.handleBundledQbitLogin))
	mux.HandleFunc("GET /api/v1/indexers/prowlarr", a.requireRole(auth.RoleManager, a.handleProwlarrInfo))
	mux.HandleFunc("PUT /api/v1/indexers/prowlarr", a.requireRole(auth.RoleManager, a.handleProwlarrSettings))
	mux.HandleFunc("POST /api/v1/indexers/prowlarr/sync", a.requireRole(auth.RoleManager, a.handleProwlarrSync))
	// Alert connections: staff see the list (URLs redacted); writes and sends are the
	// admin's, since a connection decides where the server posts.
	mux.HandleFunc("GET /api/v1/notifications", a.requireRole(auth.RoleManager, a.handleListNotifications))
	mux.HandleFunc("GET /api/v1/notifications/catalog", a.requireRole(auth.RoleManager, a.handleNotificationCatalog))
	mux.HandleFunc("GET /api/v1/notifications/presets", a.requireRole(auth.RoleManager, a.handleNotificationPresets))
	mux.HandleFunc("GET /api/v1/notifications/{id}/deliveries", a.requireRole(auth.RoleManager, a.handleNotificationDeliveries))
	mux.HandleFunc("POST /api/v1/notifications", a.requireRole(auth.RoleAdmin, a.handleCreateNotification))
	mux.HandleFunc("PUT /api/v1/notifications/{id}", a.requireRole(auth.RoleAdmin, a.handleUpdateNotification))
	mux.HandleFunc("DELETE /api/v1/notifications/{id}", a.requireRole(auth.RoleAdmin, a.handleDeleteNotification))
	mux.HandleFunc("POST /api/v1/notifications/test", a.requireRole(auth.RoleAdmin, a.handleTestNotification))
	mux.HandleFunc("POST /api/v1/notifications/{id}/test", a.requireRole(auth.RoleAdmin, a.handleTestSavedNotification))
	mux.HandleFunc("GET /api/v1/queue", a.requireRole(auth.RoleManager, a.handleQueue))
	mux.HandleFunc("GET /api/v1/downloads/disk-guard", a.requireRole(auth.RoleManager, a.handleDiskGuardStatus))
	mux.HandleFunc("GET /api/v1/files/info", a.requireRole(auth.RoleManager, a.handleFileInfo))
	mux.HandleFunc("GET /api/v1/downloads", a.requireRole(auth.RoleManager, a.handleDownloadsFeed))
	// Wanted: what is still being searched for and why it isn't downloading, with Search now.
	mux.HandleFunc("GET /api/v1/wanted", a.requireRole(auth.RoleManager, a.handleWanted))
	mux.HandleFunc("POST /api/v1/wanted/{kind}/{id}/search", a.requireRole(auth.RoleManager, a.handleWantedSearch))
	mux.HandleFunc("POST /api/v1/queue/{hash}/pause", a.requireRole(auth.RoleManager, a.handlePauseDownload))
	mux.HandleFunc("POST /api/v1/queue/{hash}/resume", a.requireRole(auth.RoleManager, a.handleResumeDownload))
	mux.HandleFunc("POST /api/v1/queue/{hash}/block", a.requireRole(auth.RoleManager, a.handleBlockDownload))
	mux.HandleFunc("POST /api/v1/queue/{hash}/action", a.requireRole(auth.RoleManager, a.handleTorrentAction))
	mux.HandleFunc("DELETE /api/v1/queue/{hash}", a.requireRole(auth.RoleManager, a.handleDeleteDownload))
	// The Queue's select mode: the same removal as DELETE above, for several at once.
	mux.HandleFunc("POST /api/v1/queue/remove", a.requireRole(auth.RoleManager, a.handleBulkRemoveDownloads))
	// Activity → Needs you's actions on a stuck download (needsyou.go).
	mux.HandleFunc("POST /api/v1/queue/{hash}/failover", a.requireRole(auth.RoleManager, a.handleFailOver))
	mux.HandleFunc("POST /api/v1/queue/{hash}/category", a.requireRole(auth.RoleManager, a.handleSetCategory))
	mux.HandleFunc("POST /api/v1/imports/{hash}/retry", a.requireRole(auth.RoleManager, a.handleRetryImport))
	// Finished torrents Arrmada didn't grab: import into a picked title, or ignore (unmanaged.go).
	mux.HandleFunc("GET /api/v1/downloads/unmanaged", a.requireRole(auth.RoleManager, a.handleUnmanaged))
	mux.HandleFunc("GET /api/v1/queue/{hash}/targets", a.requireRole(auth.RoleManager, a.handleUnmanagedTargets))
	mux.HandleFunc("POST /api/v1/queue/{hash}/import", a.requireRole(auth.RoleManager, a.handleImportUnmanaged))
	mux.HandleFunc("POST /api/v1/queue/{hash}/ignore", a.requireRole(auth.RoleManager, a.handleIgnoreDownload))

	// Grab: search result → download client (closes the acquisition loop).
	mux.HandleFunc("POST /api/v1/grab", a.requireRole(auth.RoleManager, a.handleGrab))
	mux.HandleFunc("POST /api/v1/grab/preview", a.requireRole(auth.RoleManager, a.handleGrabPreview))
	mux.HandleFunc("POST /api/v1/movies/{id}/grabtorrent", a.requireRole(auth.RoleManager, a.handleMovieGrabTorrent))
	mux.HandleFunc("POST /api/v1/series/{id}/grabtorrent", a.requireRole(auth.RoleManager, a.handleSeriesGrabTorrent))
	mux.HandleFunc("POST /api/v1/books/{id}/grabtorrent", a.requireRole(auth.RoleManager, a.handleBookGrabTorrent))
	mux.HandleFunc("GET /api/v1/books/{id}/series", a.requireRole(auth.RoleManager, a.handleBookSeries))
	mux.HandleFunc("POST /api/v1/books/series-backfill", a.requireRole(auth.RoleManager, a.handleBackfillBookSeries))

	// Import history
	mux.HandleFunc("GET /api/v1/history", a.requireRole(auth.RoleManager, a.handleHistory).ext())

	// Import review — downloads held because their content didn't match what they
	// were grabbed for (admin-only).
	mux.HandleFunc("GET /api/v1/reviews", a.requireRole(auth.RoleManager, a.handleListReviews))
	mux.HandleFunc("POST /api/v1/reviews/{id}/reject", a.requireRole(auth.RoleManager, a.handleRejectReview))
	mux.HandleFunc("POST /api/v1/reviews/{id}/dismiss", a.requireRole(auth.RoleManager, a.handleDismissReview))
	mux.HandleFunc("POST /api/v1/reviews/{id}/import", a.requireRole(auth.RoleManager, a.handleImportReview))
	mux.HandleFunc("GET /api/v1/reviews/{id}/targets", a.requireRole(auth.RoleManager, a.handleReviewTargets))
	mux.HandleFunc("GET /api/v1/reviews/{id}/files", a.requireRole(auth.RoleManager, a.handleReviewFiles))
	mux.HandleFunc("POST /api/v1/reviews/{id}/retry", a.requireRole(auth.RoleManager, a.handleRetryReview))
	mux.HandleFunc("POST /api/v1/reviews/{id}/map", a.requireRole(auth.RoleManager, a.handleMapReview))
	mux.HandleFunc("POST /api/v1/reviews/bulk", a.requireRole(auth.RoleManager, a.handleBulkReviews))

	// The blocklist across every media type, global entries included.
	mux.HandleFunc("GET /api/v1/blocklist", a.requireRole(auth.RoleManager, a.handleListAllBlocks))
	mux.HandleFunc("DELETE /api/v1/blocklist/{id}", a.requireRole(auth.RoleManager, a.handleUnblockAny))
	mux.HandleFunc("POST /api/v1/blocklist/bulk-unblock", a.requireRole(auth.RoleManager, a.handleBulkUnblock))

	// Movies
	mux.HandleFunc("GET /api/v1/movies", a.requireRole(auth.RoleManager, a.handleListMovies))
	// How each library file fits its profile's ideal file (report-only; from the Convert index).
	mux.HandleFunc("GET /api/v1/library/fit", a.requireRole(auth.RoleManager, a.handleLibraryFit))
	mux.HandleFunc("GET /api/v1/library/fit/profiles", a.requireRole(auth.RoleManager, a.handleLibraryFitProfiles))
	mux.HandleFunc("POST /api/v1/library/fit/preview", a.requireRole(auth.RoleManager, a.handleLibraryFitPreview))
	mux.HandleFunc("GET /api/v1/movies/lookup", a.requireRole(auth.RoleManager, a.handleLookupMovies))
	mux.HandleFunc("POST /api/v1/movies/scan", a.requireRole(auth.RoleManager, a.handleScanLibrary))
	mux.HandleFunc("GET /api/v1/movies/unmatched", a.requireRole(auth.RoleManager, a.handleMovieUnmatched))
	mux.HandleFunc("GET /api/v1/movies/search-queue", a.requireRole(auth.RoleManager, a.handleMovieSearchQueue))
	mux.HandleFunc("GET /api/v1/movies/wanted", a.requireRole(auth.RoleManager, a.handleMoviesWanted))
	mux.HandleFunc("GET /api/v1/movies/editions", a.requireRole(auth.RoleManager, a.handleMovieEditions))
	mux.HandleFunc("GET /api/v1/movies/downloads", a.requireRole(auth.RoleManager, a.handleMovieDownloads))
	mux.HandleFunc("POST /api/v1/movies/search", a.requireRole(auth.RoleManager, a.handleBulkMovieSearch))
	mux.HandleFunc("POST /api/v1/movies/import", a.requireRole(auth.RoleManager, a.handleMovieImportFolder))
	// Organize: a library-wide (or selection-wide) rename preview, then a background apply.
	mux.HandleFunc("GET /api/v1/movies/organize", a.requireRole(auth.RoleManager, a.handleOrganizePreview))
	mux.HandleFunc("POST /api/v1/movies/organize", a.requireRole(auth.RoleManager, a.handleOrganizeApply))
	// The mass editor: one transactional update, "download smaller versions", and a delete
	// with per-film results.
	mux.HandleFunc("PUT /api/v1/movies/bulk", a.requireRole(auth.RoleManager, a.handleBulkUpdateMovies))
	mux.HandleFunc("POST /api/v1/movies/bulk/regrab", a.requireRole(auth.RoleManager, a.handleBulkRegrabMovies))
	mux.HandleFunc("DELETE /api/v1/movies/bulk", a.requireRole(auth.RoleManager, a.handleBulkDeleteMovies))
	mux.HandleFunc("GET /api/v1/movies/{id}", a.requireRole(auth.RoleManager, a.handleGetMovie).ext())
	// Who has played it on Plex: staff only, never a requester.
	mux.HandleFunc("GET /api/v1/movies/{id}/watch-stats", a.requireRole(auth.RoleManager, a.handleMovieWatchStats))
	mux.HandleFunc("POST /api/v1/movies", a.requireRole(auth.RoleManager, a.handleAddMovie))
	mux.HandleFunc("POST /api/v1/movies/bulk-add", a.requireRole(auth.RoleManager, a.handleBulkAddMovies))
	mux.HandleFunc("POST /api/v1/movies/{id}/search", a.requireRole(auth.RoleManager, a.handleSearchMovie))
	mux.HandleFunc("POST /api/v1/movies/{id}/move", a.requireRole(auth.RoleManager, a.handleMoveMovieFolder))
	mux.HandleFunc("POST /api/v1/movies/{id}/move/preview", a.requireRole(auth.RoleManager, a.handlePreviewMovieMove))
	mux.HandleFunc("GET /api/v1/movies/{id}/releases", a.requireRole(auth.RoleManager, a.handleMovieReleases))
	mux.HandleFunc("GET /api/v1/movies/{id}/smaller-releases", a.requireRole(auth.RoleManager, a.handleMovieSmallerReleases))
	mux.HandleFunc("GET /api/v1/movies/{id}/history", a.requireRole(auth.RoleManager, a.handleMovieHistory))
	mux.HandleFunc("GET /api/v1/movies/{id}/collection", a.requireRole(auth.RoleManager, a.handleMovieCollection))
	// The title the page shows (the display-title override) and the names it may pick from.
	mux.HandleFunc("PUT /api/v1/movies/{id}/display-title", a.requireRole(auth.RoleManager, a.handleSetMovieDisplayTitle))
	mux.HandleFunc("GET /api/v1/movies/{id}/title-choices", a.requireRole(auth.RoleManager, a.handleMovieTitleChoices))

	// Series (TV).
	mux.HandleFunc("GET /api/v1/series", a.requireRole(auth.RoleManager, a.handleListSeries))
	mux.HandleFunc("GET /api/v1/series/lookup", a.requireRole(auth.RoleManager, a.handleLookupSeries))
	mux.HandleFunc("POST /api/v1/series/scan", a.requireRole(auth.RoleManager, a.handleScanSeriesLibrary))
	mux.HandleFunc("GET /api/v1/series/unmatched", a.requireRole(auth.RoleManager, a.handleSeriesUnmatched))
	mux.HandleFunc("POST /api/v1/series/import", a.requireRole(auth.RoleManager, a.handleSeriesImportFolder))
	mux.HandleFunc("POST /api/v1/series", a.requireRole(auth.RoleManager, a.handleAddSeries))
	mux.HandleFunc("GET /api/v1/series/{id}/history", a.requireRole(auth.RoleManager, a.handleSeriesHistory))
	mux.HandleFunc("POST /api/v1/series/{id}/search", a.requireRole(auth.RoleManager, a.handleSearchSeries))
	mux.HandleFunc("POST /api/v1/series/{id}/move", a.requireRole(auth.RoleManager, a.handleMoveSeriesFolder))
	mux.HandleFunc("GET /api/v1/series/{id}/releases", a.requireRole(auth.RoleManager, a.handleSeriesReleases))
	mux.HandleFunc("POST /api/v1/series/{id}/grab", a.requireRole(auth.RoleManager, a.handleGrabSeries))
	mux.HandleFunc("POST /api/v1/series/{id}/autograb", a.requireRole(auth.RoleManager, a.handleAutoGrabSeries))
	mux.HandleFunc("POST /api/v1/series/refresh", a.requireRole(auth.RoleManager, a.handleRefreshAllSeries))
	mux.HandleFunc("POST /api/v1/series/{id}/refresh", a.requireRole(auth.RoleManager, a.handleRefreshSeries))
	mux.HandleFunc("POST /api/v1/series/{id}/forget-missing", a.requireRole(auth.RoleManager, a.handleForgetMissingEpisodes))
	mux.HandleFunc("GET /api/v1/series/{id}/manualimport", a.requireRole(auth.RoleManager, a.handleSeriesManualImportList))
	mux.HandleFunc("POST /api/v1/series/{id}/manualimport", a.requireRole(auth.RoleManager, a.handleSeriesManualImport))
	mux.HandleFunc("GET /api/v1/series/{id}/manualimport/suggestions", a.requireRole(auth.RoleManager, a.handleSeriesImportSuggestions))
	mux.HandleFunc("GET /api/v1/series/{id}/duplicates", a.requireRole(auth.RoleManager, a.handleSeriesDuplicates))
	mux.HandleFunc("DELETE /api/v1/series/{id}/duplicates", a.requireRole(auth.RoleManager, a.handleDeleteSeriesDuplicate))
	mux.HandleFunc("GET /api/v1/series/{id}/numbering", a.requireRole(auth.RoleManager, a.handleSeriesNumbering))
	mux.HandleFunc("POST /api/v1/series/{id}/numbering/apply", a.requireRole(auth.RoleManager, a.handleApplySeriesNumbering))
	mux.HandleFunc("DELETE /api/v1/series/{id}/numbering/pending", a.requireRole(auth.RoleManager, a.handleDismissSeriesNumbering))
	mux.HandleFunc("GET /api/v1/series/{id}/rename", a.requireRole(auth.RoleManager, a.handleSeriesRenamePreview))
	mux.HandleFunc("POST /api/v1/series/{id}/rename", a.requireRole(auth.RoleManager, a.handleSeriesRename))
	// Episode files outside the show's folder (#56): a preview, then putting back exactly
	// the previewed files.
	mux.HandleFunc("GET /api/v1/series/{id}/borrowed", a.requireRole(auth.RoleManager, a.handleSeriesBorrowed))
	mux.HandleFunc("POST /api/v1/series/{id}/borrowed/forget", a.requireRole(auth.RoleManager, a.handleSeriesBorrowedForget))
	mux.HandleFunc("GET /api/v1/series/{id}/misplaced", a.requireRole(auth.RoleManager, a.handleSeriesMisplaced))
	mux.HandleFunc("POST /api/v1/series/{id}/misplaced", a.requireRole(auth.RoleManager, a.handleSeriesMisplacedApply))
	mux.HandleFunc("GET /api/v1/series/{id}", a.requireRole(auth.RoleManager, a.handleGetSeries).ext())
	mux.HandleFunc("GET /api/v1/series/{id}/watch-stats", a.requireRole(auth.RoleManager, a.handleSeriesWatchStats))
	mux.HandleFunc("GET /api/v1/series/{id}/downloads", a.requireRole(auth.RoleManager, a.handleSeriesDownloads))
	mux.HandleFunc("PUT /api/v1/series/{id}/monitor", a.requireRole(auth.RoleManager, a.handleSetSeriesMonitored))
	mux.HandleFunc("PUT /api/v1/series/{id}/profile", a.requireRole(auth.RoleManager, a.handleSetSeriesProfile))
	mux.HandleFunc("PUT /api/v1/series/{id}/type", a.requireRole(auth.RoleManager, a.handleSetSeriesType))
	// The title the page shows (the display-title override) and the names it may pick from.
	mux.HandleFunc("PUT /api/v1/series/{id}/display-title", a.requireRole(auth.RoleManager, a.handleSetSeriesDisplayTitle))
	mux.HandleFunc("GET /api/v1/series/{id}/title-choices", a.requireRole(auth.RoleManager, a.handleSeriesTitleChoices))
	// Manual scene-season mapping (anime whose cours don't match TMDB numbering).
	mux.HandleFunc("GET /api/v1/series/{id}/scene-map", a.requireRole(auth.RoleManager, a.handleListSceneOverrides))
	mux.HandleFunc("PUT /api/v1/series/{id}/scene-map", a.requireRole(auth.RoleManager, a.handleSetSceneOverride))
	mux.HandleFunc("DELETE /api/v1/series/{id}/scene-map/{season}", a.requireRole(auth.RoleManager, a.handleDeleteSceneOverride))
	mux.HandleFunc("GET /api/v1/series/{id}/aliases", a.requireRole(auth.RoleManager, a.handleListAliases))
	mux.HandleFunc("POST /api/v1/series/{id}/aliases", a.requireRole(auth.RoleManager, a.handleAddAlias))
	mux.HandleFunc("DELETE /api/v1/series/{id}/aliases/{alias}", a.requireRole(auth.RoleManager, a.handleDeleteAlias))
	mux.HandleFunc("PUT /api/v1/series/{id}/seasons/{season}/monitor", a.requireRole(auth.RoleManager, a.handleSetSeasonMonitored))
	mux.HandleFunc("PUT /api/v1/series/episodes/{eid}/monitor", a.requireRole(auth.RoleManager, a.handleSetEpisodeMonitored))
	// Bulk monitor for the series page's select mode. Not .../{id}/episodes/monitor: that
	// pattern would collide with the single-episode route above.
	mux.HandleFunc("PUT /api/v1/series/{id}/monitor/episodes", a.requireRole(auth.RoleManager, a.handleSetEpisodesMonitored))
	mux.HandleFunc("GET /api/v1/series/{id}/blocklist", a.requireRole(auth.RoleManager, a.handleSeriesBlocklist))
	mux.HandleFunc("POST /api/v1/series/{id}/blocklist", a.requireRole(auth.RoleManager, a.handleSeriesBlock))
	mux.HandleFunc("DELETE /api/v1/series/{id}/blocklist/{bid}", a.requireRole(auth.RoleManager, a.handleSeriesUnblock))
	mux.HandleFunc("POST /api/v1/series/{id}/seasons/{season}/episodes/{episode}/regrab", a.requireRole(auth.RoleManager, a.handleRegrabEpisode))
	mux.HandleFunc("DELETE /api/v1/series/{id}/seasons/{season}/episodes/{episode}/file", a.requireRole(auth.RoleManager, a.handleDeleteEpisodeFile))
	mux.HandleFunc("GET /api/v1/series/{id}/delete-preview", a.requireRole(auth.RoleManager, a.handleSeriesDeletePreview))
	mux.HandleFunc("GET /api/v1/series/{id}/seasons/{season}/delete-preview", a.requireRole(auth.RoleManager, a.handleSeasonDeletePreview))
	mux.HandleFunc("DELETE /api/v1/series/{id}/seasons/{season}/files", a.requireRole(auth.RoleManager, a.handleDeleteSeasonFiles))
	mux.HandleFunc("DELETE /api/v1/series/{id}", a.requireRole(auth.RoleManager, a.handleDeleteSeries))

	// Requests (Overseerr-style): request media → approve → add to Movies/Series.
	mux.HandleFunc("GET /api/v1/requests", a.signedIn(a.handleListRequests).ext())
	mux.HandleFunc("POST /api/v1/requests", a.requireRole(auth.RoleRequester, a.handleCreateRequest).ext())
	// One request; a requester only one they made or follow (checked in the handler).
	mux.HandleFunc("GET /api/v1/requests/{id}", a.signedIn(a.handleGetRequest).ext())
	// Stop following someone else's request (your own subscription only).
	mux.HandleFunc("DELETE /api/v1/requests/{id}/subscription", a.requireRole(auth.RoleRequester, a.handleUnsubscribeRequest).ext())
	mux.HandleFunc("POST /api/v1/requests/{id}/approve", a.requireRole(auth.RoleManager, a.handleApproveRequest).ext())
	mux.HandleFunc("POST /api/v1/requests/{id}/decline", a.requireRole(auth.RoleManager, a.handleDeclineRequest).ext())
	// What approving a pending request would grab, checked again now (staff only, a job).
	mux.HandleFunc("POST /api/v1/requests/{id}/preview", a.requireRole(auth.RoleManager, a.handleRequestPreview).ext())
	mux.HandleFunc("POST /api/v1/requests/bulk", a.requireRole(auth.RoleManager, a.handleBulkRequests).ext())
	// Owner-withdraw is allowed (own request, still pending), so the route admits
	// requesters; the handler enforces ownership vs manager.
	mux.HandleFunc("DELETE /api/v1/requests/{id}", a.requireRole(auth.RoleRequester, a.handleDeleteRequest).ext())
	// Admin only, so not ext(): the outside-the-network mark only ever limits non-staff,
	// and this one takes another server's API key.
	mux.HandleFunc("POST /api/v1/requests/import/overseerr", a.requireRole(auth.RoleAdmin, a.handleImportOverseerr))
	// Reported problems: a requester reports one from a title's sheet (from outside the LAN
	// too) and lists their own; staff list everyone's and close them.
	mux.HandleFunc("GET /api/v1/issues", a.signedIn(a.handleListIssues).ext())
	mux.HandleFunc("POST /api/v1/issues", a.requireRole(auth.RoleRequester, a.handleReportIssue).ext())
	mux.HandleFunc("GET /api/v1/issues/episodes/{tmdb}", a.requireRole(auth.RoleRequester, a.handleIssueEpisodes).ext())
	mux.HandleFunc("POST /api/v1/issues/{id}/resolve", a.requireRole(auth.RoleManager, a.handleCloseIssue(false)))
	mux.HandleFunc("POST /api/v1/issues/{id}/dismiss", a.requireRole(auth.RoleManager, a.handleCloseIssue(true)))
	// One-click fixes: replace the copy, or make the subtitles again (issuefix.go).
	mux.HandleFunc("POST /api/v1/issues/{id}/fix", a.requireRole(auth.RoleManager, a.handleFixIssue))
	mux.HandleFunc("POST /api/v1/insights/import/tautulli", a.requireRole(auth.RoleAdmin, a.handleImportTautulli))
	// Tautulli imports as tracked runs: the saved connection (key masked), the latest runs
	// with progress and counts, Retry, and undo of exactly one run's plays (backup first).
	mux.HandleFunc("GET /api/v1/insights/import/tautulli", a.requireRole(auth.RoleAdmin, a.handleTautulliConfig))
	mux.HandleFunc("GET /api/v1/insights/import/runs", a.requireRole(auth.RoleAdmin, a.handleImportRuns))
	mux.HandleFunc("POST /api/v1/insights/import/runs/{id}/retry", a.requireRole(auth.RoleAdmin, a.handleRetryImportRun))
	mux.HandleFunc("DELETE /api/v1/insights/import/runs/{id}/rows", a.requireRole(auth.RoleAdmin, a.handleRemoveImportRun))
	// Imported plays that double up live-recorded ones: count them, and remove them (a job
	// that backs the database up first).
	mux.HandleFunc("GET /api/v1/insights/import/overlaps", a.requireRole(auth.RoleAdmin, a.handleImportOverlaps))
	mux.HandleFunc("POST /api/v1/insights/import/overlaps/remove", a.requireRole(auth.RoleAdmin, a.handleRemoveImportOverlaps))

	// Convert (Tdarr replacement — GPU transcoding/cleanup over the Movies/Series catalogs).
	// The log carries whatever any module writes (paths, client names, sign-in lines), so
	// it's the admin's to read.
	mux.HandleFunc("GET /api/v1/logs", a.requireRole(auth.RoleAdmin, a.handleLogs))
	// Debug for a while: raised from the Logs page, back to the install's level by itself.
	mux.HandleFunc("GET /api/v1/logs/level", a.requireRole(auth.RoleAdmin, a.handleGetLogLevel))
	mux.HandleFunc("PUT /api/v1/logs/level", a.requireRole(auth.RoleAdmin, a.handleSetLogLevel))
	// The whole history on disk as a zip (the admin's own copy), and the scrubbed support
	// bundle meant for sharing.
	mux.HandleFunc("GET /api/v1/logs/download", a.requireRole(auth.RoleAdmin, a.handleLogsDownload))
	mux.HandleFunc("GET /api/v1/system/support-bundle", a.requireRole(auth.RoleAdmin, a.handleSupportBundle))
	mux.HandleFunc("GET /api/v1/recycle", a.requireRole(auth.RoleManager, a.handleRecycleStats))
	mux.HandleFunc("GET /api/v1/recycle/mode", a.requireRole(auth.RoleManager, a.handleRecycleMode))
	mux.HandleFunc("GET /api/v1/recycle/items", a.requireRole(auth.RoleManager, a.handleRecycleItems))
	// Emptying the bin, or purging one item from it, is the last step before a file is
	// gone for good: admin only. Restoring stays with managers.
	mux.HandleFunc("POST /api/v1/recycle/empty", a.requireRole(auth.RoleAdmin, a.handleRecycleEmpty))
	mux.HandleFunc("POST /api/v1/recycle/restore", a.requireRole(auth.RoleManager, a.handleRecycleRestore))
	mux.HandleFunc("POST /api/v1/recycle/delete", a.requireRole(auth.RoleAdmin, a.handleRecycleDeleteItem))
	// Admin only: a backup holds API keys, the Plex token and password hashes.
	mux.HandleFunc("GET /api/v1/system/backups", a.requireRole(auth.RoleAdmin, a.handleBackupsList))
	mux.HandleFunc("POST /api/v1/system/backups", a.requireRole(auth.RoleAdmin, a.handleBackupNow))
	mux.HandleFunc("PUT /api/v1/system/backups/settings", a.requireRole(auth.RoleAdmin, a.handleBackupSettings))
	mux.HandleFunc("GET /api/v1/system/backups/{name}/download", a.requireRole(auth.RoleAdmin, a.handleBackupDownload))
	mux.HandleFunc("DELETE /api/v1/system/backups/{name}", a.requireRole(auth.RoleAdmin, a.handleBackupDelete))
	mux.HandleFunc("POST /api/v1/system/backups/{name}/restore", a.requireRole(auth.RoleAdmin, a.handleBackupRestore))
	mux.HandleFunc("DELETE /api/v1/system/backups/restore-pending", a.requireRole(auth.RoleAdmin, a.handleBackupRestoreCancel))
	mux.HandleFunc("POST /api/v1/system/backups/upload", a.requireRole(auth.RoleAdmin, a.handleBackupUpload).uploads())
	mux.HandleFunc("GET /api/v1/convert/hardware", a.requireRole(auth.RoleManager, a.handleConvertHardware))
	mux.HandleFunc("GET /api/v1/convert/status", a.requireRole(auth.RoleManager, a.handleConvertStatus))
	mux.HandleFunc("GET /api/v1/convert/settings", a.requireRole(auth.RoleManager, a.handleConvertSettings))
	mux.HandleFunc("PUT /api/v1/convert/settings", a.requireRole(auth.RoleManager, a.handleConvertSettingsUpdate))
	mux.HandleFunc("GET /api/v1/convert/library", a.requireRole(auth.RoleManager, a.handleConvertLibrary))
	mux.HandleFunc("GET /api/v1/convert/plan", a.requireRole(auth.RoleManager, a.handleConvertPlan))
	mux.HandleFunc("GET /api/v1/convert/auto-preview", a.requireRole(auth.RoleManager, a.handleConvertAutoPreview))
	mux.HandleFunc("GET /api/v1/convert/exclusions", a.requireRole(auth.RoleManager, a.handleConvertExclusions))
	mux.HandleFunc("PUT /api/v1/convert/exclusions", a.requireRole(auth.RoleManager, a.handleConvertExclusionSet))
	mux.HandleFunc("GET /api/v1/convert/stats", a.requireRole(auth.RoleManager, a.handleConvertStats))
	mux.HandleFunc("GET /api/v1/convert/jobs", a.requireRole(auth.RoleManager, a.handleConvertJobs))
	mux.HandleFunc("GET /api/v1/convert/logs", a.requireRole(auth.RoleManager, a.handleConvertLogs))
	mux.HandleFunc("GET /api/v1/convert/history", a.requireRole(auth.RoleManager, a.handleConvertHistory))
	mux.HandleFunc("GET /api/v1/convert/history/{id}", a.requireRole(auth.RoleManager, a.handleConvertHistoryEntry))
	mux.HandleFunc("POST /api/v1/convert/history/{id}/release", a.requireRole(auth.RoleManager, a.handleConvertHoldRelease))
	mux.HandleFunc("POST /api/v1/convert/history/{id}/revert", a.requireRole(auth.RoleManager, a.handleConvertRevert))
	mux.HandleFunc("POST /api/v1/convert/history/release", a.requireRole(auth.RoleManager, a.handleConvertHoldReleaseOlder))
	mux.HandleFunc("POST /api/v1/convert/reindex", a.requireRole(auth.RoleManager, a.handleConvertReindex))
	mux.HandleFunc("GET /api/v1/convert/reindex", a.requireRole(auth.RoleManager, a.handleConvertReindexStatus))
	mux.HandleFunc("POST /api/v1/convert/requests", a.requireRole(auth.RoleManager, a.handleConvertRequest))
	mux.HandleFunc("DELETE /api/v1/convert/requests", a.requireRole(auth.RoleManager, a.handleConvertRequestCancel))
	mux.HandleFunc("POST /api/v1/convert/series/{series}", a.requireRole(auth.RoleManager, a.handleConvertSeries))
	mux.HandleFunc("POST /api/v1/convert/jobs/{id}/cancel", a.requireRole(auth.RoleManager, a.handleConvertCancel))
	mux.HandleFunc("POST /api/v1/convert/compare", a.requireRole(auth.RoleManager, a.handleConvertCompare))
	mux.HandleFunc("GET /api/v1/convert/compare", a.requireRole(auth.RoleManager, a.handleConvertCompareStatus))
	mux.HandleFunc("GET /api/v1/convert/compare/files/{name}", a.requireRole(auth.RoleManager, a.handleConvertCompareFile))
	mux.HandleFunc("GET /api/v1/convert/blocklist", a.requireRole(auth.RoleManager, a.handleConvertBlocklist))
	mux.HandleFunc("GET /api/v1/convert/skips", a.requireRole(auth.RoleManager, a.handleConvertSkips))
	mux.HandleFunc("POST /api/v1/convert/skips/clear", a.requireRole(auth.RoleManager, a.handleConvertSkipsClear))
	mux.HandleFunc("POST /api/v1/convert/blocklist/clear", a.requireRole(auth.RoleManager, a.handleConvertBlocklistClear))
	mux.HandleFunc("GET /api/v1/convert/devices", a.requireRole(auth.RoleManager, a.handleConvertDevices))

	// Insights (Tautulli replacement — Plex watch monitoring). I0: connection config + test.
	mux.HandleFunc("GET /api/v1/insights/plex", a.requireRole(auth.RoleManager, a.handleInsightsConfig))
	// The Plex connection (address, token, Sign in with Plex) is the admin's, like Jellyfin's:
	// the server it names gates Plex sign-in. Managers keep monitoring and Test of the saved one.
	mux.HandleFunc("PUT /api/v1/insights/plex", a.requireRole(auth.RoleAdmin, a.handleUpdateInsightsConfig))
	mux.HandleFunc("PUT /api/v1/insights/plex/monitoring", a.requireRole(auth.RoleManager, a.handlePlexMonitoring))
	mux.HandleFunc("POST /api/v1/insights/plex/test", a.requireRole(auth.RoleManager, a.handleInsightsTest))
	mux.HandleFunc("POST /api/v1/insights/plex/auth", a.requireRole(auth.RoleAdmin, a.handleInsightsPlexAuthStart))
	mux.HandleFunc("GET /api/v1/insights/plex/auth/{id}", a.requireRole(auth.RoleAdmin, a.handleInsightsPlexAuthPoll))
	// Library updates: scan-after-changes toggle, path mappings, Test / Scan now.
	mux.HandleFunc("GET /api/v1/insights/plex/scan", a.requireRole(auth.RoleManager, a.handlePlexScanView))
	mux.HandleFunc("PUT /api/v1/insights/plex/scan", a.requireRole(auth.RoleManager, a.handlePlexScanSave))
	mux.HandleFunc("POST /api/v1/insights/plex/scan/test", a.requireRole(auth.RoleManager, a.handlePlexScanTest))
	// Watch on Plex: anyone signed in may ask for a title's app.plex.tv link (no token,
	// no server address in it); 204 when Plex doesn't have it.
	mux.HandleFunc("GET /api/v1/plex/link", a.signedIn(a.handlePlexLink).ext())
	// Watch links on every media server that has a title (Plex's app.plex.tv page,
	// Jellyfin's at its public address — never a key or an internal address), the
	// caller's own server first. Signed in, like /plex/link: each opens the server's own
	// sign-in.
	mux.HandleFunc("GET /api/v1/media/links", a.signedIn(a.handleMediaLinks).ext())
	// Jellyfin: the connection (the API key is a credential, so saving it is an admin's
	// job; it never comes back), its Test, and its library updates like Plex's.
	mux.HandleFunc("GET /api/v1/jellyfin", a.requireRole(auth.RoleManager, a.handleJellyfinConfig))
	mux.HandleFunc("PUT /api/v1/jellyfin", a.requireRole(auth.RoleAdmin, a.handleJellyfinSave))
	mux.HandleFunc("DELETE /api/v1/jellyfin", a.requireRole(auth.RoleAdmin, a.handleJellyfinDisconnect))
	mux.HandleFunc("POST /api/v1/jellyfin/test", a.requireRole(auth.RoleManager, a.handleJellyfinTest))
	mux.HandleFunc("GET /api/v1/jellyfin/scan", a.requireRole(auth.RoleManager, a.handleJellyfinScanView))
	mux.HandleFunc("PUT /api/v1/jellyfin/scan", a.requireRole(auth.RoleManager, a.handleJellyfinScanSave))
	mux.HandleFunc("POST /api/v1/jellyfin/scan/test", a.requireRole(auth.RoleManager, a.handleJellyfinScanTest))
	// Watch monitoring on Jellyfin: a switch and an interval, a manager's like Plex's.
	mux.HandleFunc("PUT /api/v1/jellyfin/monitoring", a.requireRole(auth.RoleManager, a.handleJellyfinMonitoring))
	// Debrid (TorBox): the switch, its key and the cache indicator (debrid.go).
	a.registerDebridRoutes(mux)
	// Every /insights read takes ?server=plex|jellyfin (both when absent); servers lists them.
	mux.HandleFunc("GET /api/v1/insights/servers", a.requireRole(auth.RoleManager, a.handleInsightsServers))
	mux.HandleFunc("GET /api/v1/insights/activity", a.requireRole(auth.RoleManager, a.handleInsightsActivity))
	mux.HandleFunc("GET /api/v1/insights/history", a.requireRole(auth.RoleManager, a.handleInsightsHistory))
	mux.HandleFunc("GET /api/v1/insights/history.csv", a.requireRole(auth.RoleManager, a.handleInsightsHistoryCSV))
	mux.HandleFunc("GET /api/v1/insights/stats", a.requireRole(auth.RoleManager, a.handleInsightsStats))
	mux.HandleFunc("GET /api/v1/insights/graphs", a.requireRole(auth.RoleManager, a.handleInsightsGraphs))
	mux.HandleFunc("GET /api/v1/insights/reliability", a.requireRole(auth.RoleManager, a.handleInsightsReliability))
	mux.HandleFunc("GET /api/v1/insights/users", a.requireRole(auth.RoleManager, a.handleInsightsUsers))
	mux.HandleFunc("GET /api/v1/insights/users/{id}", a.requireRole(auth.RoleManager, a.handleInsightsPerson))
	mux.HandleFunc("GET /api/v1/insights/libraries", a.requireRole(auth.RoleManager, a.handleInsightsLibraries))
	mux.HandleFunc("GET /api/v1/insights/library", a.requireRole(auth.RoleManager, a.handleInsightsLibrary))
	mux.HandleFunc("GET /api/v1/insights/recently-added", a.requireRole(auth.RoleManager, a.handleInsightsRecentlyAdded))
	mux.HandleFunc("GET /api/v1/insights/image", a.requireRole(auth.RoleManager, a.handleInsightsImage))

	// Subtitles (Bazarr replacement — external SRT sidecars over the Movies/Series catalogs).
	mux.HandleFunc("GET /api/v1/subtitles/library", a.requireRole(auth.RoleManager, a.handleSubtitleLibrary))
	mux.HandleFunc("GET /api/v1/subtitles/coverage", a.requireRole(auth.RoleManager, a.handleSubtitleCoverage))
	mux.HandleFunc("POST /api/v1/subtitles/library/rescan", a.requireRole(auth.RoleManager, a.handleSubtitleRescan))
	mux.HandleFunc("GET /api/v1/subtitles/models", a.requireRole(auth.RoleManager, a.handleSubtitleModels))
	mux.HandleFunc("POST /api/v1/subtitles/models/{name}", a.requireRole(auth.RoleManager, a.handleSubtitleDownloadModel))
	mux.HandleFunc("GET /api/v1/subtitles/jobs", a.requireRole(auth.RoleManager, a.handleSubtitleJobs))
	mux.HandleFunc("POST /api/v1/subtitles/jobs/clear", a.requireRole(auth.RoleManager, a.handleSubtitleClearQueue))
	mux.HandleFunc("POST /api/v1/subtitles/jobs/{id}/cancel", a.requireRole(auth.RoleManager, a.handleSubtitleCancelJob))
	mux.HandleFunc("GET /api/v1/subtitles/logs", a.requireRole(auth.RoleManager, a.handleSubtitleLogs))
	mux.HandleFunc("GET /api/v1/subtitles/history", a.requireRole(auth.RoleManager, a.handleSubtitleHistory))
	mux.HandleFunc("POST /api/v1/subtitles/sync-check", a.requireRole(auth.RoleManager, a.handleSubtitleSyncCheck))
	mux.HandleFunc("POST /api/v1/subtitles/sync-fix", a.requireRole(auth.RoleManager, a.handleSubtitleSyncFix))
	mux.HandleFunc("POST /api/v1/subtitles/sync-fix/series/{id}", a.requireRole(auth.RoleManager, a.handleSubtitleSyncFixSeries))
	mux.HandleFunc("POST /api/v1/subtitles/redo", a.requireRole(auth.RoleManager, a.handleSubtitleRedo))
	mux.HandleFunc("GET /api/v1/subtitles/attention", a.requireRole(auth.RoleManager, a.handleSubtitleAttention))
	mux.HandleFunc("POST /api/v1/subtitles/retry", a.requireRole(auth.RoleManager, a.handleSubtitleRetry))
	mux.HandleFunc("POST /api/v1/subtitles/sweep", a.requireRole(auth.RoleManager, a.handleSubtitleSweep))
	mux.HandleFunc("POST /api/v1/subtitles/library/movies/{id}", a.requireRole(auth.RoleManager, a.handleSubtitleQueueMovie))
	mux.HandleFunc("POST /api/v1/subtitles/library/episodes/{series}/{season}/{episode}", a.requireRole(auth.RoleManager, a.handleSubtitleQueueEpisode))
	mux.HandleFunc("POST /api/v1/subtitles/library/series/{id}", a.requireRole(auth.RoleManager, a.handleSubtitleQueueSeries))
	mux.HandleFunc("GET /api/v1/subtitles/settings", a.requireRole(auth.RoleManager, a.handleGetSubtitleSettings))
	mux.HandleFunc("PUT /api/v1/subtitles/settings", a.requireRole(auth.RoleManager, a.handleUpdateSubtitleSettings))
	mux.HandleFunc("POST /api/v1/subtitles/movies/{id}/orphans/adopt", a.requireRole(auth.RoleManager, a.handleSubtitleAdoptOrphan))
	mux.HandleFunc("POST /api/v1/subtitles/movies/{id}/orphans/replace", a.requireRole(auth.RoleManager, a.handleSubtitleReplaceOrphan))
	mux.HandleFunc("POST /api/v1/subtitles/orphans/bulk", a.requireRole(auth.RoleManager, a.handleSubtitleBulkOrphans))
	mux.HandleFunc("GET /api/v1/subtitles/profiles", a.requireRole(auth.RoleManager, a.handleSubtitleProfiles))
	mux.HandleFunc("POST /api/v1/subtitles/profiles", a.requireRole(auth.RoleManager, a.handleCreateSubtitleProfile))
	mux.HandleFunc("PUT /api/v1/subtitles/profiles/{id}", a.requireRole(auth.RoleManager, a.handleUpdateSubtitleProfile))
	mux.HandleFunc("DELETE /api/v1/subtitles/profiles/{id}", a.requireRole(auth.RoleManager, a.handleDeleteSubtitleProfile))
	mux.HandleFunc("PUT /api/v1/subtitles/overrides/{kind}/{id}", a.requireRole(auth.RoleManager, a.handleSetSubtitleOverride))
	mux.HandleFunc("DELETE /api/v1/subtitles/overrides/{kind}/{id}", a.requireRole(auth.RoleManager, a.handleClearSubtitleOverride))
	mux.HandleFunc("GET /api/v1/subtitles/file", a.requireRole(auth.RoleManager, a.handleSubtitleFile))
	mux.HandleFunc("POST /api/v1/subtitles/file/shift", a.requireRole(auth.RoleManager, a.handleSubtitleFileShift))
	mux.HandleFunc("DELETE /api/v1/subtitles/file", a.requireRole(auth.RoleManager, a.handleSubtitleFileDelete))
	mux.HandleFunc("POST /api/v1/subtitles/search", a.requireRole(auth.RoleManager, a.handleSubtitleSearch))

	// Books (Readarr replacement — Open Library metadata + ebook acquisition).
	mux.HandleFunc("GET /api/v1/books", a.requireRole(auth.RoleManager, a.handleListBooks))
	mux.HandleFunc("GET /api/v1/books/lookup", a.requireRole(auth.RoleManager, a.handleLookupBooks))
	mux.HandleFunc("POST /api/v1/books/upgrade", a.requireRole(auth.RoleManager, a.handleStartBookUpgrade))
	mux.HandleFunc("GET /api/v1/books/upgrade", a.requireRole(auth.RoleManager, a.handleBookUpgradeStatus))
	mux.HandleFunc("POST /api/v1/books/scan", a.requireRole(auth.RoleManager, a.handleScanBookLibrary))
	// Book naming: the settings page's presets and live preview, then a library-wide
	// rename preview and its background apply.
	mux.HandleFunc("GET /api/v1/books/naming/presets", a.requireRole(auth.RoleManager, a.handleBookNamingPresets))
	mux.HandleFunc("GET /api/v1/books/naming/preview", a.requireRole(auth.RoleManager, a.handleBookNamingPreview))
	mux.HandleFunc("GET /api/v1/books/organize", a.requireRole(auth.RoleManager, a.handleBookOrganizePreview))
	mux.HandleFunc("POST /api/v1/books/organize", a.requireRole(auth.RoleManager, a.handleBookOrganizeApply))
	mux.HandleFunc("POST /api/v1/books/search-missing", a.requireRole(auth.RoleManager, a.handleStartBookSweep))
	mux.HandleFunc("GET /api/v1/books/search-missing", a.requireRole(auth.RoleManager, a.handleBookSweepStatus))
	mux.HandleFunc("POST /api/v1/books/author", a.requireRole(auth.RoleManager, a.handleAddAuthor))
	mux.HandleFunc("GET /api/v1/books/duplicates", a.requireRole(auth.RoleManager, a.handleBookDuplicates))
	mux.HandleFunc("POST /api/v1/books/duplicates/merge", a.requireRole(auth.RoleManager, a.handleMergeBookDuplicates))
	mux.HandleFunc("POST /api/v1/books/duplicates/ignore", a.requireRole(auth.RoleManager, a.handleIgnoreBookDuplicates))
	mux.HandleFunc("POST /api/v1/books", a.requireRole(auth.RoleManager, a.handleAddBook))
	mux.HandleFunc("POST /api/v1/books/{id}/search", a.requireRole(auth.RoleManager, a.handleSearchBook))
	mux.HandleFunc("POST /api/v1/books/{id}/refresh", a.requireRole(auth.RoleManager, a.handleRefreshBook))
	mux.HandleFunc("GET /api/v1/books/{id}/releases", a.requireRole(auth.RoleManager, a.handleBookReleases))
	mux.HandleFunc("POST /api/v1/books/{id}/grab", a.requireRole(auth.RoleManager, a.handleGrabBook))
	mux.HandleFunc("GET /api/v1/books/{id}/manualimport", a.requireRole(auth.RoleManager, a.handleBookManualImportList))
	mux.HandleFunc("POST /api/v1/books/{id}/manualimport", a.requireRole(auth.RoleManager, a.handleBookManualImport))
	mux.HandleFunc("GET /api/v1/books/{id}/manualimport/suggestions", a.requireRole(auth.RoleManager, a.handleBookImportSuggestions))
	mux.HandleFunc("POST /api/v1/books/{id}/rename", a.requireRole(auth.RoleManager, a.handleBookRename))
	mux.HandleFunc("GET /api/v1/books/{id}/history", a.requireRole(auth.RoleManager, a.handleBookHistory))
	mux.HandleFunc("POST /api/v1/books/{id}/rematch", a.requireRole(auth.RoleManager, a.handleRematchBook))
	mux.HandleFunc("GET /api/v1/books/{id}/edition-files", a.requireRole(auth.RoleManager, a.handleBookEditionFiles))
	mux.HandleFunc("GET /api/v1/books/{id}/ebook", a.signedIn(a.handleBookEbook).ext())
	mux.HandleFunc("POST /api/v1/books/{id}/audio-versions", a.requireRole(auth.RoleManager, a.handleAddAudioVersion))
	mux.HandleFunc("PUT /api/v1/books/{id}/audio-versions/{vid}", a.requireRole(auth.RoleManager, a.handleUpdateAudioVersion))
	mux.HandleFunc("DELETE /api/v1/books/{id}/audio-versions/{vid}", a.requireRole(auth.RoleManager, a.handleDeleteAudioVersion))
	mux.HandleFunc("DELETE /api/v1/books/{id}/audio-versions/{vid}/file", a.requireRole(auth.RoleManager, a.handleDeleteAudioVersionFile))
	mux.HandleFunc("POST /api/v1/books/{id}/audio-versions/{vid}/search", a.requireRole(auth.RoleManager, a.handleSearchAudioVersion))
	mux.HandleFunc("POST /api/v1/books/{id}/merge-audiobook", a.requireRole(auth.RoleManager, a.handleMergeAudiobook))
	// Music (Lidarr replacement - MusicBrainz metadata + album acquisition). A preview that's
	// off by default: musicRoute 404s every endpoint while it's switched off. It sits inside
	// the auth wrapper so an anonymous caller still gets 401 and learns nothing about it.
	mux.HandleFunc("GET /api/v1/music/artists", a.requireRole(auth.RoleManager, a.musicRoute(a.handleListArtists)))
	mux.HandleFunc("GET /api/v1/music/lookup", a.requireRole(auth.RoleManager, a.musicRoute(a.handleLookupArtists)))
	mux.HandleFunc("POST /api/v1/music/scan", a.requireRole(auth.RoleManager, a.musicRoute(a.handleScanMusicLibrary)))
	mux.HandleFunc("GET /api/v1/music/scan", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicScanStatus)))
	mux.HandleFunc("GET /api/v1/music/search-missing", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMissingTracksCount)))
	mux.HandleFunc("POST /api/v1/music/search-missing", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSearchAllMissing)))
	mux.HandleFunc("POST /api/v1/music/albums/{id}/search-missing", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSearchAlbumMissing)))
	mux.HandleFunc("POST /api/v1/music/artists", a.requireRole(auth.RoleManager, a.musicRoute(a.handleAddArtist)))
	mux.HandleFunc("GET /api/v1/music/artists/{id}", a.requireRole(auth.RoleManager, a.musicRoute(a.handleGetArtist)))
	mux.HandleFunc("POST /api/v1/music/artists/{id}/refresh", a.requireRole(auth.RoleManager, a.musicRoute(a.handleRefreshArtist)))
	mux.HandleFunc("POST /api/v1/music/artists/{id}/discography", a.requireRole(auth.RoleManager, a.musicRoute(a.handleGrabDiscography)))
	mux.HandleFunc("PUT /api/v1/music/artists/{id}/monitor", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSetArtistMonitored)))
	mux.HandleFunc("PUT /api/v1/music/artists/{id}/profile", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSetArtistProfile)))
	mux.HandleFunc("DELETE /api/v1/music/artists/{id}", a.requireRole(auth.RoleManager, a.musicRoute(a.handleDeleteArtist)))
	mux.HandleFunc("GET /api/v1/music/artists/{id}/history", a.requireRole(auth.RoleManager, a.musicRoute(a.handleArtistHistory)))
	mux.HandleFunc("GET /api/v1/music/artists/{id}/options", a.requireRole(auth.RoleManager, a.musicRoute(a.handleArtistOptions)))
	mux.HandleFunc("PUT /api/v1/music/artists/{id}/options", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSetArtistOptions)))
	mux.HandleFunc("POST /api/v1/music/artists/{id}/options/apply", a.requireRole(auth.RoleManager, a.musicRoute(a.handleApplyArtistOptions)))
	mux.HandleFunc("GET /api/v1/music/release-defaults", a.requireRole(auth.RoleManager, a.musicRoute(a.handleGetReleaseDefaults)))
	mux.HandleFunc("PUT /api/v1/music/release-defaults", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSetReleaseDefaults)))
	mux.HandleFunc("GET /api/v1/music/new-releases", a.requireRole(auth.RoleManager, a.musicRoute(a.handleNewReleases)))
	mux.HandleFunc("GET /api/v1/music/albums/{id}", a.requireRole(auth.RoleManager, a.musicRoute(a.handleGetAlbum)))
	// Searching from the album and artist pages (MUS-09, MUS-16, MUS-17): music_search.go.
	mux.HandleFunc("POST /api/v1/music/artists/{id}/search", a.requireRole(auth.RoleManager, a.musicRoute(a.handleArtistSearch)))
	mux.HandleFunc("GET /api/v1/music/albums/{id}/releases", a.requireRole(auth.RoleManager, a.musicRoute(a.handleAlbumReleases)))
	mux.HandleFunc("POST /api/v1/music/albums/{id}/grab", a.requireRole(auth.RoleManager, a.musicRoute(a.handleGrabAlbum)))
	mux.HandleFunc("GET /api/v1/music/albums/{id}/search-state", a.requireRole(auth.RoleManager, a.musicRoute(a.handleAlbumSearchState)))
	mux.HandleFunc("PUT /api/v1/music/albums/{id}/monitor", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSetAlbumMonitored)))
	mux.HandleFunc("POST /api/v1/music/albums/{id}/notes/{note}/resolve", a.requireRole(auth.RoleManager, a.musicRoute(a.handleResolveAlbumNote)))
	// Music placement (MUS-33, MUS-34): naming templates with a live preview, an album's
	// rename preview and apply, the library-wide rename (preview, then a job), and a retag
	// job (house tags into a staging copy, swapped in; originals to the recycle bin).
	mux.HandleFunc("GET /api/v1/music/naming/presets", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicNamingPresets)))
	mux.HandleFunc("GET /api/v1/music/naming/preview", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicNamingPreview)))
	mux.HandleFunc("GET /api/v1/music/albums/{id}/rename", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicAlbumRenamePreview)))
	mux.HandleFunc("POST /api/v1/music/albums/{id}/rename", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicAlbumRename)))
	mux.HandleFunc("POST /api/v1/music/albums/{id}/retag", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicAlbumRetag)))
	mux.HandleFunc("GET /api/v1/music/organize", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicOrganizePreview)))
	mux.HandleFunc("POST /api/v1/music/organize", a.requireRole(auth.RoleManager, a.musicRoute(a.handleMusicOrganizeApply)))
	mux.HandleFunc("GET /api/v1/music/albums/{id}/editions", a.requireRole(auth.RoleManager, a.musicRoute(a.handleAlbumEditions)))
	mux.HandleFunc("PUT /api/v1/music/albums/{id}/edition", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSetAlbumEdition)))
	mux.HandleFunc("GET /api/v1/music/matching", a.requireRole(auth.RoleManager, a.musicRoute(a.handleGetMusicMatching)))
	mux.HandleFunc("PUT /api/v1/music/matching", a.requireRole(auth.RoleManager, a.musicRoute(a.handleSetMusicMatching)))

	// Books Discover (Open Library browse/search + author catalogues).
	mux.HandleFunc("GET /api/v1/books/discover/trending", a.signedIn(a.handleBookDiscoverTrending).ext())
	mux.HandleFunc("GET /api/v1/books/discover/browse/{kind}", a.signedIn(a.handleBookDiscoverBrowse).ext())
	mux.HandleFunc("GET /api/v1/books/discover/recommended", a.signedIn(a.handleBookDiscoverRecommended).ext())
	mux.HandleFunc("GET /api/v1/books/discover/search", a.signedIn(a.handleBookDiscoverSearch).ext())
	mux.HandleFunc("GET /api/v1/books/discover/authors", a.signedIn(a.handleBookAuthorSearch).ext())
	mux.HandleFunc("GET /api/v1/books/discover/authors/{key}/works", a.signedIn(a.handleBookAuthorWorks).ext())
	mux.HandleFunc("GET /api/v1/books/discover/authors/{key}", a.signedIn(a.handleBookAuthorDetail).ext())
	mux.HandleFunc("GET /api/v1/books/discover/similar", a.signedIn(a.handleBookDiscoverSimilar).ext())
	mux.HandleFunc("GET /api/v1/books/authors/images", a.requireRole(auth.RoleManager, a.handleBookAuthorImages))
	// Authors as rows of their own (bookauthors.go): not under /books/authors/{id}, which
	// would overlap /books/{id}/series and the like and panic at startup.
	mux.HandleFunc("GET /api/v1/book-authors", a.requireRole(auth.RoleManager, a.handleListBookAuthors))
	mux.HandleFunc("GET /api/v1/book-authors/{id}", a.requireRole(auth.RoleManager, a.handleGetBookAuthor))
	mux.HandleFunc("PUT /api/v1/book-authors/{id}", a.requireRole(auth.RoleManager, a.handleUpdateBookAuthor))
	mux.HandleFunc("POST /api/v1/books/{id}/series/add-missing", a.requireRole(auth.RoleManager, a.handleAddMissingInSeries))
	mux.HandleFunc("GET /api/v1/books/discover/subjects/{name}", a.signedIn(a.handleBookDiscoverSubject).ext())
	mux.HandleFunc("GET /api/v1/books/discover/detail", a.signedIn(a.handleBookDiscoverDetail).ext())
	mux.HandleFunc("GET /api/v1/books/{id}/covers", a.requireRole(auth.RoleManager, a.handleBookCovers))
	// Off-LAN too: My Books shows uploaded covers away from home, and the handler serves
	// nothing but the cover file.
	mux.HandleFunc("GET /api/v1/books/{id}/cover-image", a.signedIn(a.handleBookCoverImage).ext())
	mux.HandleFunc("PUT /api/v1/books/{id}/cover", a.requireRole(auth.RoleManager, a.handleSetBookCover))
	mux.HandleFunc("POST /api/v1/books/{id}/cover", a.requireRole(auth.RoleManager, a.handleUploadBookCover).uploads())
	mux.HandleFunc("GET /api/v1/books/{id}", a.requireRole(auth.RoleManager, a.handleGetBook))
	mux.HandleFunc("PUT /api/v1/books/{id}/monitor", a.requireRole(auth.RoleManager, a.handleSetBookMonitored))
	mux.HandleFunc("PUT /api/v1/books/{id}/keep-catalogue", a.requireRole(auth.RoleManager, a.handleSetBookKeepCatalogue))
	mux.HandleFunc("PUT /api/v1/books/{id}/profile", a.requireRole(auth.RoleManager, a.handleSetBookProfile))
	mux.HandleFunc("PUT /api/v1/books/{id}/metadata", a.requireRole(auth.RoleManager, a.handleOverrideBookMetadata))
	// Hand edits to a book's details over the catalogue's, field by field (book_edits.go).
	mux.HandleFunc("PUT /api/v1/books/{id}/details", a.requireRole(auth.RoleManager, a.handleEditBookDetails))
	mux.HandleFunc("DELETE /api/v1/books/{id}/file", a.requireRole(auth.RoleManager, a.handleDeleteBookFile))
	mux.HandleFunc("DELETE /api/v1/books/{id}", a.requireRole(auth.RoleManager, a.handleDeleteBook))

	// The shared language table (internal/langs) for pickers and chips: static data.
	mux.HandleFunc("GET /api/v1/languages", a.signedIn(a.handleLanguages))

	// Discover (browse trending/popular/upcoming/by-genre; enriched with library status).
	mux.HandleFunc("GET /api/v1/calendar", a.signedIn(a.handleCalendar))
	// The personal calendar feed (calendar_ics.go). Its link carries its own token, so the
	// feed is public and reachable from outside (Google Calendar fetches from the
	// internet); the token opens this route only. Making or turning off the link is
	// signed in and, like the Calendar, LAN-only for requesters.
	mux.HandleFunc("GET /api/v1/calendar.ics", a.public(a.handleCalendarICS).ext())
	mux.HandleFunc("GET /api/v1/me/calendar-feed", a.signedIn(a.handleMyCalendarFeed))
	mux.HandleFunc("POST /api/v1/me/calendar-feed", a.signedIn(a.handleRotateCalendarFeed))
	mux.HandleFunc("DELETE /api/v1/me/calendar-feed", a.signedIn(a.handleRevokeCalendarFeed))
	mux.HandleFunc("GET /api/v1/discover/trending", a.signedIn(a.handleDiscoverTrending).ext())
	mux.HandleFunc("GET /api/v1/discover/popular", a.signedIn(a.handleDiscoverPopular).ext())
	mux.HandleFunc("GET /api/v1/discover/upcoming", a.signedIn(a.handleDiscoverUpcoming).ext())
	mux.HandleFunc("GET /api/v1/discover/recommended", a.signedIn(a.handleDiscoverRecommended).ext())
	mux.HandleFunc("GET /api/v1/discover/search", a.signedIn(a.handleDiscoverSearch).ext())
	mux.HandleFunc("GET /api/v1/discover/genres", a.signedIn(a.handleDiscoverGenres).ext())
	mux.HandleFunc("GET /api/v1/discover/rows/{kind}", a.signedIn(a.handleDiscoverRow).ext())
	mux.HandleFunc("GET /api/v1/discover/providers", a.signedIn(a.handleDiscoverProviders).ext())
	mux.HandleFunc("GET /api/v1/discover/provider", a.signedIn(a.handleDiscoverProviderNew).ext())
	mux.HandleFunc("GET /api/v1/discover/because", a.signedIn(a.handleDiscoverBecause).ext())
	mux.HandleFunc("GET /api/v1/discover/collections", a.signedIn(a.handleDiscoverCollections).ext())
	mux.HandleFunc("GET /api/v1/discover/recently-added", a.signedIn(a.handleDiscoverRecentlyAdded).ext())
	mux.HandleFunc("GET /api/v1/discover/browse", a.signedIn(a.handleDiscoverBrowse).ext())
	mux.HandleFunc("GET /api/v1/discover/person/{id}", a.signedIn(a.handleDiscoverPerson).ext())
	mux.HandleFunc("GET /api/v1/discover/collection/{id}", a.signedIn(a.handleDiscoverCollection).ext())
	mux.HandleFunc("GET /api/v1/discover", a.signedIn(a.handleDiscoverByGenre).ext())
	mux.HandleFunc("GET /api/v1/media/{media}/{id}", a.signedIn(a.handleMediaDetail).ext())
	mux.HandleFunc("GET /api/v1/media/series/{id}/seasons", a.signedIn(a.handleSeriesSeasons).ext())
	mux.HandleFunc("GET /api/v1/movies/{id}/blocklist", a.requireRole(auth.RoleManager, a.handleListBlocklist))
	mux.HandleFunc("POST /api/v1/movies/{id}/blocklist", a.requireRole(auth.RoleManager, a.handleBlocklist))
	mux.HandleFunc("DELETE /api/v1/movies/{id}/blocklist/{bid}", a.requireRole(auth.RoleManager, a.handleUnblock))
	mux.HandleFunc("POST /api/v1/movies/{id}/refresh", a.requireRole(auth.RoleManager, a.handleRefreshMovie))
	mux.HandleFunc("PUT /api/v1/movies/{id}/monitor", a.requireRole(auth.RoleManager, a.handleSetMonitored))
	mux.HandleFunc("PUT /api/v1/movies/{id}/profile", a.requireRole(auth.RoleManager, a.handleSetProfile))
	mux.HandleFunc("POST /api/v1/movies/{id}/regrab", a.requireRole(auth.RoleManager, a.handleRegrab))
	mux.HandleFunc("PUT /api/v1/movies/{id}/availability", a.requireRole(auth.RoleManager, a.handleSetAvailability))
	mux.HandleFunc("GET /api/v1/movies/{id}/manualimport", a.requireRole(auth.RoleManager, a.handleManualImportList))
	mux.HandleFunc("POST /api/v1/movies/{id}/manualimport", a.requireRole(auth.RoleManager, a.handleManualImport))
	mux.HandleFunc("GET /api/v1/movies/{id}/manualimport/suggestions", a.requireRole(auth.RoleManager, a.handleMovieImportSuggestions))
	// The manual-import folder picker (importpicker.go): browse and search inside the
	// import roots only, by the same staff who may import from them.
	mux.HandleFunc("GET /api/v1/manualimport/folders", a.requireRole(auth.RoleManager, a.handleImportBrowse))
	mux.HandleFunc("GET /api/v1/manualimport/search", a.requireRole(auth.RoleManager, a.handleImportSearch))
	mux.HandleFunc("GET /api/v1/movies/{id}/rename", a.requireRole(auth.RoleManager, a.handleRenamePreview))
	mux.HandleFunc("POST /api/v1/movies/{id}/rename", a.requireRole(auth.RoleManager, a.handleRename))
	// Multi-version tracks (opt-in)
	mux.HandleFunc("GET /api/v1/movies/{id}/versions", a.requireRole(auth.RoleManager, a.handleListVersions))
	mux.HandleFunc("GET /api/v1/movies/{id}/other-files", a.requireRole(auth.RoleManager, a.handleMovieOtherFiles))
	mux.HandleFunc("POST /api/v1/movies/{id}/versions", a.requireRole(auth.RoleManager, a.handleAddVersion))
	mux.HandleFunc("PUT /api/v1/movies/{id}/versions/{vid}", a.requireRole(auth.RoleManager, a.handleUpdateVersion))
	mux.HandleFunc("DELETE /api/v1/movies/{id}/versions/{vid}/file", a.requireRole(auth.RoleManager, a.handleDeleteVersionFile))
	mux.HandleFunc("DELETE /api/v1/movies/{id}/versions/{vid}", a.requireRole(auth.RoleManager, a.handleDeleteVersion))
	mux.HandleFunc("DELETE /api/v1/movies/{id}/file", a.requireRole(auth.RoleManager, a.handleDeleteMovieFile))
	mux.HandleFunc("POST /api/v1/movies/{id}/file/forget", a.requireRole(auth.RoleManager, a.handleForgetMissingFile))
	mux.HandleFunc("GET /api/v1/movies/{id}/delete-preview", a.requireRole(auth.RoleManager, a.handleMovieDeletePreview))
	mux.HandleFunc("DELETE /api/v1/movies/{id}", a.requireRole(auth.RoleManager, a.handleDeleteMovie))

	// The OPDS catalogue for e-reader apps (opds.go): it signs readers in itself.
	a.registerOPDS(mux)

	ui := webui.Handler()
	mux.HandleFunc("/", a.public(a.spa(ui)).ext())
}

// module is a lightweight descriptor for the enable/disable model shown in /status.
type module struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"`
}

// modules lists what ships and whether each is switched on right now. Music is a preview,
// off by default; Books and Music follow their Settings toggles, the rest are always on.
func (a *api) modules(ctx context.Context) []module {
	return []module{
		{"movies", "Movies", true, "available"},
		{"series", "Series", true, "available"},
		{"books", "Books", a.booksEnabled(ctx), "available"},
		{"requests", "Requests", true, "available"},
		{"subtitles", "Subtitles", true, "available"},
		{"convert", "Convert", true, "available"},
		{"insights", "Insights", true, "available"},
		{"music", "Music", a.musicEnabled(ctx), "preview"},
	}
}

// musicOffMessage is what every Music endpoint answers while the module is switched off.
const musicOffMessage = "The Music module is turned off (Settings → System → Modules)"

// musicRoute 404s a Music endpoint while the module is switched off, so turning it off
// stops the manual actions (add, discography, scan…) as well as the background sweep.
// Checked per request, so switching it back on needs no restart.
func (a *api) musicRoute(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.musicEnabled(r.Context()) {
			a.writeError(w, http.StatusNotFound, musicOffMessage)
			return
		}
		h(w, r)
	}
}

func (a *api) handleHealth(w http.ResponseWriter, r *http.Request) {
	dbOK := a.deps.Store.Ping(r.Context()) == nil

	status, code := "ok", http.StatusOK
	if !dbOK {
		status, code = "degraded", http.StatusServiceUnavailable
	}

	body := map[string]any{
		"status":         status,
		"version":        buildinfo.Version,
		"commit":         buildinfo.Commit,
		"uptime_seconds": int(time.Since(a.start).Seconds()),
		"checks": map[string]string{
			"database": boolStatus(dbOK),
		},
	}
	// Only for callers inside the container (update.sh); everyone else gets the payload
	// above exactly.
	if a.isLocalCaller(r) {
		body["busy"] = a.healthBusy()
	}
	a.writeJSON(w, code, body)
}

func boolStatus(ok bool) string {
	if ok {
		return "ok"
	}
	return "down"
}

func (a *api) handleStatus(w http.ResponseWriter, r *http.Request) {
	// needs_setup lets the UI show first-run onboarding vs a login screen. Needs setup
	// until an admin exists (a lone requester shouldn't block bootstrap).
	needsSetup := false
	if n, err := a.deps.Auth.CountAdmins(r.Context()); err == nil {
		needsSetup = n == 0
	}
	_, authed := userFrom(r)

	out := map[string]any{
		"app":            "Arrmada",
		"version":        buildinfo.Version,
		"commit":         buildinfo.Commit,
		"started_at":     a.start.UTC().Format(time.RFC3339),
		"uptime_seconds": int(time.Since(a.start).Seconds()),
		"auth_enabled":   true, // always enforced; kept in the payload for the UI/API
		"needs_setup":    needsSetup,
		"authenticated":  authed,
		"plex_login":     a.deps.Settings.GetBool(r.Context(), "plex_login_enabled", false),
		"external":       isExternalRequest(r), // request came from outside the LAN → Discover-only
		// First-run setup refused from here (outside the LAN, ARRMADA_ALLOW_REMOTE_SETUP
		// unset): the page explains instead of offering a form that can't work.
		"setup_blocked": needsSetup && isExternalRequest(r) && !a.deps.Config.AllowRemoteSetup,

		// Sign in with Jellyfin, and whether its sheet offers Quick Connect.
		"jellyfin_login":        a.jellyfinLoginEnabled(r.Context()),
		"jellyfin_quickconnect": a.jellyfinLoginEnabled(r.Context()) && a.jellyfinQuickConnectOn(r.Context()),
		// "emby" when the Jellyfin slot is connected to an Emby server, so the app calls it
		// Emby. Said to signed-in callers, and to the login page while its sign-in is offered.
		"jellyfin_server_kind": a.jellyfinLoginKind(r.Context(), authed),

		"modules":       a.modules(r.Context()),
		"books_enabled": a.booksEnabled(r.Context()),
		"music_enabled": a.musicEnabled(r.Context()),
	}
	// Whether a TMDB key is set is configuration, so only signed-in callers learn it. The UI
	// uses it to show one role-aware "not set up" message instead of a failing row per feed.
	if authed {
		out["metadata_ready"] = a.metadataReady()
	}
	// Debrid's switch, for staff only and only while it's On or Paused: Off leaves the
	// payload exactly as it was before debrid existed, and the UI hides everything.
	if u, ok := userFrom(r); ok && u != nil && u.Role.AtLeast(auth.RoleManager) {
		if st := a.debridState(r.Context()); st.Active() {
			out["debrid"] = string(st)
		}
	}
	a.writeJSON(w, http.StatusOK, out)
}

func (a *api) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// Live data — never let a browser/proxy serve a stale API response.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		a.deps.Log.Error("failed to encode json response", "err", err)
	}
}

// writeError sends a uniform JSON error envelope.
func (a *api) writeError(w http.ResponseWriter, status int, message string) {
	a.writeJSON(w, status, map[string]string{"status": "error", "message": message})
}
