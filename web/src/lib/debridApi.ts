import { req } from "./api";

// Debrid (TorBox), docs/roadmap/DEBRID.md. Off by default: while it's off the only call
// any page makes is the Settings card's GET /debrid (admins, on Connections). Every other
// call here is made only once /status says it's on or paused.

export type DebridState = "off" | "on" | "paused";

export interface DebridAccount {
  plan: number;
  plan_name: string;
  paid: boolean;
  slots: number;
  /** Permanent storage (AirLock) in bytes; 0 when unknown. */
  permanent_bytes: number;
  expires_at?: string;
}

export interface DebridCheck {
  ok: boolean;
  account?: DebridAccount;
  error?: string;
  /** Unix seconds. */
  at: number;
}

export interface DebridSweep {
  at: number;
  files: number;
  exact: number;
  none: number;
  no_hash: number;
  hashes: number;
  cached: number;
  exact_bytes: number;
}

/** A TorBox item Arrmada couldn't remove from the account. */
export interface DebridCleanupFailure {
  torrent_id: string;
  name: string;
  attempts: number;
  error: string;
  /** Unix seconds of the last try. */
  at: number;
  /** Arrmada stopped tracking it; it may still be in the account. */
  dropped?: boolean;
}

/** The keeper's last run: TorBox items it found gone from the account and added back. */
export interface DebridKeeper {
  /** Unix seconds. */
  at: number;
  items: number;
  missing: number;
  readded: number;
  /** Found again under another id (someone added it back). */
  found: number;
  /** Newly unavailable this run. */
  lost: number;
  /** Left for the next run. */
  waiting: number;
  /** Added back since TorBox was turned on. */
  readded_total: number;
  error?: string;
}

/** A TorBox item the keeper can't add back; its films and episodes are searched for again. */
export interface DebridUnavailable {
  torrent_id?: string;
  name: string;
  files: number;
  reason: string;
  since?: number;
}

/** How TorBox is being turned off. */
export type DebridTurnOffMode = "bring_back" | "drop";

/** Turning off's progress. */
export interface DebridTurnOff {
  mode: DebridTurnOffMode;
  started_at: number;
  /** Films and episodes served from TorBox when it started. */
  total: number;
  /** Still served from TorBox. */
  left: number;
  /** Of those left, how many aren't monitored, so won't come back by themselves. */
  not_searched?: number;
  /** TorBox items still being removed from the account. */
  items?: number;
  /** Files that keep failing to drop, with the last error. */
  stuck?: DebridStuck[];
}

/** A turn-off step that keeps failing: the file and the last error, in plain words. */
export interface DebridStuck {
  path: string;
  error: string;
}

/** A Delete (Locally) a crash or a failure left unfinished. */
export interface DebridUnfinishedDelete {
  path: string;
  error?: string;
  /** Its original can't be found and another file is at its path: the admin may forget it. */
  forgettable?: boolean;
}

/** The Settings card. Never the key: only whether one is saved. */
export interface DebridStatus {
  state: DebridState;
  key_set: boolean;
  check?: DebridCheck;
  last_sweep?: DebridSweep;
  cleanup_failures?: DebridCleanupFailure[];
  /** A mount folder overlaps a library, downloads or data folder. */
  mount_problem?: string;
  /** Films and episodes served from TorBox now: turning off asks what to do with them. */
  served?: number;
  /** Everything a plain Off waits for (files served, TorBox files and items still recorded). */
  traces?: number;
  unfinished_deletes?: DebridUnfinishedDelete[];
  keeper?: DebridKeeper;
  unavailable?: DebridUnavailable[];
  /** Set while TorBox is turning off. */
  turn_off?: DebridTurnOff;
  /** The paced search for other releases TorBox has cached (on or paused). */
  equivalents?: DebridEquivalents;
}

/** The paced search for other cached releases, for files TorBox doesn't have exactly. */
export interface DebridEquivalents {
  /** Indexer searches an hour (1 to 60). */
  per_hour: number;
  /** Films and seasons with a file that isn't cached exactly. */
  total: number;
  /** Of those, searched and not due again yet (or found, and re-checked daily instead). */
  searched: number;
  /** Films and seasons with another release cached, and the files and size it would serve. */
  found: number;
  found_files: number;
  found_bytes: number;
  /** Unix seconds of the last search. */
  last_at?: number;
  /** Recent searches that failed (tried again in a day). */
  failed?: number;
}

