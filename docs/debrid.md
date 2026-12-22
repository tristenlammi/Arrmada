# Playing films and episodes from TorBox (Unraid)

TorBox (debrid) is optional and off by default. With it on, a film or episode can be served
from your TorBox account instead of your disks. Plex and Jellyfin see the same file at the
same path either way: the library file is a link into a mount of TorBox's files.

Nothing on this page is needed unless you turn TorBox on under Settings → Connections →
Download clients → **Debrid (TorBox)**. Arrmada never deletes a local file because of
TorBox. The design is in [roadmap/DEBRID.md](roadmap/DEBRID.md).

> **Testing a pre-release `feat/debrid` build:** its database change (migration 0357)
> grew while it was unreleased. A test database that already ran an earlier 0357 doesn't
> get the newer parts, so start that test install from a fresh database.

> This needs FUSE and mount propagation between containers. Unraid has both. Docker
> Desktop (Windows, macOS) doesn't, and neither does a media server on another machine.

## How it fits together

Two read-only rclone mounts, at the **same path** on the host, in Arrmada's container and
in Plex's or Jellyfin's:

| Mount | What it is | Notes |
|---|---|---|
| `/mnt/debrid/torbox` | TorBox's own WebDAV (`webdav.torbox.app`) | Works when Arrmada is down. Lists new items about 15 minutes late. |
| `/mnt/debrid/arrmada` | Arrmada's own small WebDAV | Only the files Arrmada has linked, available at once. Needs Arrmada running. |

A new film or episode is linked into `/mnt/debrid/arrmada` first, so it plays at once.
Every 5 minutes Arrmada moves each link to its twin under `/mnt/debrid/torbox` once TorBox's
WebDAV lists it with the right size. After that it keeps playing even when Arrmada is
stopped.

The paths above are the defaults. You can change them, but every container must use the
same paths: literally the same, not another path to the same place (no aliases such as a
second bind of the same folder, and no symlinks or chains of links to reach a mount).

## 1. Install rclone on the Unraid host

Install the **rclone** plugin from Community Apps (it puts `rclone` on the host). Check it
works: `rclone version` in the Unraid terminal.

## 2. Add the two remotes

In the Unraid terminal:

```sh
# TorBox's WebDAV: your TorBox email and your WebDAV password (torbox.app → Settings).
rclone config create torbox webdav url=https://webdav.torbox.app vendor=other \
  user='you@example.com' pass='your-torbox-webdav-password' --obscure

# Arrmada's WebDAV: on the Debrid card, press "Show mount login" and copy the address,
# user and password. The address is Arrmada's own, ending in /dav/debrid/.
rclone config create arrmada webdav url=http://192.168.1.10:7880/dav/debrid/ vendor=other \
  user=arrmada pass='password-from-the-card' --obscure
```

Arrmada's WebDAV only answers from your own network, only while TorBox is On or Paused, and
only with that login. It lists nothing but the files Arrmada has linked.

## 3. Mount both at array start

With the **User Scripts** plugin, add a script named **debrid-mount**, set to run **At
Startup of Array**:

```sh
#!/bin/bash
# TorBox mounts for Arrmada (docs/debrid.md). Read only; cache bounded to 50 GB each.
mkdir -p /mnt/debrid/torbox /mnt/debrid/arrmada /mnt/user/appdata/rclone-cache
mount --make-shared /mnt/debrid 2>/dev/null || { mount --bind /mnt/debrid /mnt/debrid && mount --make-shared /mnt/debrid; }

for remote in torbox arrmada; do
  dir="/mnt/debrid/$remote"
  if mountpoint -q "$dir"; then
    if timeout 10 ls "$dir" >/dev/null 2>&1; then echo "$remote is already mounted"; continue; fi
    fusermount -uz "$dir"; sleep 1   # mounted but dead: clear it first
  fi
  rclone mount "$remote:" "$dir" \
    --read-only --allow-other \
    --dir-cache-time 30s \
    --vfs-cache-mode full --vfs-cache-max-size 50G --vfs-cache-max-age 24h \
    --cache-dir "/mnt/user/appdata/rclone-cache/$remote" \
    --vfs-read-chunk-size 16M --vfs-read-chunk-streams 0 \
    --buffer-size 64M \
    --timeout 60s --contimeout 15s --low-level-retries 3 \
    --log-file "/mnt/user/appdata/rclone-cache/$remote.log" \
    --daemon
done
```

