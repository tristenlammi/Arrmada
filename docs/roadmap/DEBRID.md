# Debrid (TorBox) as an optional second source

Status: Phases 0 to 4 built on `feat/debrid` (Phase 4: 2026-12-01); the rest is design. Based on `main` (highest migration 0356). Feasibility was tested in a separate spike (`C:\Projects\PlexStremio`: README "Live TorBox results" and "TorBox slot test", `analysis/tv-cache.csv`).

**Optional, off by default.** With the switch off Arrmada behaves exactly as today: no TorBox calls, no extra UI, no extra columns read. Turning it on adds a second place a file can come from; turning it off again never touches a local file.

The idea: a title's file is either on local disk (as today) or a link to the same media cached on TorBox. Plex and Jellyfin see one path either way, so users don't see a difference. **New requests** check TorBox first and are instant when the release is cached, otherwise they download locally as today. Titles already on disk show an indicator when TorBox has them cached; an admin *may* choose **Delete (Locally)** on such a title to free the disk, and it keeps playing from TorBox. A **keeper** job keeps debrid-backed titles in the TorBox account.

**Arrmada never deletes a local file because of debrid.** No job, sweep, policy or switch state removes local media. The only way a local file goes is an admin choosing Delete (Locally) (or the normal Delete) on that title.

## How TorBox works (what this design relies on)
- TorBox holds a large shared **cache** of torrents its users have downloaded. It can't be browsed or searched (the search service is gone); the only question it answers is *"is this exact torrent (by info hash) cached?"*
- To use a cached torrent you **add it to your own account**. For a cached hash that is instant (~1 s) and uses no download slot. Only what's in **your account** appears in the API file list and in WebDAV, so Plex/Jellyfin can only ever see your account's items, never the whole cache.
- Items nobody downloads from for 30 days are removed from your account (not from the cache); re-adding by hash brings them back if still cached.
- So Arrmada still needs the indexers: they say which releases exist and give their hashes. TorBox then turns "found it" into "available now" without a download.

## What was measured (spike, Australia, TorBox Standard)

- **Coverage:** S01E01 of all 482 shows in a real 35.3 TB TV library: **98.8% of the TB cached at 1080p+** (476 shows). Not cached: 2 shows (0.30 TB); below 1080p only: 2 (0.11 TB).
- **Adding a cached torrent:** 0.5–1.3 s (`createtorrent` → "Found Cached Torrent"). It lands `download_state=cached, active=false`. **Cached adds use no active slots:** 7 items on a 5-slot plan, with seeding on and off.
- **WebDAV lags; the API doesn't.** New items didn't appear in `webdav.torbox.app` (TorBox says the listing refreshes every ~15 min). `requestdl` returned a working direct link in 0.8 s, first byte 1.1 s later.
- **Streaming through rclone:** first byte ~1 s, one connection 50–75 Mb/s, 4 parallel connections ~280 Mb/s (TorBox limits per connection). `--vfs-read-chunk-streams 4` cut cold seeks from ~930 ms to ~390 ms.
- **Limits that matter:** items not downloaded for **30 days are removed** from the account; permanent storage (AirLock) is 300 GB / 500 GB / 1 TB per plan; max 200 GB per download (Essential/Standard); downloads with no progress for 2 days are removed; nothing is guaranteed against DMCA takedowns or policy changes. The search API host `search-api.torbox.app` no longer resolves; cache checks go by **hash** (`/v1/api/torrents/checkcached`, ≤50 per call, answers cached for 1 h).
- **Free plan:** WebDAV logs in but lists nothing, and there's no API. **A paid plan is required**; the settings check says so.

## Design

### The switch
- Setting `debrid.enabled` (`settings.GetBool`, default **false**), under Settings → Download clients → "Debrid (TorBox)". Every debrid code path checks it first and returns early when off: no client is built, no jobs are scheduled, no UI routes render, and badges and actions are hidden.
- **States:** *Off* (default) → *On* → *Paused* → *Off*.
  - **Paused:** existing debrid-backed titles keep playing and the keeper keeps running, but nothing new goes to TorBox (requests download locally) and Delete (Locally) is hidden. This is the "stop using it without breaking anything" state.
  - **Turning Off** with debrid-backed titles asks which of two things to do:
    1. **Bring them back locally:** each debrid-backed file is marked wanted with `search_paced = 1`, so the existing paced sweep re-downloads it at most 10 per sweep. Each link stays in place until its local file is imported, then gets replaced. The switch finishes turning off when none are left (progress shown).
    2. **Drop them:** links are removed, and those episodes or films become missing/wanted as if their files had been deleted. Nothing is searched unless the title is monitored.
  - Turning off never deletes or changes a local file. With no debrid-backed titles it's instant.
- **Connection check** when turning on: `GET /v1/api/user/me`. The plan must be paid (free plans have no API or WebDAV); the answer is shown (plan, slots, permanent storage).