/** The searches an hour the Debrid card's control allows. */
export const EQUIV_RATE_MIN = 1;
export const EQUIV_RATE_MAX = 60;

/** Another release TorBox has cached for a file: what Delete (Locally) would swap it for. */
export interface DebridOther {
  release: string;
  indexer?: string;
  file_name?: string;
  file_size?: number;
  /** "1080p WEB-DL" */
  quality?: string;
  resolution?: string;
}

export interface DebridTitle {
  files: number;
  exact: number;
  none: number;
  exact_bytes: number;
  /** Local files TorBox has another release of. */
  equivalent?: number;
  /** Files served from TorBox already. */
  served?: number;
  /** Files on TorBox one way or another (served, cached exactly, or another release). */
  cached?: number;
  /** Local files Delete (Locally) would take (cached exactly or another release), and their size. */
  offload?: number;
  offload_bytes?: number;
  /** The served files' part of the title's Size (a film's main file; a show's regular-season
   * episodes): Size minus this is what's on disk. */
  served_bytes?: number;
}

/** Files of a title served from TorBox (links, no local file). */
export function servedFiles(t?: DebridTitle): number {
  return t?.served ?? 0;
}

/** Files of a title cached on TorBox but still on disk (served ones aren't counted). */
export function cachedLocalFiles(t?: DebridTitle): number {
  return Math.max(0, cachedFiles(t) - servedFiles(t));
}

/** Some file of the title plays from TorBox. */
export function onTorBox(t?: DebridTitle): boolean {
  return servedFiles(t) > 0;
}

/** What's on disk of a title whose listed Size is size: the size less what TorBox serves. */
export function sizeOnDisk(size: number | undefined, t?: DebridTitle): number {
  return Math.max(0, (size ?? 0) - (t?.served_bytes ?? 0));
}

/** Files of a title on TorBox one way or another (older answers: those cached exactly). */
export function cachedFiles(t?: DebridTitle): number {
  return t ? (t.cached ?? t.exact) : 0;
}

/** Every file of the title is on TorBox (cached exactly, another release, or served from it). */
export function fullyCached(t?: DebridTitle): boolean {
  return !!t && t.files > 0 && cachedFiles(t) >= t.files;
}

/** Some, but not all, of the title's files are on TorBox. */
export function partlyCached(t?: DebridTitle): boolean {
  return !!t && cachedFiles(t) > 0 && cachedFiles(t) < t.files;
}

/** A library list's indicator: per title id. */
export interface DebridLibrary {
  titles: Record<string, DebridTitle>;
  exact_bytes: number;
  /** What plays from TorBox now: every title's served_bytes. */
  served_bytes?: number;
  last_sweep?: DebridSweep;
}

/** "exact" | "equivalent" | "none" | "" (unchecked). */
export type CacheState = "exact" | "equivalent" | "none" | "";

export interface DebridFile {
  version_id?: number;
  label?: string;
  season?: number;
  episode?: number;
  state: CacheState;
  checked_at?: number;
  size_bytes?: number;
  /** The file is a link to TorBox, not on local disk. */
  served?: boolean;
  /** An admin asked for it on local disk again; its link stays until the download imports. */
  bringing_back?: boolean;
  /** For an "equivalent" file: the other release TorBox has cached. */
  other?: DebridOther;
}

/** One file's Delete (Locally) outcome. */
export interface LocalDeleteResult {
  label: string;
  version_id?: number;
  season?: number;
  episode?: number;
  done: boolean;
  /** Why it stayed local. */
  reason?: string;
  bytes?: number;
  /** Done, but no space is free yet: another copy of the file (still seeding) uses it. */
  note?: string;
  /** Replaced by this other release (an equivalent), not the same file. */
  release?: string;
}

/** A Delete (Locally) run's outcome, file by file (the job's result). */
export interface LocalDeleteSummary {
  results: LocalDeleteResult[];
  moved: number;
  stayed: number;
  freed_bytes: number;
}

/** What a Delete (Locally) or Bring back covers: a film's tracks, or a show's episode, season or all. */
export type OffloadScope = { versionIds?: number[] } | { season?: number; episode?: number };

