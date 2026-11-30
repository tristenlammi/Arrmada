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

/** The Settings card. Never the key: only whether one is saved. */
export interface DebridStatus {
  state: DebridState;
  key_set: boolean;
  check?: DebridCheck;
  last_sweep?: DebridSweep;
  cleanup_failures?: DebridCleanupFailure[];
  /** A mount folder overlaps a library, downloads or data folder. */
  mount_problem?: string;
}

export interface DebridTitle {
  files: number;
  exact: number;
  none: number;
  exact_bytes: number;
}

/** A library list's indicator: per title id. */
export interface DebridLibrary {
  titles: Record<string, DebridTitle>;
  exact_bytes: number;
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
}

export interface DebridTitleFiles {
  files: DebridFile[];
  /** The title never goes to TorBox. */
  keep_local?: boolean;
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
  /** The key is checked first; a key TorBox refuses (or a free plan's) isn't saved. */
  setKey: (value: string) =>
    req<{ saved: boolean; check: DebridCheck; status: DebridStatus }>("/api/v1/debrid/key", { method: "PUT", body: JSON.stringify({ value }) }),
  clearKey: () => req<DebridStatus>("/api/v1/debrid/key", { method: "DELETE" }),
  test: () => req<DebridCheck>("/api/v1/debrid/test", { method: "POST" }),
  sweep: () => req<{ job_id?: number }>("/api/v1/debrid/sweep", { method: "POST" }),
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
};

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

/** What a title's badge says: every file cached exactly, some of them, or nothing. */
export function titleCacheLabel(t?: DebridTitle): "all" | "some" | "" {
  if (!t || t.files === 0 || t.exact === 0) return "";
  return t.exact >= t.files ? "all" : "some";
}

export const CACHE_STATE_LABEL: Record<CacheState, string> = {
  exact: "Cached on TorBox",
  equivalent: "Similar release cached",
  none: "Not cached",
  "": "Not checked",
};