### Provider interface
- New package `internal/debrid`: a `Provider` interface (`CheckCached(hashes)`, `Add(hash|magnet)`, `List()`, `Files(item)`, `Link(item, file)`, `Delete(item)`, `Account()`), with **TorBox** as the only implementation (`internal/debrid/torbox`). Keeping it behind an interface leaves room for another provider later; it isn't a goal now.
- TorBox calls: `checkcached?hash=a,b,…&format=list`, `createtorrent` (form: `magnet`, `seed=3` (don't seed), `allow_zip=false`), `mylist?bypass_cache=true`, `requestdl?token=…&torrent_id=…&file_id=…`, `controltorrent {operation:"delete"}`, `user/me`.
- **The API key** is stored with the other provider secrets, never logged, never returned by the API. `requestdl` URLs carry the token, so they're treated as secrets too (never logged, redacted in errors).
- Rate limiting: one client, ≤5 requests/s, `checkcached` batched by 50.

### Where debrid files live (serving)
Requirement: **a debrid-backed title must keep playing when Arrmada is down.** The measured WebDAV lag means links can't wait for WebDAV. A hybrid covers both:

- **Two read-only rclone mounts**, shared into Arrmada's and Plex's/Jellyfin's containers at the **same paths**:
  - `/mnt/debrid/torbox`: TorBox's own WebDAV (`webdav.torbox.app`). Doesn't depend on Arrmada. Lags ~15 min for new items.
  - `/mnt/debrid/arrmada`: a small WebDAV served by Arrmada (`internal/debrid/dav`) listing only the files Arrmada has linked, each fetched through `requestdl` on demand (cached ~1 h, refetched on 4xx). Instant, but depends on Arrmada.
- **Linking:** library entries are **symlinks** at the normal library path and name (`/media/tv/Show/Season 01/Show - S01E01 - ….mkv`). A new link points into `/mnt/debrid/arrmada/…`. A **repoint sweep** (every 5 min) moves each link to its `/mnt/debrid/torbox/<item name>/<file path>` twin as soon as that path exists (usually under 15 min). In steady state, nothing played depends on Arrmada.
- Mount flags from the spike: `--read-only --allow-other --dir-cache-time 30s --vfs-cache-mode full --vfs-read-chunk-size 16M --vfs-read-chunk-streams 4 --buffer-size 64M`, with a bounded cache size. Documented for Unraid (shared mounts propagate there; they don't on Docker Desktop).
- **WebDAV path:** a file's WebDAV path is its `mylist` `files[].name` (e.g. `Big Buck Bunny/Big Buck Bunny.mp4`, which matched the WebDAV listing exactly; tested 2026-11-30). For single-file torrents with no folder in `name`, try both `<name>` at the root and `<item name>/<name>`. The repoint sweep only trusts a path that exists with the expected size. Season packs get confirmed during Phase 2.

### Data model (migration `0357_debrid`)
- `debrid_items`: `id`, `provider`, `remote_id` (TorBox torrent id), `info_hash`, `name`, `added_at`, `last_seen_at`, `status` (`ok` | `missing` | `lost`), `pinned` (AirLock).
- `debrid_files`: `id`, `item_id`, `remote_file_id`, `path` (inside the item), `size`.
- `movie_versions` and `episodes`: `source TEXT NOT NULL DEFAULT 'local'` (`local` | `debrid`), `debrid_file_id INTEGER NOT NULL DEFAULT 0`, `cache_state TEXT NOT NULL DEFAULT ''` (`exact` | `equivalent` | `none` | `''` = unchecked), `cache_checked_at`.
- All defaults mean "local, unchecked", so with the switch off nothing reads or writes them.

### Cache indicator (only when on)
- Per film version and episode:
  - 🟢 **exact:** the hash it was imported from (`imports.download_hash` / `grabs.info_hash`) is cached; Delete (Locally) would serve the identical file.
  - 🟡 **equivalent:** no exact match, but an indexer release that meets the title's quality profile is cached.
  - ⚪ **none.**
- A **cache sweep** (daily, plus on demand per title) checks exact hashes in batches of 50. Equivalents are searched only for titles an admin is looking at, or on request, so indexers aren't hammered.
- UI: a small badge on title, season and episode rows in the Movies and TV tabs. A filter "cached on TorBox" in the library lists, with a total "could be served from TorBox: N TB" figure. The badge is information only; it never triggers anything.
- Files imported from Usenet have no info hash, and older or arr-imported files may have none recorded, so they can't be `exact`. The Phase 1 numbers show how much of the library really qualifies.

### Requests
- After the existing search ranks releases for a request or a missing sweep, with the switch **On**, the top candidates' hashes go through `checkcached`. A per-quality-profile **policy** decides:
  - *Prefer cached* (**default**, decided 2026-11-30): take the best **cached** release that meets the profile; if none, download locally as today.
  - **Release shape for shows:** TorBox gets **whole-season (or bigger) releases only**. Per-episode releases never go to TorBox; if no cached season-level release meets the profile (or the only ones exceed the plan's per-download limit, 200 GB on Standard), the episodes download locally the normal way (qBittorrent or Usenet). Films are single releases and unaffected.
  - *Best only*: use debrid only if the release Arrmada would pick anyway is cached.
  - *Never*: this profile always downloads locally (e.g. a "Keep local" profile; also a per-title `keep_local` flag).
- A cached pick: `Add` → wait for `mylist` to list the files (seconds) → map files to episodes with the series service's existing `ResolveEpisodes` (as `arrimport` and `automation/reviews.go` do) → symlink each at its library path → `source=debrid` → partial Plex/Jellyfin scan (`plexscan`, `mediaserver`). It goes through the normal import path, so naming, history, notifications and request status behave as for a local import.
- Not cached → today's flow (`download.Service.AddDownload` to qBittorrent/SABnzbd). The debrid path is a new branch before `AddDownload`, not a new download-client kind, so client priority and categories are unchanged.

### Delete (Locally) (admin only)
- With the switch **On**, a film, show or season whose files are **`exact`** gets an extra delete option next to the normal Delete: **Delete (Locally)**. It removes the local files but keeps the title in the library, now served from TorBox. It's never offered for `equivalent` or `none` files, never runs in bulk without the admin selecting the titles, and never runs on its own.
- The confirmation says plainly: *"These files will be deleted from disk. The title stays in your library and plays from TorBox from now on. If TorBox loses it, it will need downloading again."* It shows the size freed.
- Per file, in this order; **any failure stops and leaves the local file untouched**:
  1. Check cached again (answers can be an hour old).
  2. `Add` to the account; wait for `mylist` to list the file.
  3. Link it into `/mnt/debrid/arrmada`; **ffprobe the link** (`mediainfo`: duration within ±1% of the local file, has a video stream).
  4. Swap the library path from the local file to the symlink atomically (rename over); `source=debrid`.
  5. Delete the local file the way the normal Delete does today (recycle bin if the admin has it on, with its normal retention). No separate retention setting.
- Exact matches keep the same file name, so the media server sees no change and watch state stays.
- A season or show runs file by file, with per-file error isolation (`safego.Call`) and a summary of what moved and what stayed local and why.
- **Bring back locally** (per title): marks the files wanted with `search_paced = 1`. When the local import completes it replaces the symlink and `source=local`. The TorBox item is deleted once no file uses it.
- Later, maybe: an opt-in for `equivalent` releases (renamed to the new release). Not in the first version.

### Keeper
- **Every hour** (decided 2026-11-30), on start, and immediately when a playback or ffprobe of a debrid file fails: `List()` and compare with `debrid_items`. One cheap call per run.
- It doesn't try to keep items alive: TorBox exposes no "last accessed" time, and fetching a link plus reading from the file changed no field on the item (`updated_at` unchanged, `expires_at` empty on Standard; tested 2026-11-30). Detect-and-re-add is the whole strategy.
  - **Item gone from the account** (30-day purge, manual delete): re-`Add` by hash. If still cached it's back in a second, with the same files; links are refreshed. `status=ok`.
  - **Item gone and no longer cached** (`status=lost`): the attention panel says so. With the switch On, the files are marked wanted (`search_paced = 1`) so they download locally. Meanwhile they show as missing, not broken.
  - **Files changed** (rare): relink by name and size; anything that can't be matched → `lost` handling.
- `pinned` items are placed in permanent storage (AirLock) up to the plan's limit. Pinning is a per-title action for things you can't risk losing (re-adding is still the main defence).
- The repoint sweep and keeper run only when the switch is On or Paused.

### Everything else that reads files has to know about debrid
- **Importer:** size checks use `os.Stat` (follow links), not `d.Info()`/lstat (`internal/library/importer.go:1276`, used for films at 2205 and episodes at 1240), only for paths under the debrid mounts. **Never hardlink or copy from a debrid mount:** `linkOrCopyReport` (`importer.go:2561`) refuses, so a fallback copy can't pull a whole file over the network.
- **Library scan:** doesn't adopt files under `/mnt/debrid/*` as new titles; it follows library symlinks into them but treats a dangling one as "debrid file missing" (keeper's problem), not "file deleted".
- **Convert, subtitles extraction, intro detection, media analysis, preview thumbnails:** skip `source=debrid` (they'd read whole files over the network). Subtitles from providers still work.
- **Upgrades:** an upgrade for a debrid-backed file prefers a cached release (link swap, instant). An uncached upgrade only downloads locally if the profile's policy allows.
- **Disk space / dashboard:** debrid-backed TB is counted separately ("served from TorBox: N TB"), not as used local space.
- **Recycle bin / deletes:** deleting a debrid-backed file removes the link and, when no other file uses it, the TorBox item. It never goes to the recycle bin (there's nothing local).
- **Media servers:** the setup docs say to turn off Plex's "Generate video preview thumbnails", "Generate intro/credits markers" and "Perform extensive media analysis" (and Jellyfin's equivalents) for libraries with debrid files.

### Failure behaviour
| Situation | What users see | What Arrmada does |
|---|---|---|
| Arrmada down | Linked titles keep playing (steady-state links point at TorBox's own WebDAV). Titles linked in the last ~15 min don't play until it's back. | — |
| TorBox down | Debrid-backed titles fail to play; local titles fine | Health check goes red; keeper retries; no relinking or deleting while TorBox errors |
| Item purged from account | A brief gap until the keeper runs (≤1 h; on-demand run on a failed play) | Re-add by hash |
| Content no longer cached | Title shows missing | Attention alert; local re-download (paced) |
| Switch turned off | Nothing changes until the chosen option finishes | Bring-back-local or drop, as chosen |

## Tasks

Phase 0: switch and client
- [x] Setting `debrid.enabled` + states (Off/On/Paused) + connection check (`user/me`, plan shown, free plan refused).
- [x] `internal/debrid` interface, TorBox client (rate limit, batching, secret handling, redaction tests).
- [x] Migration `0357_debrid` (tables, columns with local/unchecked defaults).
- [x] Settings card; everything else hidden while off (UI tests both ways).

Phase 1: indicator (read-only, safe to ship alone)
- [x] Cache sweep (exact by `imports.download_hash`), per-title on-demand check. **Equivalents moved to Phase 3** (decided 2026-11-30).
- [x] Badges, "cached on TorBox" filter, "space offloadable" total.

Phase 2: serving
- [x] `internal/debrid/dav` (Arrmada's WebDAV over `requestdl`), symlink creation, repoint sweep.
- [x] Importer `Stat` for debrid paths; refuse link/copy from debrid mounts; scan rules.
- [x] Skips in Convert, subtitles extraction, analysis jobs; disk space split.
- [x] Unraid docs: rclone mounts, shared paths, media-server settings.

Phase 3: requests
- [x] Per-profile policy (Prefer cached / Best only / Never) and per-title `keep_local`.
- [x] Equivalent cache state (🟡): on demand per title, a cached release that meets the profile (moved here from Phase 1).
- [x] Cached branch before `AddDownload`; import through the normal path; request status.

Phase 4: Delete (Locally) and bring back
- [x] Delete (Locally) on exact titles (re-check, add, link, ffprobe, atomic swap, then the normal delete; stop on any failure with the local file untouched). Confirmation text; per-file summary.
- [x] Bring back locally (paced search, replace link on import, delete unused TorBox item).
- [x] Test that no code path other than an admin's Delete / Delete (Locally) removes a local file (switch off, pause, keeper, `lost` items, failures). The keeper and `lost` items come with Phase 5; they join that test then.

Phase 5: keeper
- [ ] Keeper job (re-add purged, `lost` handling, attention alerts, local fallback), AirLock pinning.
- [ ] Turning off: bring-back-local / drop flows with progress.

Verification
- [ ] End to end against a real TorBox account with Big Buck Bunny / Sintel (legal test media) plus a synthetic library: request → cached link → play in Plex and Jellyfin; Delete (Locally) → play; delete the item in TorBox → keeper restores; switch off both ways; Arrmada stopped → steady-state links still play.

## As built (Phases 0 and 1)
- **The switch** is the setting `debrid.enabled` holding `off` | `on` | `paused` (not a bool, since there are three states; anything else reads as off). On and Paused need a saved key that passes the connection check at that moment. Off is refused while any file has `source = 'debrid'` (none can yet; the bring-back-or-drop choice is Phase 5).
- **The key** is a hidden entry in `internal/apikeys` (`apikey:torbox`, no install-time env var), set only from the Debrid card. It's checked before it's saved, so a typo or a free plan never replaces a working key, and it can only be removed while Off.
- **Connection check:** `user/me` → `plan` (0 free, 1 Essential, 2 Pro, 3 Standard), `additional_concurrent_slots`, `premium_expires_at`; all three confirmed live 2026-11-30 (the owner's account reads plan 2, Pro). Slots and permanent storage are derived from the plan number (Essential 3 / 300 GB, Standard 5 / 500 GB, Pro 10 / 1 TB) plus the extra slots. `user/me` also returns **`cooldown_until`** (a timestamp); Arrmada doesn't read it yet. It may matter for the keeper's re-adds (Phase 5).
- **Nothing is scheduled while Off.** The sweep task (`debrid-cache-sweep`, hourly tick, sweeps when the last sweep is 23 h old) exists only while the switch is On or Paused: `Service.AttachScheduler` registers it at boot when the switch already is, and `SetState` registers it on the way to On or Paused and unregisters it on Off (`scheduler.Unregister`), so an install that turned debrid on and off again has no such task on the Tasks page. **Run now** on the task always sweeps (it skips the 23 h gate), and the card has **Check library now** (`POST /api/v1/debrid/sweep`). `/status` carries `debrid` only for staff and only while On or Paused, so with it Off the payload is unchanged.
- **Migration 0357** also puts the four columns on `movies` (a film's default track is the movie row, as with `lang_escaped`). `cache_checked_at` is unix seconds, 0 = never. Three triggers reset a row to `''` / 0 when its file changes (path, size, or whether there is one: an upgrade, a Convert, a rename, a delete) **only while `debrid.enabled` is `on` or `paused`**; with it Off they write nothing. So a badge never outlives the file it described, and `''` always means "not exact" to the per-title check and Phase 4.
- **Exact, as built.** A file's candidate torrents are the import recorded at its path, the imports and grabs recorded for that film track, and for an episode the series' imported grabs whose release covers its season. The cache check asks for the cached torrents' file lists (`list_files=true`; confirmed live: Big Buck Bunny lists its 3 files with sizes matching `mylist`). A file is `exact` **only** when a cached candidate lists a file of exactly the local file's size, always; a cached torrent with no file list proves nothing (an import row isn't retired when a file is replaced in place) and reads `none`. This keeps a Converted or hand-replaced file from reading as exact. Files with candidates but no match are `none`; **files with no recorded torrent, or no known size, stay `''` with `cache_checked_at = 0`** (they can never be exact; the sweep summary counts them as "no recorded torrent"). A failed check writes nothing. A title check waits for a running library sweep only as long as its request does (60 s), then answers 409 "a library check is running".
- **Equivalents (🟡) are not built; they move to Phase 3** (decided 2026-11-30), which needs the same thing: indexer results resolved to info hashes (many indexers give only a .torrent link). `equivalent` stays reserved in the schema.
- **Routes:** `GET/PUT /api/v1/debrid`, `PUT/DELETE /api/v1/debrid/key`, `POST /api/v1/debrid/test`, `POST /api/v1/debrid/sweep` (admin); `GET /api/v1/debrid/movies|series[/{id}]`, `POST /api/v1/debrid/movies|series/{id}/check` (staff; 404 while Off).

## As built (Phase 2: serving)
- **`internal/debrid/debridpath`** is how everything else recognises a debrid file, with no dependencies. The two mount roots (settings `debrid.mount_arrmada` / `debrid.mount_torbox`, defaults `/mnt/debrid/arrmada` and `/mnt/debrid/torbox`) are set there only while the switch is On or Paused, and cleared on Off. A *debrid file* is a path inside a mount, or a library symlink whose target is inside one (`lstat` + `readlink`, no database read). With the roots unset every check is false and `debridpath.Stat` is `os.Stat`, so Off behaves exactly as `main`.
- **Arrmada's WebDAV** (`internal/debrid/dav`) is served on Arrmada's own port at `/dav/debrid/` (PROPFIND, GET/HEAD, OPTIONS; anything else 405). It lists only `debrid_files`, at `<torrent id>/<files[].name>` (the id keeps two items of the same name apart), and answers 404 while Off.
  - **Auth:** HTTP Basic, user `arrmada`, a random 48-hex password made when the switch first goes On or Paused (a hidden provider credential, `apikey:torbox_mount`), shown to admins by the Debrid card's **Show mount login** (`GET /api/v1/debrid/mount`). Basic rather than a secret path, so the secret never lands in request logs. The route is LAN only (not `ext`), and the guard's `dav()` flag lets PROPFIND's XML body past the JSON-only CSRF rule.
  - **Proxy, not redirect** (measured 2026-11-30 with rclone 1.68.2 against a fake CDN whose links expire): both work for listing, first bytes and seeks (rclone keeps `Range` across a 302). After a link expires, a redirect fails the read with TorBox's 403 (`Failed to open: expired: 403 Forbidden`); the proxy fetches a new link and the read succeeds. A redirect would also hand rclone the link, which carries the API key, and rclone logs request URLs at `-vv`. So reads are proxied with the reader's `Range` (not `If-Range`: the validators are the WebDAV's, not TorBox's). Links are cached per file for an hour, one `requestdl` at a time per file (rclone's 4 chunk streams share it); a 401/403/404/410/498/5xx or a network error fetches a new link once. HEAD and PROPFIND answer from the database and never call TorBox. Errors are cut to the cause (a `url.Error`'s URL is dropped, `token=` scrubbed). The cost: reads pass through Arrmada until the repoint moves the link (usually under 15 minutes).
- **Linking** (`Service.LinkFile`, for Phases 3 and 4): a row (`movie` / `version` / `episode` + id), a library path, the mylist item and file. Refused while Off. A regular file, a folder, or a link to anything outside the mounts at the library path is refused and left as it was (`ErrLocalFile`, `ErrForeignLink`); an existing debrid link is swapped atomically (a relink). It upserts `debrid_items` (by provider + remote id) and `debrid_files` (by item + remote file id), sets `source = 'debrid'` and `debrid_file_id`, in one transaction (`store.WithTx`) right after making the link; if the record can't be written the link is taken back or pointed back where it was. The link points straight at TorBox's twin when that already exists with the right size, else at `/mnt/debrid/arrmada/<torrent id>/<files[].name>`. It doesn't set `has_file` or the file path: the caller's normal import (Phase 3) or swap (Phase 4) records those, and the repoint reads the recorded path. Paused doesn't block it (a relink by the keeper is fine); callers decide whether something new may go to TorBox.
- **Repoint** (`debrid-repoint`, every 5 minutes, registered only while On or Paused through `Service.AttachServing`, a separate attach so the Phase 1 sweep task and its tests are unchanged): for each row with `source = 'debrid'` whose recorded path is a symlink into Arrmada's mount, it looks for the twin at `<torbox>/<files[].name>`, and for a name with no folder also `<torbox>/<item name>/<name>`. Only a regular file of exactly the recorded size counts. The swap is a new link renamed over the old one (`debridpath.SwapLink`; tested under concurrent readers, the path never disappears). Regular files are never touched. Season packs use the same `files[].name` rule; not yet confirmed live with a real pack (see Still open).
- **Library and importer:** the walks (`FindVideos`, `FindVideo`, the import's own pick) follow a debrid link with `os.Stat`, so it reads as its real size, not a few-byte "sample"; one whose target can't be reached is skipped silently (neither found nor an "unreadable folder" error). `linkOrCopy` refuses a debrid source (`debridpath.ErrSource`: no hardlink of a link, no copy over the network). Replacing a debrid link with a local import never reads it to compare and never bins it. Scans skip a library root inside a mount, and never adopt or attach a debrid link a title doesn't already record (movies and series `ScanLibrary` and `ImportFolderAs`).
- **A dangling debrid link is not a deletion:** `debridpath.Stat` answers `ErrMissing`, not `fs.ErrNotExist`, for it. The movies service's stat (rescan, the missing-file sweep, delete, the media cache), the series rescan's `fileGone`, the misplaced-files check and the "recorded file is gone, take anything" upgrade gates (`episodeGate`, `WantsFile`) all use it. So: no `has_file = 0`, no missing flag, no re-search, no repair. Folder moves (`libfolders`) already refuse to copy a symlink across disks, and a rename moves links intact; the borrowed-files check reads names, never the disk.
- **Skips:** Convert never indexes a debrid file (so it's never a candidate), and `process` refuses one ("served from TorBox — Convert leaves it alone"). Subtitles: no extraction, no whisper, no sync check against the audio (`newJobAudio` won't read it; a sync check then behaves as for unreadable audio: a good match is kept unchecked, a weak one refused). Redo and forced-repair jobs are skipped; providers are still asked. The one header ffprobe a film's media cache makes is kept. Arrmada has no intro detection or preview thumbnails of its own; those are the media server's, and the docs turn them off.
- **Deletes:** `library.RemoveToBin` and `RecycleFile` (every normal delete path goes through them) remove a debrid link only, never into the bin, bin on or off (`debridpath.RemoveLink` renames it aside and looks again first, so a real file that took its place is put back, never deleted). A hook then makes the rows at that path `source = 'local'`, forgets a `debrid_files` row nothing uses, and removes the TorBox item (`controltorrent delete`) once none of its files is used. Nothing under a mount is touched.
- **Review fixes (2026-11-30):**
  - **Locks and checked swaps.** Every change to a debrid link holds a per-path lock (`debridpath.Lock`): linking, the repoint's swap, a delete's removal, and an import replacing a link from setting it aside to placing the file. The swap is `renameat2(RENAME_EXCHANGE)` of a new link with whatever is at the path, then a look at what came out: anything but the expected old link is exchanged straight back (a portable non-atomic fallback builds off Linux). A swap or relink requires the path to still be a symlink to the expected old target; a missing path (a delete since) does nothing, so a deleted link is never brought back.
  - **An import over a link** sets the link aside (`Detach`), places the file, and only then removes the link and tells the debrid service (`Done`); if placing fails the link is put back (`Restore`, never over anything) and TorBox hears nothing. If a real file took the link's place in between, it goes the normal way (compared, binned) and is never overwritten unseen. Putting things back uses `RENAME_NOREPLACE`.
  - **TorBox removals run in the background** (one at a time; the item row is removed only after TorBox confirms, so a failure is retried by the next repoint sweep). The repoint sweep also forgets `debrid_files` no row uses and removes items with no files left, and sweeps an hour-old crash leftover of our temp links (only links into a mount).
  - **Off is refused while any trace is left:** a row with `source = 'debrid'`, a `debrid_files` row, or a `debrid_items` row.
  - **Whole-title deletes** always remove the title's TorBox links, also when the files are kept (they're TorBox's, and would point at an item nothing keeps); the series delete plan includes dangling links (as nothing to free). Debrid links count no freed bytes.
  - **Rescans and the duplicate and misplaced-file checks** never adopt a TorBox link no episode records, never change an episode whose recorded file is a TorBox link, never offer a local copy for the bin because TorBox has one, and never read samples from a TorBox file (`sameContent` in the importer and the folder repair). Only an admin's Delete / Delete (Locally) removes a local file in favour of TorBox.
  - **Mount folders** can't be, contain or sit inside a library folder (every folder, extras included), a downloads folder or the data folder (`Service.Protected`, wired in `main`).
  - **The WebDAV** caches its listing for 5 s or until a link is made or forgotten (`DAVGen`), keeps TorBox's `multipart/byteranges` type, and caps reads to TorBox at 32 connections per host.
- **Second review fixes (2026-11-30):**
  - **Filesystems without renameat2's flags** (NFS, CIFS, older ZFS, FUSE such as Unraid's `/mnt/user`): on EINVAL/ENOSYS/EOPNOTSUPP the swap falls back to renames through a third name and the no-replace rename to a hard link then unlink (or a check then a rename where links aren't allowed), every step checked and under the path's lock. The first fallback is logged once. Every caller is tested through it.
  - **Temp names carry their creation time** (`.arrmada-link-<unix ns>-<name>`, `.arrmada-unlink-…`, `.arrmada-xchg-…`): a rename keeps a link's own mtime, so that can't age them. The sweep takes the lock of the library path the name belongs to, so a link an import has set aside is never swept. Detach never takes a link aside over anything (no-replace).
  - **Item removal:** under `cleanupMu` an item with no files left is marked `deleting` (LinkFile then refuses it with `ErrItemRemoved`: add it again first); the TorBox call runs without the lock; then the row becomes a `deleted` tombstone for a day (so a LinkFile holding that id from just before can't record it) and is pruned. TorBox's "not found" for an unknown id counts as success (404, a `*NOT_FOUND*` code, or a "not found"/"does not exist" message; the exact shape isn't confirmed live), and so does an item no longer in `mylist`. After `MaxDeleteAttempts` (5) failures Arrmada stops tracking it. Failures show on the Debrid card (`cleanup_failures`). The Off guard ignores tombstones.
  - **Mount folders are checked** against the library, downloads and data folders on every switch change and whenever library folders change; an overlap is logged and shown on the card (`mount_problem`), never acted on.
  - A link set aside by an import is reported to the debrid service even if removing it fails (it's swept later), so the row never stays `debrid` over a local file. Season deletes don't stat TorBox link targets. LinkFile looks at TorBox's mount before taking the path's lock.
- **Third review fixes (2026-11-30):**
  - **`Provider.List` is the whole account:** mylist is paged with `offset` and `limit` (TorBox's default limit 1000, from its OpenAPI spec), page after page until a short one; any failed page fails the whole listing, never a partial one. A removal treats an item as gone from the account only on a complete listing; a failed listing means "unknown".
  - **"Already gone" is only TorBox's own codes:** `ITEM_NOT_FOUND` or `NOT_OWNER` ("the item does not exist, or does not belong to the user") in its JSON error envelope (api-docs.torbox.app/docs/errors). A bare 404 or any other code, whatever its text, is a failure. controltorrent's answer for an unknown id is undocumented; the owner should confirm it live once.
  - **A hanging TorBox still reaches the give-up:** the delete and the list each have their own deadline (60 s; `Service.CallTimeout`), and the outcome is written on a fresh short context, so every attempt is recorded. A sweep doesn't queue a second removal of an item already being removed.
  - **Dismiss** on the card takes a failure off it (`DELETE /api/v1/debrid/cleanup/{torrent}`, admin); one Arrmada still tracks shows again if its next try fails.
  - **Phase 3 must handle `ErrItemRemoved`** from `LinkFile`: the torrent is being removed from the account, so the caller adds it again (a new torrent id) and links that.
- **Dashboard:** `debrid: {files, bytes}` (only while On or Paused) and a line under Storage, "Served from TorBox: N TB". The storage bars are filesystem readings, which a symlink doesn't fill.
- **Routes added:** `GET/PUT /api/v1/debrid/mount` and `DELETE /api/v1/debrid/cleanup/{torrent}` (admin; 404 while Off) and `PROPFIND|GET|OPTIONS /dav/debrid/` (public to the router, LAN only, its own Basic auth).
- **Docs:** [docs/debrid.md](../debrid.md): the rclone plugin, both remotes, a User Scripts mount with the measured flags and a bounded cache, `/mnt/debrid` into every container at the same path. Containers that only read the mounts use **Read Only - Slave** (rslave); only an rclone *container* needs Shared (rshared). Plex and Jellyfin settings to turn off.
- **Tests:** unit and integration tests with fake providers and temp dirs (linking never overwrites, the atomic swap, a dangling link isn't a deletion in movies and series, never copied, a delete removes the link and the unused item, Convert and Subtitles skip, Off as before); the WebDAV end to end against a fake CDN serving byte ranges with expiring links; opt-in tests against a real rclone and an rclone mount + ffprobe (`ARRMADA_RCLONE_TEST=1`, image `internal/debrid/dav/testdata/rclone.Dockerfile`); a live one against the account (`ARRMADA_TORBOX_LIVE=1`, `TestLiveServeBigBuckBunny`), which adds and deletes nothing.

## As built (Phase 3: requests)
- **Only with the switch On.** `debrid.Service.RequestsOn` is On (not Paused, not Off) with a key saved. Every request path asks it first, so Paused and Off grab exactly as `main` and make no TorBox call (tested both ways).
- **Policy and keep_local** live in two tables added to the unshipped migration **0357** (extended; no 0358): `debrid_policies (profile, policy)`, keyed by the profile reference (`custom:12` or a preset's key), where no row means `prefer`; and `debrid_keep_local (media, title_id)`. They are separate tables rather than columns on `quality_profiles`, `movies` or `series`, so with the switch Off no query of an existing table reads anything new. Anyone who ran an earlier `feat/debrid` build with 0357 applied needs a fresh database: 0357 is recorded as applied and won't run again. Routes: `GET/PUT /api/v1/debrid/policies` (admin) and `PUT /api/v1/debrid/movies|series/{id}/keep-local` (staff); all 404 while Off. The title panel's answer carries `keep_local` and, per file, `served`.
- **Where it hooks in** (`internal/automation/debrid.go`): right before a grab would go to the download client, after the existing ranking and the pending and in-flight guards, and before the free-space check.
  - Films: `grabMissingTitlesExcept` (search, RSS, requests, stall fail-over) and the grab in `upgradeMovie`.
  - Shows: `seriesGrabber.try` (search, RSS, requests, the absolute-number follow-up, stall fail-over) and the season-pack upgrades in `upgradeSeries` (before its free-space check too: a link swap needs no disk).
  - Never: a grab on the user's say-so (`manual`), an interactive pick, a re-grab, an uploaded torrent.
  - The branch isn't inside `download.Service.AddDownload`: the policy, the profile's ranking and the episode mapping belong to the coordinator, and AddDownload never sees them.
- **Candidates.**
  - Prefer cached: the winner, then the decision's other eligible releases, best first (at most 10), leaving out any release this pass already took for another track of the film, by download link and, where it's known, by info hash (the same torrent listed under two links).
  - Best only: the winner alone.
  - Shows: only a season-level release the plan chose (`Seasons` or `Complete`, no episode numbers), plus, under Prefer, eligible releases covering exactly the same seasons. The plan's per-episode picks never go to TorBox.
  - **Hashes**: the magnet's btih, else the indexer's `infohash` field, else the `.torrent` fetched through the indexer (at most 3 fetches a pick, 10 s each, 10 MB at most) and hashed with the existing bencode reader (`download.InfoHashFromFile`). Usenet releases have none and are skipped.
- **The pick** (`debrid.Service.PickCached`, 20 s in all): `user/me` first. An unpaid account, or `cooldown_until` in the future, is "not available now": today's flow. Then one `checkcached`. A release over the plan's per-download limit is skipped, by the indexer's size or the cache's, whichever is bigger. The limit is read from the plan (`Account.MaxDownloadBytes`: 200 GB on Essential and Standard, 1 TB on Pro). Up to two cached picks are tried, in rank order.
- **Adding** (`Acquire`, 45 s in all):
  - `mylist` first: an item already in the account with that hash is used as it is. **Arrmada never removes an item it didn't add** (review decision, 2026-12-01): `debrid_items.owned` (in 0357) is 1 for an item Arrmada's `createtorrent` added and 0 for one it found in the account.
    - Every removal goes through the cleanup queue's `deleteItem`. For an unowned item, or a torrent id ever recorded as unowned, it never calls `controltorrent delete`: the row becomes `forgotten` and stays for good, whatever path queued it (a title delete, the unlink hook, an undo, the repoint sweep's pruning). A forgotten row isn't pruned, isn't counted by the Off guard, and is linked again (still unowned) when a request reuses the item.
    - `Acquire` treats an item as Arrmada's only when its own add created it: an add answered with an id the account already listed, or one ever recorded as unowned, is reused. An item Arrmada is removing ("being removed") is only ever an owned one.
    - If an unowned item is purged and Arrmada adds the hash again, the new item (a new id) is Arrmada's.
  - Otherwise `createtorrent` with a bare `magnet:?xt=urn:btih:<hash>`, then `mylist?id=` once a second until it lists its files in a ready state (`cached`, `completed`, …), 30 s at most.
  - Not ready in time, or a failed state: the item is removed through the cleanup queue (`Discard`: a `deleting` row, the normal retries, the Debrid card's failure list) and the request downloads as before. Only an item Arrmada added is ever discarded.
- **Importing: the normal bookkeeping, not a parallel one.** There is no in-flight "debrid download" record: the pick completes in the same call, so nothing would ever watch one. The pick goes through what a finished download's import writes instead.
  - Films: the video (the largest that isn't a sample) is named by `movies.Service.ImportTarget` (the import's own `ImportNaming` and `MovieTrackTarget`), linked (`LinkFile`) and recorded by `MarkImportedToAllowing` with the import's replace judge. That writes the outbox row that tells requests, alerts, Convert and Subtitles (which skip it) and the Plex/Jellyfin partial scan, and announces `movie.downloaded`.
  - Shows: each file is mapped as the import maps it (alias numbering, `ResolveEpisodes`, title correction, only episodes the metadata has, the per-episode quality gate). A release whose files' titles disagree, or that splits episodes into parts, is refused as a whole. Each file is named by the importer's new `EpisodeImportTarget` (the import's naming without a source file on disk), linked, and recorded by `SupersedeEpisodeFileEscaping`; then the `series.imported` outbox row and bus event go out as a pack import sends them.
  - Both: a grab row (`recordGrab*`, so the title's in-flight guards, decided-by and history work) closed at once as `seeded` with no seed goal, so nothing stall-checks, reconciles or cleans it up; an `imports` row (`source_path` "TorBox: <id>/<file>", so the exact check and Files imported see it); and the history line "From TorBox: <release> · <indexer>".
  - Extras: samples, nfo and subtitle files aren't linked (a link is recorded per film track or episode only; subtitles come from providers).
- **Never over a local file.**
  - A track or episode whose recorded file is local is never sent to TorBox. A film's upgrade checks `RowServed` (source `debrid` and the path a debrid link). A season is refused as a whole when the gate wants any episode that has a local file: that upgrade downloads locally.
  - It's checked again right before each record.
  - `LinkFile` refuses anything but nothing or a debrid link at the path, and an untracked local file at the target is found before anything is added.
- **Failures undo.** A link whose record fails is taken back (`Unlink`, under the path's lock and the cleanup lock: only while it's still the link that was made; a new link is removed; a relink over an earlier TorBox link at the same path is pointed back at it, and the row given its old file again, only while that file is still recorded and its item isn't being removed, otherwise the row is local and the link removed; the new file is forgotten and its item removed once unused, and only if Arrmada added it). In a season, when another episode was placed with the same link it stays on the new file, so a failed episode recorded at that path keeps the new record (matching the link) and any other failed episode gets its old record back. An item added but never linked is discarded. `ErrItemRemoved` from `LinkFile` adds the hash again (a new torrent id) and links once more. Right before a film's record, the pick is refused if its track is gone (the movie service would otherwise route the file to another track by resolution) or now has a local file.
- **A panic** anywhere on the TorBox path is recovered. The pick tracks how far it got (`pickState`): links made but not recorded are taken back and an item it added is removed, and the grab goes on the usual way; once a record has landed the title counts as served from TorBox, so it isn't grabbed a second time. LinkFile's cleanup lock (and the other short locks in `internal/debrid`) are released by defer, so a panic can't leave them held.
- **Outage pause.** A TorBox call on the request path that fails because TorBox is unwell (no answer, a network error, a timeout of the call's own deadline, a 5xx or 429; the client's errors say so with `Transient()`) pauses the request path for 5 minutes: until then every grab downloads as before without asking TorBox, so a sweep doesn't wait on a dead TorBox for each title. A refusal about the item or the account (any other 4xx, a TorBox error code, a key it doesn't take) and the caller's own cancellation don't pause it. The pause is a `time.Time`, so it follows the monotonic clock. The indicator and serving aren't paused.
- **Policies read safely.** No saved row is Prefer cached; an unreadable or unknown stored policy is Never (as keep_local reads as kept local when unreadable).
- **A pack placed in part** (some wanted episodes couldn't be linked or recorded) still counts as taken for that pass, so the plan doesn't grab another release for its episodes then; the ones left missing are searched again by the next sweep. Letting them fall through in the same pass would need the planner to take a partial cover, which it doesn't.
- **Hashing hostile .torrent files**: the bencode reader (`download.InfoHashFromFile`, shared with the normal grab) no longer overflows on a huge string length, and caps nesting at 64 levels; either is an error, never a panic.
- **Not done:** the winner's `.torrent`, when fetched for its hash, is fetched again by the normal grab if TorBox doesn't take it (the grab path has no cache to hand the bytes to; one extra fetch per grab).
- **Upgrades.** A film served from TorBox takes a cached upgrade from TorBox (the upgrade's own pick only). A rename removes the old link through the normal recycle path, which for a link only unlinks. A season-pack upgrade works the same way when none of its wanted episodes is local. Uncached upgrades download locally as before: every policy allows a local download.
- **Fix to Phase 2's unlink hook.** Removing a link now forgets the TorBox file that *link* pointed at, read from its target (`<Arrmada mount>/<torrent id>/<path>`, or a unique match under TorBox's mount), and resets only rows served by that file. Before, an upgrade that linked a new file for a film and then recycled the old link at the old path reset the row's new record and queued the new item's removal.
- **Equivalents (🟡).** A title's **Check TorBox** (never the daily sweep) runs the exact check, then `Coordinator.DebridEquivalents` (wired with `SetEquivalentFinder`):
  - one indexer search for the title;
  - the profile's eligible releases (films: per track; shows: season-level releases only, as requests would take them), hashed as above;
  - one cache check (`CachedAmong`, On or Paused).
  Files that aren't exact and that a cached release covers become `equivalent`. The daily sweep leaves an equivalent younger than 7 days as it is; the title's next check looks again.
- **UI** (all hidden while Off):
  - a **TorBox** policy select on each video profile's card and in the profile editor (saved at once; admins);
  - **Keep local**, "From TorBox: N files" and "N files have a similar release cached" on the title panel;
  - a **From TorBox** chip on staff request rows (`from_torbox`, filled only while On or Paused) and on Activity → History lines that start "From TorBox".
- **Secrets:** nothing on this path asks for a link (`requestdl`); errors are the client's redacted ones; the tests check that the key and `token=` never reach the log.
- **Tests:** a fake account against the real movie, series, quality and import code.
  - Films: Prefer, Best and Never; keep_local; Paused and Off (no TorBox call, the same grab as before); each failure (cache check, add, files never listed, over the limit, cooling down, no video) ends in the usual download with no link, row or live item left and the added item removed; a local file at the target is left byte for byte; `.torrent` hashing; the `ErrItemRemoved` re-add; upgrades (a TorBox-served film swaps; a local one never goes to TorBox).
  - Shows: a season pack (each episode linked and recorded; subtitles not linked); an episode release is never offered; a local file's upgrade sends the whole pack local; a better local episode is kept while the rest are linked; over the limit.
  - `internal/debrid`: the policies, `Acquire`/`Discard`, `Unlink`, the unlink hook fix, equivalents.
  - Opt-in live test `TestLiveRequestFromTorBox` (`ARRMADA_TORBOX_LIVE=1`): Sintel through the branch on a temp database and library, read through Arrmada's WebDAV, the link deleted and the cleanup checked to have removed the item (it can't delete Big Buck Bunny). With `ARRMADA_TORBOX_WEBDAV_WAIT` it also logs how TorBox's WebDAV lists a multi-file item next to `files[].name`.
- **Review fixes, round 3 (2026-12-01):**
  - **Unlink never deletes a link it replaced** unless that link's TorBox file is recorded and gone or going away. A link Arrmada had no record of (a library from another tool, a row made local while its link stayed) is pointed back. A record it can't read (anything but "no such row") leaves the link and the row as they are. Its cleanup lock is no longer held across the library's filesystem calls; the earlier file is looked at again before the record is written.
  - **Adds are recorded before they're made** (tightened by the Phase 4 review, below). Acquire writes an `adding` item row before `createtorrent` and gives it the torrent id TorBox answers with; Acquires of one hash run one at a time. **Arrmada removes an item only by an id TorBox gave its own add.** A listed item is Arrmada's only when an `adding` row carries that very id (the row's clock restarts when it's reused). A row with no id (the add failed, its answer was lost, Arrmada stopped) is never matched by hash to claim or remove anything: it's dropped at once on a failed add, before a new add of the hash, or by the repoint sweep after 15 minutes. **Known leak:** an add that landed with its answer lost stays in the account as the owner's. An add answered with an id the account already listed is reused, never discarded. The sweep removes a stale `adding` row with an id from the account (as Arrmada's) only when no other row records that id.
  - The "was it ever someone else's" lookup runs on its own short context; a database error fails the add and removes the new item as Arrmada's, never as someone else's.
  - The pick learns a re-added item at once, so a panic after the re-add removes it. A season's panic recovery now works: the season step was cleared by a defer that ran before the recovery read it, leaving links behind (found by the new test).
- **The live test** leaves Sintel in the account when it was there before the run (Arrmada didn't add it), and checks it's still there.
- **Not confirmed live yet** (the owner's run): `createtorrent` → `mylist?id=` timing and states for a fresh cached add, and the multi-file `files[].name` ↔ WebDAV path mapping (open since Phase 2).

## As built (Phase 4: Delete (Locally) and bring back)
- **Who and when.** Admin only. Delete (Locally) needs the switch **On**: Paused and Off refuse it (409). Bring back locally works On or Paused. Both are hidden while Off; Delete (Locally) is hidden while Paused.
- **Where.** "Delete (Locally)" sits next to each film track's Delete file, in each episode's menu next to Delete file, and next to a season's Delete files. It shows only for a file that reads `exact` and is still local. "Bring back locally" shows on files served from TorBox; a file on its way back says "Coming back locally".
- **Routes** (admin, 404 while Off):
  - `POST /api/v1/debrid/movies/{id}/delete-local` (`{"version_ids": [0, 12]}`; none = every exact track) and `POST /api/v1/debrid/series/{id}/delete-local` (`{"season": 1, "episode": 2}`, `{"season": 1}`, or `{}` for every season). They run as a job (`debrid.delete_local`, one per title) whose result is the per-file summary.
  - `POST /api/v1/debrid/movies/{id}/bring-back` and `…/series/{id}/bring-back` take the same shapes, mark the files and start the title's normal search.
- **Per file, in order** (`debrid.Service.Offload`, `automation.offloadFile`). Any failure before the delete leaves the local file at its path, byte for byte:
  1. **Re-check** (`ExactSource`): the file's recorded torrents (gathered as the indicator gathers them) are asked again. One must be cached and list a file of exactly the local file's size, and the file on disk must still be the recorded size.
  2. **Add or reuse** with `Acquire` (Phase 3's ownership rules: an item already in the account stays the owner's). `ErrItemRemoved` adds the hash again once.
  3. **Match** the file by size (by name among several of one size).
  4. **Record the TorBox file** (item and file rows only, held as *pending* so no sweep forgets it) so Arrmada's WebDAV lists it. Then **make the link at a temp name** beside the file (`.arrmada-offload-<ns>-<name>`).
  5. **Wait** for the link to resolve to a file of that size (up to 90 s, every 2 s; rclone caches listings for `--dir-cache-time` 30 s). Then **ffprobe** the local file and the link: the same streams in order, a video stream, and durations within 1% (and 1 s). A film's recorded duration must match too, when there is one.
  6. **Journal, then swap.** A journal entry (setting `debrid.offload_journal`) is written, then `renameat2(RENAME_EXCHANGE)` swaps link and file (`debridpath.SwapInLink`; the checked fallbacks on filesystems without it). What came out must be the very file probed (same inode), or it's exchanged straight back.
  7. **Record the rows** (`source = 'debrid'`, `debrid_file_id`), each only while it's still local at that path.
  8. **The normal delete**: `library.RemoveToBinAs` with the library's bin. The file goes to the bin named and recorded as its library path, so a restore puts it back there (and is refused while the link is there). A bin that's off deletes it, as the normal Delete does. Subtitles beside it stay: they pair with the link.
  9. The journal entry is cleared; the history says "Deleted locally (now from TorBox): <file>".
- **After the swap**, a failure (the rows can't be recorded, the bin refuses, a panic) swaps the local file straight back, sets the rows local and forgets the TorBox file; its item is removed only if Arrmada added it.
- **A crash** between the swap and the delete leaves the journal entry. At start and on every repoint sweep, `RecoverOffloads` puts the local file back (from its temp name, or from a fallback exchange's third name) and the rows back to local, and removes a link made but never swapped in. It never replaces a real file at the path.
- **Deviation from the brief's order:** the rows are recorded **before** the delete, not after. A failed record then costs nothing (the file is swapped back). Recording after the delete could leave a deleted file whose row still says local.
- **No media server scan:** the path and name don't change, so Plex and Jellyfin see the same file.
- **Seasons and shows** run file by file, each in its own panic guard. A file that fails stays local with a reason; the rest go on. Episodes sharing one file (a double episode) go together. A title runs one Delete (Locally) at a time (a second is told one is running; the job runner also keeps one job per title).
- **`vfs/refresh` isn't called.** Arrmada doesn't know rclone's remote-control address, so it waits and retries (step 5). Without the mount running, the file stays local with "TorBox's copy didn't show up in the mount in time".
- **Bring back locally** (migration **0358**, `debrid_bring_back (kind, row_id, media, title_id)`, read only while On or Paused):
  - It marks the rows served from TorBox, adds a history line, and starts the title's normal search (a film: the movie search queue; a show: its series search). That's one search per title, so there's nothing bulk to pace; the sweeps keep looking for marked rows (with their usual backoff) until found.
  - A marked track counts as wanted (`missingVersions`), and the movie sweep visits marked films. A show's search reads its marked episodes as missing (`withBringBack`, on a copy; nothing is written), and the series sweep visits shows with marks.
  - The TorBox branch is skipped for a marked track and for a show with marks, so the grab downloads locally even when the release is cached.
  - The import replaces the link the normal way. **Verified, not assumed**, with the real importer: a film imported under another name recycles the old link (only the link goes) and its row is local at once; a season pack placed over its links detaches each link, places the file, then removes the link. The episode import gate takes a marked, served episode's local copy whatever its quality next to TorBox's.
  - The repoint sweep drops marks whose row isn't served from TorBox any more. It also (`settleLocal`, under each path's lock) sets rows recorded as served whose file is a regular file now back to local, forgetting the TorBox file (its item removed once unused, and only if Arrmada added it).
- **Tests** (synthetic files only; ffprobe only on synthetic media):
  - `internal/debrid/offload_test.go`: success, and each failure leaving the file byte-identical with nothing in the bin and nothing left beside it: size mismatch, probe mismatch, not media on TorBox, link never shows, swap fails because the file changed, record fails, panic after the swap, panic after the record, bin refuses, a delete that leaves the file. All of these also through the fallback renames. Also: Paused/Off; crash recovery after the swap, mid fallback exchange and before the swap; the re-check; two Delete (Locally)s of one file at once (one swap, one copy in the bin); Delete (Locally) racing an import that bins and replaces the file (40 rounds: the original bytes are always in the bin or at the path); real ffprobe on ffmpeg-made media (the same file matches; a shorter encode padded to the same size doesn't).
  - `internal/automation/debrid_offload_test.go`: a film end to end; a season where one episode's TorBox copy differs (it stays, the others go, each reported); refusals (Paused, no longer cached); three concurrent runs on one title; Delete (Locally) racing the missing-file sweep, an upgrade and a cache check; bring back for a film and for a season through the real importer. And **`TestNoDebridPathRemovesLocalFiles`**: every debrid job, sweep, switch change and failure path, run against a library of synthetic files, must leave every byte at its path and nothing in the bin; then an admin's Delete (Locally) removes exactly the one file, into the bin.
  - `internal/debrid/debridpath` (the swap primitives), `internal/library` (`RemoveToBinAs`), `internal/httpapi` (404 while Off, admin only, 409 while Paused) and Playwright `debrid-offload.spec.ts`.
  - Opt-in live test `TestLiveDeleteLocally` (`ARRMADA_TORBOX_LIVE=1`): Sintel is added and downloaded into a temp library as a local import; Delete (Locally) runs through the coordinator with real ffprobe, with a stand-in for the rclone mount filled from Arrmada's WebDAV; ranges through the WebDAV are compared with the binned file; then the link is deleted and the item removed (left alone if Sintel was in the account before; Big Buck Bunny is never touched).
- **Review fixes (2026-12-01):**
  - **A swap that fails part way** (a fallback rename failing after the link was made, or the final rename) never clears the journal while the file sits at a temp name: only when the very file is back at its path is everything undone. Otherwise the journal entry and the record stay and the recovery puts it back, at once when it can, else on the next sweep. Tested with injected faults at each fallback step.
  - **Same file means same file:** the checks before and after the exchange compare inode, size and modification time, and recording the rows also needs the recorded size. A file rewritten in place (same inode) stops the swap. The swap also needs the very file the re-check (step 1) looked at, so a file of the same size an import put there since is never the one swapped out. `debrid_files.path` is listed as a non-library path for folder moves.
  - **Files shared by rows** (a double episode, two tracks at one path): Delete (Locally) takes every row recorded at that path, each local and exact, or none. A season run includes a requested episode's sibling; when the sibling can't go, the file stays local with that reason.
  - **One hold per swap** on its TorBox file (`sync.Once`), so two swaps of one TorBox file never release each other's hold.
  - **Recovery:** a swap back stopped after linking the file back (both names one file) drops the extra name. When another file took the path (an import) the set-aside original goes the normal way, to the bin (`Service.RemoveLocal`), as the admin asked. A journal entry is trusted only when its temp name sits beside its path and starts with `.arrmada-offload-` or `.arrmada-xchg-`.
  - **Scans, listings and imports** never take Arrmada's temp names (`.arrmada-offload-*`, `.arrmada-xchg-*`, `.arrmada-link-*`, `.arrmada-unlink-*`) for a video (`library.isVideo`). Those names never exist without TorBox, so Off is unchanged.
  - **Freed space:** a file with other names (a torrent client's copy, still seeding) says "No space freed yet".
  - **Bring back:** a marked track's grab is recorded as replacing its link (`replaces_path`), so the stall check doesn't read the link as the download landing. The film import gate takes a marked, TorBox-served track's local copy whatever its quality (2160p on TorBox, 1080p local). Bring back refuses a file that isn't searched for (unmonitored, or the show's searching off), with a message. Only the seasons with marked episodes skip TorBox. The import gate's check reads nothing while Off.
  - **Unlink** with the same target and an earlier item going away removes the link and makes the row local.
  - **Normal deletes and an import's recycle of a local file** (`library.RecycleFile`, `RemoveToBin` with the bin off) now run under the path's lock while TorBox is On or Paused, and only while the path still isn't a link. Before, an import recycling the old file could, in the instant of a Delete (Locally) swap, move the new link into the bin instead (a rare interleaving the 40-round race test found once in a full run). Off, no lock is taken. The importer no longer holds the path's lock when a real file took a link's place and goes the normal way. The swap back also checks that what came out beside the path is the very link before removing it.
- **Changes to earlier phases it needed:** `recordLink` is split so an item and file can be recorded without a row (`recordItemFile`); `fileInUse` counts a pending swap's file; debridpath's temp-name sweep knows the offload prefix (it removes only links, never a file).

## Decisions (2026-11-30)
- **Arrmada never deletes local files because of debrid.** Freeing disk is the admin's choice, title by title, via **Delete (Locally)**, offered only on `exact` matches. No bulk offload job and no offload retention setting.
- **TorBox is for new requests**; existing titles only show the indicator.
- **Requests:** *Prefer cached* is the default policy (per-profile override: Best only / Never).
- **Show releases on TorBox:** season-level only. Per-episode releases, and season releases over the plan's per-download limit, download locally (qBittorrent/Usenet).
- **Keeper:** hourly, plus on start and on a failed play; detect-and-re-add (TorBox gives no way to refresh an item's 30-day timer).
- **WebDAV path:** `files[].name` from `mylist`, with the single-file fallback; season packs confirmed in Phase 2.

## Still open
- **Usenet on TorBox** (Pro only): out of scope for now.
- **Untested at scale** (check before Phase 2 and Phase 5):
  - whether `mylist` returns thousands of items in one call or pages;
  - any cap on items per account;
  - two items with the same name in WebDAV;
  - per-account limits on simultaneous streams with several Plex users.
- **Keeper re-adds vs TorBox's terms:** re-adding purged items every month, at library scale, may be something TorBox objects to. Read the terms before Phase 5. If the account is lost, every TorBox-served title stops playing, although local files are never affected.
- **Phase 2 leftovers** (check with Phase 3):
  - **decided 2026-11-30:** Phase 4 calls rclone's `vfs/refresh` on Arrmada's mount where it can, else waits and retries, before probing a fresh link. *As built it only waits and retries (90 s): calling `vfs/refresh` needs rclone's remote-control address, which Arrmada has no setting for yet;*
  - season packs' `files[].name` vs TorBox's WebDAV path, live (the rule is the same as for Big Buck Bunny; no pack has been in the account yet);
  - a link made into Arrmada's mount can take up to `--dir-cache-time` (30 s) to resolve, since rclone caches the folder listing; Phase 4's ffprobe of a fresh link waits for it (done);
  - a TorBox item whose file Arrmada never linked can't be served by Arrmada's WebDAV (by design: it lists only linked files);
  - totals that sum `size_bytes` per show or film (the series list's size, Insights) still count a TorBox file's size; only the dashboard splits it out so far. **Decided 2026-11-30:** they must exclude TorBox files (gated on the switch being active); not done in Phase 2 because it touches several list queries and Insights.
- **Who it suits:** the shared rclone mounts need FUSE and mount propagation, and the same paths in Arrmada's and the media server's containers. That works on Unraid, but not on Docker Desktop or with Plex on another machine. Off by default, documented, and maybe rclone bundled in the AIO image.

## Not done here
- Other debrid providers (the interface allows them).
- Streaming without a mount (Plex can't play remote URLs as library files).
- Music, books and audiobooks: video only.
- Any legal or ToS review; this doc only covers the mechanics.