export interface DebridTitleFiles {
  files: DebridFile[];
  /** The title never goes to TorBox. */
  keep_local?: boolean;
  /** Why a check didn't also search for other releases this time (the pace, Keep local), or which seasons it left. */
  equivalents_note?: string;
  /** What a check's search for other releases found (only on a check that searched). */
  equivalents_search?: DebridEquivSearch;
}

/** A check's search for other releases, step by step. */
export interface DebridEquivSearch {
  /** Releases the indexers answered. */
  releases: number;
  /** Of those, within the quality profile (for a show, season packs). */
  eligible: number;
  /** Of those, cached on TorBox. */
  cached: number;
  /** Of those, recorded for at least one of the files. */
  matched: number;
  /** A show: seasons searched, of its seasons with files. */
  seasons_searched?: number;
  seasons_total?: number;
}

/** "Searched 12 of 31 seasons: 140 releases, 22 season packs within your profile, 9 cached on TorBox, 2 matched your files." */
export function equivSearchLine(s: DebridEquivSearch, kind: "movie" | "series"): string {
  const counts = kind === "series"
    ? `${plural(s.releases, "release")}, ${plural(s.eligible, "season pack")} within your profile, ${s.cached} cached on TorBox, ${s.matched} matched your files`
    : `${plural(s.releases, "release")}, ${s.eligible} within your profile, ${s.cached} cached on TorBox, ${s.matched} matched`;
  const head = kind === "series" && s.seasons_total
    ? `Searched ${s.seasons_searched ?? 0} of ${plural(s.seasons_total, "season")}`
    : "Searched";
  return `${head}: ${counts}.`;
}

function plural(n: number, one: string, many = one + "s"): string {
  return `${n.toLocaleString()} ${n === 1 ? one : many}`;
}

/** One title's outcome in a bulk Delete (Locally). */
export interface BulkLocalDeleteTitle {
  id: number;
  title: string;
  /** Why nothing was tried for it. */
  skipped?: string;
  /** Its files TorBox has neither exactly nor as another release: they stay on disk, untried. */
  kept?: number;
  summary?: LocalDeleteSummary;
}

/** A bulk Delete (Locally)'s outcome (the job's result). */
export interface BulkLocalDeleteSummary {
  titles: BulkLocalDeleteTitle[];
  moved: number;
  stayed: number;
  skipped: number;
  freed_bytes: number;
  /** The run stopped before the end (TorBox paused, the job stopped). */
  stopped?: string;
}

/** What a bulk Delete (Locally) of the selection would cover, from the list's counts. */
export interface BulkOffloadPlan {
  /** Titles with at least one file to go, and those files and their size. */
  titles: number;
  files: number;
  bytes: number;
  /** Of those titles, how many keep some files on disk (not cached on TorBox). */
  partly: number;
  /** Titles with nothing to go: skipped. */
  skipped: number;
}

export function bulkOffloadPlan(lib: DebridLibrary, ids: number[]): BulkOffloadPlan {
  const out: BulkOffloadPlan = { titles: 0, files: 0, bytes: 0, partly: 0, skipped: 0 };
  for (const id of ids) {
    const t = lib.titles[String(id)];
    const n = t?.offload ?? 0;
    if (!t || n === 0) {
      out.skipped++;
      continue;
    }
    out.titles++;
    out.files += n;
    out.bytes += t.offload_bytes ?? 0;
    if (cachedFiles(t) < t.files) out.partly++;
  }
  return out;
}

/** A quality profile's TorBox policy for requests. */
export type DebridPolicy = "prefer" | "best" | "never";

export interface DebridPolicies {
  /** Saved policies by profile key; a profile not listed uses the default. */
  policies: Record<string, DebridPolicy> | null;
  default: DebridPolicy;
}

export const DEBRID_POLICY_LABEL: Record<DebridPolicy, string> = {
  prefer: "Prefer cached",
  best: "Best only",
  never: "Never",
};

export const DEBRID_POLICY_HINT: Record<DebridPolicy, string> = {
  prefer: "Take the best release TorBox has cached that meets this profile. If none is cached, download as usual.",
  best: "Use TorBox only when the release Arrmada would pick anyway is cached.",
  never: "Always download. Nothing on this profile goes to TorBox.",
};

/** The mounts and Arrmada's WebDAV login, for setting up rclone (admin only). */
export interface DebridMount {
  arrmada_root: string;
  torbox_root: string;
  /** The WebDAV's path on Arrmada's own address. */
  path: string;
  user: string;
  password: string;
}