It's safe to run again at any time: a mount that works is left alone, and a dead one is
cleared and mounted again. Start it with **Run In Background**, not Run Script: closing Run
Script's window can end the mounts with it.

And one named **debrid-unmount**, set to run **At Stopping of Array**:

```sh
#!/bin/bash
fusermount -uz /mnt/debrid/arrmada
fusermount -uz /mnt/debrid/torbox
```

What the flags do, and why (measured with Big Buck Bunny on TorBox, from Australia):

- `--read-only`: nothing ever writes through the mount.
- `--allow-other`: the containers' users can read it.
- `--dir-cache-time 30s`: a new item shows within 30 seconds.
- `--vfs-cache-mode full` with `--vfs-cache-max-size` and `--vfs-cache-max-age`: seeks
  work like a local file, and the cache can't fill the disk. Put the cache on a pool,
  not the array.
- `--vfs-read-chunk-size 16M --vfs-read-chunk-streams 0`: read each file over one
  connection. This guide used to say `4`, which is faster (TorBox limits each connection to
  about 50–75 Mb/s; four gave about 280 Mb/s, and cold seeks took about 390 ms instead of
  930 ms). But parallel streams have an open rclone bug
  ([rclone #9900](https://github.com/rclone/rclone/issues/9900)) that can leave a read
  waiting for ever, and the `--timeout` flags below don't end it. One connection is enough
  for most films and episodes; a very high-bitrate 4K remux may buffer.
- `--buffer-size 64M`: smooth playback.
- `--timeout 60s --contimeout 15s --low-level-retries 3`: a read that stalls fails instead
  of hanging. `--timeout` is rclone's idle timeout: a connection that moves no data for
  60 seconds is dropped (the default is 5 minutes). `--contimeout` bounds connecting
  (default 1 minute). `--low-level-retries` is how often one request is retried before
  rclone gives up and the read returns an error (default 10). Without them a stalled read
  can block for the better part of an hour, and a program reading through the mount sits
  in uninterruptible sleep that not even `kill -9` ends: a container with such a process
  in it can't be stopped, so `./update.sh` can't replace Arrmada. (A healthy mount is
  never near these limits: TorBox answers in under a second.)

**Already using the mount?** In your startup script, change `--vfs-read-chunk-streams 4` to
`0`, and add the `--timeout 60s --contimeout 15s --low-level-retries 3` line if it isn't
there. Then, with nothing playing from TorBox, run debrid-unmount and debrid-mount once (or
restart the array) so the mounts pick it up, and restart your media server's container.

Arrmada's mount only starts working once TorBox is On in Arrmada (before that its WebDAV
answers "not found"). Run debrid-mount again after turning it on, or restart the
array.

## 4. Give the mounts to Arrmada and your media server

Edit **each** container (Arrmada, Plex or Jellyfin) in the Docker tab and **Add another
Path**:

| Setting | Value |
|---|---|
| Container Path | `/mnt/debrid` |
| Host Path | `/mnt/debrid` |
| Access Mode | **Read Only - Slave** |

"Slave" lets mounts made on the host after the container started show up inside it. The
container path must be exactly `/mnt/debrid` in every container: the library links point
at those paths, and a link only works where the path is the same.

If you run rclone in a container instead of on the host, that container needs
`/mnt/debrid` with **Shared** access (rshared), `--device /dev/fuse` and `--cap-add
SYS_ADMIN`; the others still use Read Only - Slave. Arrmada's own container needs no
extra privileges in either case.

Check it from Arrmada's console: `ls /mnt/debrid/torbox` lists your TorBox items. If it's
empty but works on the host, the container started before the mounts did: restart it once
(and set the startup script to run before Docker starts its containers, or give them an
autostart delay).

## 5. Media server settings

Plex and Jellyfin would otherwise read whole files over the network to make thumbnails.
Turn these off for libraries that have files served from TorBox:

**Plex** (Settings → Library, and each library's Advanced settings):

- Generate video preview thumbnails: **Never**
- Generate chapter thumbnails: **Never**
- Analyze audio tracks for loudness: **Never**
- Perform extensive media analysis during maintenance: **off**
- Generate intro video markers, and credits video markers: **as a scheduled task** if you
  want Skip Intro and Skip Credits, or **Never** for the least traffic. Finding them reads a
  good part of each file from TorBox once, so keep it to the maintenance hours.

**Jellyfin** (Dashboard → Libraries → each library):

- Enable trickplay image extraction: **off**
- Extract chapter images during the library scan: **off**
- Media segment providers (intro and credit detection, e.g. Intro Skipper): **off**, or run
  them as a scheduled task overnight if you want intro skipping
- Enable real-time monitoring: **off** (a network mount sends no change events)

Arrmada already leaves files served from TorBox alone in Convert, in subtitle extraction and
AI subtitles (subtitles from providers still work), and in anything else that would read a
whole file.

## New downloads from TorBox

With TorBox **On** (not Paused), Arrmada asks TorBox first whenever it would grab a film, a
missing season or an upgrade. A release your quality profile allows that TorBox has cached
is added to your TorBox account and linked into your library at once, with no download.
Anything else downloads as usual, and so does everything if TorBox doesn't answer within a
few seconds.

- **Each quality profile** (Settings → Quality) has a TorBox setting:
  - **Prefer cached** (the default): the best cached release that meets the profile.
  - **Best only**: only when the release Arrmada would pick anyway is cached.
  - **Never**: always download.
- **Keep local** on a film's or show's TorBox panel keeps its new downloads off TorBox, and
  it isn't searched for other releases (below): its Check TorBox asks about the same files
  only and says so. Untick it and it goes back to the front of that search's queue.
- **Shows** take whole seasons (or more) from TorBox, never single episodes, and nothing
  bigger than your plan allows in one download (200 GB on Essential and Standard, 1 TB on
  Pro).
- **A file already on your disks is never replaced by TorBox.** Its upgrades download as
  before. A file served from TorBox takes a cached upgrade from TorBox (the link is
  swapped).
- Requests and Activity → History say **From TorBox** for these.
- **Check TorBox** on a title also searches your indexers for another cached release your
  quality profile accepts, and marks those files "On TorBox (other release: …)". The panel
  then says what the search found, for example "Searched 12 of 31 seasons: 140 releases, 22
  season packs within your profile, 9 cached on TorBox, 2 matched your files." A show's
  check searches up to 12 seasons and may fetch up to three .torrent files for each. The
  daily check never searches; the search for other releases (below) does, a few an hour.

## Files with no recorded torrent: other releases

Most of a library that came from Radarr or Sonarr has no recorded torrent, so TorBox can't
be asked about the exact file. For those, Arrmada searches your indexers for **another
release** of the film or season that TorBox has cached and your quality profile accepts.

- It runs by itself while TorBox is On or Paused, **a few searches an hour** (10 by default;
  set it on the Debrid card, from 1 to 60). It goes through films and seasons not searched
  yet first, biggest first, one indexer search each (season packs or bigger for shows), on
  your **torrent indexers only** (Usenet ones are never asked), with their limits and
  backoff. Each search may also fetch up to three .torrent files to read their hashes.
- While TorBox is down or its account can't be checked, it waits and searches nothing.
- **How often it looks again:**
  - nothing is searched a second time until everything has been searched once;
  - where nothing was found: again after **30 days**, then **60**, then **every 90**;
  - **new titles** (a film whose cinema, digital or disc release was in the last 60 days, a
    season with an episode that aired then, or a file imported in the last 30 days): again
    **a day later**, while they're new (better releases tend to turn up soon after);
  - a search that failed (an indexer error): again a day later;
  - where another release **was found**, it doesn't search again. The daily library check
    asks TorBox whether it still has that release (no indexer search); if it doesn't, the
    file goes back to unchecked and its film or season is searched again soon;
  - **Keep local** titles are never searched.
- It carries on where it left off after a restart. **Check library now** (or Run now on the
  Tasks page) searches the next one at once, at most once per pause between searches.
- The Debrid card shows how far it got: "searched X of Y films and seasons not cached
  exactly; Z have another release cached (N TB)". Below that line, so you can watch it
  work (read only; it updates every 45 seconds while the page is open):
  - **Overview:** searched out of the total, not searched yet, found (files and size),
    nothing found, due again, failed (retrying), skipped (Keep local, anime), the rate,
    and roughly how long the first pass has left ("About 4 days to search everything once
    at 30 an hour"), or why it's waiting (TorBox not answering).
  - **Recent searches:** the last 25 the library search and title checks made, newest
    first: the film or season (a link to its page), when, what it saw ("140 releases → 22
    in profile → 9 cached → 2 matched (2 files, 31 GB)", "Indexer failed — tries again
    tomorrow", "Already found — checked with TorBox") and when it looks again.
  - **Up next:** the next five films or seasons, in the order it will pick them, with when.
  - **Found:** the films and seasons with another release cached, biggest first, with the
    release name, files and size (the biggest ten; "Show more" lists the rest).
- It only notes a release Delete (Locally) would take (the same cut, at least as good under
  your profile): the badge says **On TorBox (other release: 1080p WEB-DL)**, next to **On
  TorBox (same file)** for exact matches. Nothing is added to TorBox, linked or deleted.

- **Items you added yourself** on torbox.app are never removed from your account by
  Arrmada, even when a request used one and the title is later deleted. Only items Arrmada
  added are removed once nothing uses them.

## What to expect

- **Served from TorBox looks different from on disk.** A film or episode served from TorBox
  (a link into the mount, with no local file) says **On TorBox**, with a cloud, in its own
  blue, wherever a local file would say **Downloaded**: the episode cards, a film's header
  and versions, and its file panel ("On TorBox" instead of "On disk"; the path shown is
  the link). The hover says "Plays from TorBox; no local file." A season says
  **On TorBox 20/20** apart from **TorBox 8/10** (files still on disk that TorBox also has
  cached), and a season served whole has a dashed blue outline and "All on TorBox" on its
  card. A show's header splits its size: "327/327 monitored episodes · 0 B on disk ·
  923.8 GB on TorBox" (or "412.0 GB on disk · 511.0 GB on TorBox" when mixed). The Files tab
  says which seasons' files are on TorBox.
- **The Movies and TV lists** give a title served from TorBox a cloud badge on its poster
  (the cloud alone when all of it is; "☁ 20/472" when part is), apart from the **TB** badge
  for files cached on TorBox but still on disk. In the table, the TorBox column reads
  **On TorBox 327/327**, **Cached 9/472**, or **On TorBox 20 · Cached 40 /472**, and the Size
  column is the size on disk with what plays from TorBox under it; sorting by Size (and
  the grid's "Size on disk") goes by the size on disk, so the biggest local titles still
  come first. The **On TorBox** filter shows titles with any file served from TorBox.
  **Fully cached on TorBox** and **Partly cached on TorBox** still count a file as on TorBox
  whether it's served from TorBox or only cached there. Above the list, "Served from
  TorBox: 2 shows, 924.0 GB" joins the "Could be served from TorBox" total.
- All of this shows to managers and admins only (requesters never see TorBox), and only
  while TorBox is On, Paused or turning off. Off, nothing changes.
- **Deleting** a film or episode served from TorBox removes its link (it never goes to the
  recycle bin; there's nothing local), and removes the item from your TorBox account once
  nothing else uses it. Nothing under the mounts is ever deleted.
- **The dashboard** shows "Served from TorBox" apart from your disks: those files take no
  local space.
- **A file TorBox can't reach right now** (a mount down, TorBox out) is not treated as
  deleted: Arrmada doesn't clear it, search for it again or flag it missing.
- **TorBox down**: files served from TorBox don't play; local files are fine.
- **Arrmada down**: files linked in the last ~15 minutes don't play until it's back;
  everything else does.

## Troubleshooting

- Titles from TorBox are missing in Plex or Jellyfin, and `ls /mnt/debrid/torbox` is empty on
  the host: the mounts aren't running. Run debrid-mount (with **Run In Background**), check
  `ls` again, restart your media server's container and Arrmada's so they see the mounts,
  then scan the library.
- `ls /mnt/debrid/arrmada` says "Transport endpoint is not connected": the mount died.
  Run debrid-unmount, then debrid-mount.
- `./update.sh`, or stopping Arrmada, hangs or fails with "did not receive an exit event"
  (or "The container name "/Arrmada-app" is already in use"): a read through a TorBox mount
  is stuck, and the process doing it can't be killed until the mount answers. `ls` on one of
  the mounts hangs too. On the host:
  1. `ps -eo pid,stat,cmd | awk '$2 ~ /^D/'` lists the stuck processes (state D).
  2. Run debrid-unmount, then debrid-mount (from User Scripts, or
     `bash /boot/config/plugins/user.scripts/scripts/debrid-unmount/script` and the same for
     debrid-mount). If a process is still listed in step 1, end the stuck mount's rclone:
     `pkill -f 'rclone.* mount arrmada:'` (or `torbox:`), then run debrid-mount again. (On
     Unraid the program is called `rcloneorig`, which this pattern also matches.)
  3. `docker rm -f Arrmada-app`, then `./update.sh` again (or
     `docker compose up -d --no-build --no-deps arrmada-app` to start the version that's
     already built).

  The usual cause is `--vfs-read-chunk-streams 4`, which this guide used to recommend: set
  it to `0` (step 3), and make sure your startup script has the `--timeout` flags too.
- One CPU core sits at 100% "iowait" for hours, or Plex keeps a `Plex Transcoder` running
  with nobody watching: the same stuck read. Clear it with the steps above, then restart your
  media server's container.
- Arrmada's mount is empty: nothing is linked yet, or TorBox is Off in Arrmada, or the
  login is wrong. `rclone lsd arrmada:` on the host shows the error.
- A file plays in Arrmada's container but not Plex's: the container path isn't
  `/mnt/debrid`, or its access mode isn't Slave.

## Delete (Locally) and Bring back locally

For admins, with TorBox **On**. A film or episode TorBox has cached (the same file, or
another release of it) gets **Delete (Locally)** next to its Delete file (a season next to
Delete files, an episode in its menu). It deletes the file from your disk and keeps the
title in your library, playing from TorBox. If TorBox ever loses it, it needs downloading
again.

Before anything is deleted, each file is checked: TorBox still has it cached, its copy is
the same size, it shows up in `/mnt/debrid/arrmada`, and ffprobe reads the same streams
and length through the link as from your file. Then the link takes the file's place (same
path, same name: Plex and Jellyfin see no change) and the file goes the way Delete file
sends it: to the recycle bin when it's on. If any check fails, the file stays on disk,
untouched, and the summary says why. A season runs file by file; two episodes in one file
go together or not at all. The rclone mounts must be running (step 3), or every file stays
local. A file a torrent client is still seeding has another copy on disk: deleting it
locally frees no space until the torrent is removed.

**Another release** (the "other release" badge): the file is **replaced by a different
release**, and the confirmation names it and its quality. It's stricter than the same file:

- the recycle bin must be on (your file goes there, so it can be restored);
- the release must be one your quality profile would grab (its bitrate window included),
  at the same resolution or higher, carrying nothing the profile avoids that your file
  doesn't, and ranked at least as high as your file by the profile (the same rules an
  upgrade is judged by);
- it must be the same cut: a release naming an edition (Extended, Unrated, Director's Cut,
  IMAX, Remastered…) your file doesn't, or the other way round, is refused;
- it must still be cached, and for an episode, the season pack must hold a file whose own
  name says that very season and episode (S01E02), with the pack numbered like the show;
- for **anime**, only the same file is offered: its episodes can't be told apart by length;
- ffprobe through the link must find a video stream, the same length as your file (within
  0.5%, or 10 seconds for a film and 5 for an episode when that's more), the same number of
  chapters when both have them, a picture no smaller, every audio language your file has,
  and no language your profile avoids.

If anything doesn't match, your file stays, untouched. Otherwise the link gets the name an
import of that release would get (so Plex and Jellyfin may see a new file name), the title
is recorded as that release, and History says "Deleted locally (now from TorBox, release
…)". When the name changes, the link is put in place and recorded before your file goes to
the recycle bin; if Arrmada stops part way, it puts your file back at its path. Subtitles
next to your file are never moved or deleted: when the name changes they no longer pair
with the new file, History says so, and Subtitles (when it's on) fetches new ones.

**Many titles at once**: on the Movies or TV list, **Select** the titles, then **Delete
(Locally)…** in the bar (admins, TorBox On). It first says what will happen: how many files
of how many titles go to TorBox and the space freed, how many titles are only partly cached
(their other files stay on disk), and how many have nothing cached (skipped). It then runs
each title's own Delete (Locally), one after another, with every check above; only files
TorBox has (the same file or another release) are touched. At the end it lists each title:
what went, what stayed and why. If Arrmada restarts part way, the file being swapped is put
right as for a single title, the titles done stay done, and the rest are left as they were
(select them again).

**Filters**: the lists have **Fully cached on TorBox** (every file of the title is on TorBox:
the same file, another release, or already served from it; for a show, every episode file)
and **Partly cached on TorBox** (some of them).

**Bring back locally** on a file served from TorBox downloads it again the normal way (the
file must be monitored, and a show's searching on). It keeps playing from TorBox until the
download is imported; then the local file replaces the link, whatever its quality. It works
while TorBox is Paused too.

## Choosing a TorBox release yourself

For admins. A film's **Interactive search** (and each version's **Search**), a season's
**Choose release…** and a show's **Choose release…** have a **TorBox** section above the
usual list while TorBox is **On**. While it's Paused the section shows, read only; while
it's Off, or for anyone but an admin, there's no section and nothing asks TorBox.

The section lists the releases of that very search that TorBox has cached right now (one
cache check for all of them). For a season: season packs, and complete-series or
multi-season packs that hold the season. For the whole show: complete-series and
multi-season packs, and each single season's pack (picked as that season). A release whose hash Arrmada didn't read (its indexer gives only a
.torrent link, and the search's three .torrent fetches went on others) is listed under
"couldn't be checked"; **Check** fetches that one's .torrent and asks TorBox. Each row
says:

- the quality, the size and the pack (season pack, "S01–S15 complete");
- the coverage of your episodes, from the file list TorBox gives, matched only by the
  season and episode each file's name states (S01E02): "23/23 episodes", "S01–S15:
  327/327". When TorBox lists no files: "coverage unknown" (each file is matched once it's
  added; anything it doesn't hold stays as it is);
- how many episodes (or the film) with no file it would fill, how many local files it would
  replace, how many already served from another TorBox release it would switch, and how it
  compares with them under your quality profile: better, as good,
  lower, or lower than some;
- warnings, in amber: lower quality, audio languages your file has that the release's name
  doesn't, a different cut (Extended, Director's Cut…). These are only warnings: you
  chose the release.

**Use this…** opens a confirmation that lists exactly what happens: each local file and the
TorBox file it maps to, with sizes, the comparison and anything lost; the films or
episodes with no file it links; those it switches from another TorBox release; what stays as
it is and why (already playing from this release,
the pack has no file for it, a double episode the pack splits…); and the space freed. It
says when the title is set to **Keep local** (picking still works: it's your choice, and
Keep local stays set for new downloads). **Take from TorBox** runs it as a job, file by
file, and the section then lists what happened to each file:

- **Films and episodes with no file** are linked from TorBox exactly like a new download
  TorBox had cached, and say **From TorBox** in History.
- **Files already served from another TorBox release** are switched to this one: the link in
  your library points at the new release instead. It can be a lower quality, if that's what you
  pick, and you can switch back the same way. No local file is involved. One that can't be
  linked stays on the release it had. A double episode only switches to a release that has it
  as one file. A release Arrmada added that nothing plays from any more is removed from your
  TorBox account.
- **Local files** go through **Delete (Locally)** onto the release. Each one first needs:
  - the recycle bin on (the local file goes there, so it can be put back);
  - its episode matched by the season and episode the TorBox file's own name states;
  - TorBox's copy to show up in `/mnt/debrid/arrmada` (the rclone mount must be running)
    and ffprobe to read it, with a video stream;
  - its running time within **2 minutes** of your file's (per film or episode; the search
    for other releases is stricter, within seconds). A different episode or a different
    cut is further off than that;
  - for anime: a pack whose every file names its season and episode, with each season it
    holds matching your episodes exactly. Anything less certain is refused, and nothing is
    touched.

  The profile's "at least as good" rule doesn't apply here, and a different cut or lost
  audio language is a warning, not a refusal. A file that fails a check stays on disk,
  untouched, and the summary says why. If Arrmada stops part way, the file being swapped
  is put back by itself, as for any Delete (Locally).

The release is added to your TorBox account as Arrmada's (unless it's already there as
yours: then it stays yours and is never removed by Arrmada), and from then on it's like any
other file served from TorBox: the keeper adds it back if TorBox drops it, **Bring back
locally** works, and turning TorBox off brings it back or drops it. A complete-series pack
used by several seasons is one item in your account; it's removed only when no episode
uses it any more. Only the files you confirmed are touched: nothing automatic (the search
for other releases, new downloads, Delete (Locally)) changes.

## Keeping TorBox's items

TorBox removes an item from your account when nobody has read from it for 30 days, and
there's no way to refresh that. So Arrmada's **keeper** looks every hour (and at start, and
soon after a file served from TorBox couldn't be read): it lists your account once and adds
back, by its torrent hash, any item your films and episodes use that's gone. TorBox usually
has it cached still, so it's back in a second. Its links point at Arrmada's mount for a
few minutes, then at TorBox's own once its WebDAV lists it again. It adds back up to 25 a
run; the rest wait for the next hour. Paused, it still runs.

When an item can't come back (TorBox no longer has it cached, it came from Usenet so it
has no hash, its files changed, or adding it keeps failing), the Debrid card lists it under
**No longer available on TorBox**. Its films and episodes are searched for again, a few per
sweep: from TorBox again if a cached release meets the profile and TorBox is On, otherwise
downloaded the usual way. Until then they show as missing; the link stays where it is, and
the file isn't treated as deleted.

The card shows when the keeper last looked and how many items it has added back.

## Turning TorBox off

With nothing served from TorBox, **Off** is instant. With films or episodes playing from
it, Arrmada asks what to do with them:

- **Bring them back locally.** Each one is downloaded again, a few per search sweep. It
  keeps playing from TorBox until its download arrives and replaces the link. TorBox shows
  **Turning off** (it behaves as Paused) with the progress, and switches itself Off once
  nothing is left. A film or episode that isn't monitored won't come back: turn monitoring
  on, or choose **Drop the rest**.
- **Drop them.** The links are removed now and those films and episodes show as missing.
  Monitored ones are searched for again once TorBox is off. Only items Arrmada added are
  removed from your TorBox account; ones you added yourself stay.

Either way no local file is touched. If Arrmada restarts part way, it carries on at start.
Once Off, Arrmada behaves as if TorBox had never been on.

If a file can't be dropped (Arrmada isn't allowed to change its folder, or the library
share isn't mounted: the library folder is missing or empty, or the title's own folder is
missing), the card lists it with the reason. Fix the cause; Arrmada tries again
every 5 minutes.

**Unfinished Delete (Locally)**: if Arrmada stopped in the middle of a Delete (Locally), it
puts the local file back by itself, and the card lists it until then. TorBox can't turn off
while one is listed. In the rare case where the original file can't be found and another
file has taken its place, the card offers **Forget it**: Arrmada stops trying, and no file
is touched.