export const debridApi = {
  mount: () => req<DebridMount>("/api/v1/debrid/mount"),
  /** Takes a failed TorBox removal off the card; answers the card's new state. */
  dismissCleanup: (torrentID: string) =>
    req<DebridStatus>(`/api/v1/debrid/cleanup/${encodeURIComponent(torrentID)}`, { method: "DELETE" }),
  status: () => req<DebridStatus>("/api/v1/debrid"),
  setState: (state: DebridState) => req<DebridStatus>("/api/v1/debrid", { method: "PUT", body: JSON.stringify({ state }) }),
  /** Turn TorBox off with files served from it: bring them back locally, or drop them. */
  turnOff: (mode: DebridTurnOffMode) => req<DebridStatus>("/api/v1/debrid/turn-off", { method: "POST", body: JSON.stringify({ mode }) }),
  /** Forget an unfinished Delete (Locally) that can't settle: only its record goes, never a file. */
  forgetUnfinished: (path: string) =>
    req<DebridStatus>("/api/v1/debrid/unfinished-deletes/forget", { method: "POST", body: JSON.stringify({ path }) }),
  /** The key is checked first; a key TorBox refuses (or a free plan's) isn't saved. */
  setKey: (value: string) =>
    req<{ saved: boolean; check: DebridCheck; status: DebridStatus }>("/api/v1/debrid/key", { method: "PUT", body: JSON.stringify({ value }) }),
  clearKey: () => req<DebridStatus>("/api/v1/debrid/key", { method: "DELETE" }),
  test: () => req<DebridCheck>("/api/v1/debrid/test", { method: "POST" }),
  sweep: () => req<{ job_id?: number }>("/api/v1/debrid/sweep", { method: "POST" }),
  /** How many indexer searches an hour the search for other cached releases makes. */
  setEquivRate: (perHour: number) =>
    req<DebridStatus>("/api/v1/debrid/equivalents", { method: "PUT", body: JSON.stringify({ per_hour: perHour }) }),
  movies: () => req<DebridLibrary>("/api/v1/debrid/movies"),
  series: () => req<DebridLibrary>("/api/v1/debrid/series"),
  movie: (id: number) => req<DebridTitleFiles>(`/api/v1/debrid/movies/${id}`),
  show: (id: number) => req<DebridTitleFiles>(`/api/v1/debrid/series/${id}`),
  checkMovie: (id: number) => req<DebridTitleFiles>(`/api/v1/debrid/movies/${id}/check`, { method: "POST" }),
  checkShow: (id: number) => req<DebridTitleFiles>(`/api/v1/debrid/series/${id}/check`, { method: "POST" }),
  policies: () => req<DebridPolicies>("/api/v1/debrid/policies"),
  setPolicy: (profile: string, policy: DebridPolicy) =>
    req<DebridPolicies>("/api/v1/debrid/policies", { method: "PUT", body: JSON.stringify({ profile, policy }) }),
  /** Keep a title local (never TorBox), or let it use TorBox again; answers its panel. */
  keepLocal: (kind: "movie" | "series", id: number, keep: boolean) =>
    req<DebridTitleFiles>(`/api/v1/debrid/${kind === "movie" ? "movies" : "series"}/${id}/keep-local`, { method: "PUT", body: JSON.stringify({ keep_local: keep }) }),
  /** Delete (Locally): admin only, while on. Runs as a job whose result is a LocalDeleteSummary. */
  deleteLocal: (kind: "movie" | "series", id: number, scope: OffloadScope) =>
    req<{ job_id?: number; existing?: boolean }>(`/api/v1/debrid/${kind === "movie" ? "movies" : "series"}/${id}/delete-local`, { method: "POST", body: JSON.stringify(scopeBody(scope)) }),
  /** Delete (Locally) on a selection of films or shows, title by title, as one job (result: BulkLocalDeleteSummary). */
  deleteLocalBulk: (kind: "movie" | "series", ids: number[]) =>
    req<{ job_id?: number; existing?: boolean }>("/api/v1/debrid/delete-local", { method: "POST", body: JSON.stringify({ media: kind, ids }) }),
  /** Bring back locally: marks the files and starts the title's search; answers its panel. */
  bringBack: (kind: "movie" | "series", id: number, scope: OffloadScope) =>
    req<{ marked: number; job_id?: number; files: DebridTitleFiles }>(`/api/v1/debrid/${kind === "movie" ? "movies" : "series"}/${id}/bring-back`, { method: "POST", body: JSON.stringify(scopeBody(scope)) }),
};

function scopeBody(scope: OffloadScope): Record<string, unknown> {
  if ("versionIds" in scope) return scope.versionIds ? { version_ids: scope.versionIds } : {};
  const out: Record<string, unknown> = {};
  if ("season" in scope && scope.season !== undefined) out.season = scope.season;
  if ("episode" in scope && scope.episode) out.episode = scope.episode;
  return out;
}

/** The Delete (Locally) confirmation, as DEBRID.md words it. */
export const DELETE_LOCALLY_BODY = "These files will be deleted from disk. The title stays in your library and plays from TorBox from now on. If TorBox loses it, it will need downloading again.";

/** "2 files deleted locally (3.1 GB freed). 1 stayed local." */
export function offloadSummaryLine(s: LocalDeleteSummary): string {
  const parts: string[] = [];
  if (s.moved > 0) parts.push(`${s.moved} file${s.moved === 1 ? "" : "s"} deleted locally (${debridSize(s.freed_bytes)} freed).`);
  if (s.stayed > 0) parts.push(`${s.stayed} stayed local.`);
  return parts.join(" ") || "Nothing to delete locally.";
}

/** The switch is on or paused: the indicator shows. */
export function debridActive(s?: DebridState | string | null): boolean {
  return s === "on" || s === "paused";
}

/** "1.4 TB", "820 GB": the "could be served from TorBox" total. */
export function debridSize(bytes: number): string {
  if (bytes >= 1024 ** 4) return `${(bytes / 1024 ** 4).toFixed(1)} TB`;
  if (bytes >= 1024 ** 3) return `${Math.round(bytes / 1024 ** 3)} GB`;
  if (bytes >= 1024 ** 2) return `${Math.round(bytes / 1024 ** 2)} MB`;
  return `${bytes} B`;
}

/** "923.8 GB", "1.2 TB", "0 B": a size beside what's on disk and on TorBox. */
export function storedSize(bytes: number): string {
  if (bytes <= 0) return "0 B";
  if (bytes >= 1024 ** 4) return `${(bytes / 1024 ** 4).toFixed(1)} TB`;
  if (bytes >= 1024 ** 3) return `${(bytes / 1024 ** 3).toFixed(1)} GB`;
  return `${Math.max(1, Math.round(bytes / 1024 ** 2))} MB`;
}

/** The words every "On TorBox" (served) indicator carries for a reader. */
export const SERVED_HINT = "Plays from TorBox; no local file.";

/** What a title's badge says: every file on TorBox (cached exactly or another release), some of them, or nothing. */
export function titleCacheLabel(t?: DebridTitle): "all" | "some" | "" {
  if (!t || t.files === 0 || cachedFiles(t) === 0) return "";
  return fullyCached(t) ? "all" : "some";
}

export const CACHE_STATE_LABEL: Record<CacheState, string> = {
  exact: "On TorBox (same file)",
  equivalent: "On TorBox (other release)",
  none: "Not cached",
  "": "Not checked",
};

/** What a file's badge says: "On TorBox (same file)", "On TorBox (other release: 1080p WEB-DL)". */
export function cacheLabel(f: Pick<DebridFile, "state" | "other">): string {
  if (f.state === "equivalent") {
    const q = f.other?.quality || f.other?.resolution;
    return q ? `On TorBox (other release: ${q})` : CACHE_STATE_LABEL.equivalent;
  }
  return CACHE_STATE_LABEL[f.state];
}

/** "Heat.1995.1080p.WEB-DL-GRP (1080p WEB-DL)": an other release, named with its quality. */
export function otherReleaseName(o: DebridOther): string {
  const q = o.quality || o.resolution;
  return q ? `${o.release} (${q})` : o.release;
}

/** "Searched 120 of 900 films and seasons not cached exactly; 40 have a copy of another release cached (3.2 TB)." */
export function equivalentsLine(e: DebridEquivalents): string {
  const parts = [`Other releases: searched ${e.searched.toLocaleString()} of ${e.total.toLocaleString()} films and seasons not cached exactly`];
  parts.push(`${e.found.toLocaleString()} ${e.found === 1 ? "has" : "have"} another release cached (${debridSize(e.found_bytes)})`);
  return parts.join("; ") + ".";
}
