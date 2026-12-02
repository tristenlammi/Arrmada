import { req } from "./api";
import { debridSize, type DebridEquivalents, type DebridState } from "./debridApi";

// The search for other releases TorBox has cached, as the Debrid card shows it working
// (docs/roadmap/DEBRID.md, "As built (search info)"): what it did, does next and found.
// Read only, admin only, and only while TorBox is on or paused. Settings only: kept out of
// debridApi.ts so the library pages don't carry it.

export interface DebridEquivOverview extends DebridEquivalents {
  state: DebridState;
  /** Never searched yet (the first pass), searched before and due again, searched with nothing found. */
  never_searched?: number;
  due?: number;
  empty?: number;
  /** Films and seasons the search skips: Keep local titles, anime seasons. */
  keep_local?: number;
  anime?: number;
  /** Unix seconds the pace clock lets the next search start (absent: now). */
  next_at?: number;
  /** Seconds to search everything never searched once, at the rate. */
  first_pass_seconds: number;
  /** Why the search can't run now. */
  waiting?: string;
  /** The last daily library check (which re-checks what was found with TorBox). */
  last_check_at?: number;
}

export interface DebridEquivTitle {
  media: "movie" | "series";
  title_id: number;
  /** A show's season; 0 for a film, or a whole show. */
  season: number;
  title: string;
  year?: number;
  /** No longer in the library. */
  gone?: boolean;
}

export type DebridEquivOutcome = "found" | "none" | "failed" | "skipped" | "rechecked";

export interface DebridEquivSearch extends DebridEquivTitle {
  at: number;
  source: "library" | "check";
  outcome: DebridEquivOutcome;
  reason?: "keep_local" | "anime" | "pace" | "dropped";
  releases: number;
  in_profile: number;
  cached: number;
  matched: number;
  matched_files: number;
  matched_bytes: number;
  error?: string;
  /** Unix seconds of its next search; 0 unknown; -1 not again while TorBox has what was found. */
  next_due: number;
  /** New title: searched again daily. */
  fresh?: boolean;
}

export interface DebridEquivNext extends DebridEquivTitle {
  bytes: number;
  searched_at?: number;
  /** When the pace clock expects to search it (unix seconds). */
  at: number;
}

export interface DebridEquivFound extends DebridEquivTitle {
  release: string;
  /** Different releases found across its files. */
  releases: number;
  files: number;
  bytes: number;
  found_at?: number;
}

export interface DebridEquivActivity {
  overview: DebridEquivOverview;
  recent: DebridEquivSearch[];
  next: DebridEquivNext[];
  found: DebridEquivFound[];
  found_total: number;
}

export const debridActivityApi = {
  activity: (foundLimit?: number) =>
    req<DebridEquivActivity>(`/api/v1/debrid/equivalents/activity${foundLimit ? `?found_limit=${foundLimit}` : ""}`),
};

function n(v: number, one: string, many = `${one}s`): string {
  return `${v.toLocaleString()} ${v === 1 ? one : many}`;
}

/** "4 days", "3 hours", "20 minutes", "under a minute". */
export function spanWords(sec: number): string {
  if (sec < 60) return "under a minute";
  const m = Math.round(sec / 60);
  if (m < 60) return n(m, "minute");
  const h = Math.round(sec / 3600);
  if (h < 48) return n(h, "hour");
  return n(Math.round(sec / 86400), "day");
}

/** "just now", "5 minutes ago", "3 hours ago", "2 days ago". */
export function agoWords(unix: number, nowMs = Date.now()): string {
  const sec = nowMs / 1000 - unix;
  if (sec < 60) return "just now";
  return `${spanWords(sec)} ago`;
}

/** "now", "in 30 days". */
export function inWords(unix: number, nowMs = Date.now()): string {
  const sec = unix - nowMs / 1000;
  if (sec < 60) return "now";
  return `in ${spanWords(sec)}`;
}

/** "Heat (1995)", "Harbour Lights · Season 2"; a title deleted since: "A deleted film". */
export function unitName(t: DebridEquivTitle): string {
  if (t.gone) {
    if (t.media === "movie") return "A deleted film";
    return t.season > 0 ? `A deleted show · Season ${t.season}` : "A deleted show";
  }
  const name = t.year ? `${t.title} (${t.year})` : t.title;
  return t.media === "series" && t.season > 0 ? `${name} · Season ${t.season}` : name;
}

/** The title's page (its season, for a show), or null for a title deleted since. */
export function unitHref(t: DebridEquivTitle): string | null {
  if (t.gone) return null;
  if (t.media === "movie") return `/movies/${t.title_id}`;
  return t.season > 0 ? `/series/${t.title_id}?season=${t.season}` : `/series/${t.title_id}`;
}

/** "(2 files, 31 GB)" */
function filesSize(files: number, bytes: number): string {
  return `(${n(files, "file")}, ${debridSize(bytes)})`;
}

/** "140 releases → 22 in profile → 9 cached → 2 matched (2 files, 31 GB)", stopping at the step that found none. */
export function searchChain(r: Pick<DebridEquivSearch, "releases" | "in_profile" | "cached" | "matched" | "matched_files" | "matched_bytes">): string {
  if (r.releases === 0) return "No releases found";
  const steps = [n(r.releases, "release")];
  if (r.in_profile === 0) return `${steps[0]} → none in profile`;
  steps.push(`${r.in_profile.toLocaleString()} in profile`);
  if (r.cached === 0) return `${steps.join(" → ")} → none cached`;
  steps.push(`${r.cached.toLocaleString()} cached`);
  if (r.matched === 0 && r.matched_files === 0) return `${steps.join(" → ")} → none matched`;
  steps.push(`${r.matched.toLocaleString()} matched`);
  const tail = r.matched_files > 0 ? ` ${filesSize(r.matched_files, r.matched_bytes)}` : "";
  return steps.join(" → ") + tail;
}

/** A recorded search's result in plain words. */
export function outcomeWords(r: DebridEquivSearch): string {
  switch (r.outcome) {
    case "found":
      return searchChain(r);
    case "none":
      return r.releases > 0 ? searchChain(r) : "Nothing cached (no releases found)";
    case "failed":
      return "Indexer failed — tries again tomorrow";
    case "skipped":
      if (r.reason === "keep_local") return "Skipped — the title is set to Keep local";
      if (r.reason === "anime") return "Skipped — anime (only the same file is offered from TorBox)";
      return "Not searched — a search ran moments ago; the library search does it at its pace";
    case "rechecked":
      if (r.reason === "dropped") return "TorBox no longer has the release found — searches again now";
      return `Already found — checked with TorBox${r.matched_files > 0 ? ` ${filesSize(r.matched_files, r.matched_bytes)}` : ""}`;
  }
  return "";
}

/** When it's searched again: "next search in 30 days", "daily while new", "not again while TorBox has it". */
export function nextDueWords(r: Pick<DebridEquivSearch, "next_due" | "fresh" | "outcome">, nowMs = Date.now()): string {
  if (r.next_due === -1) return "not searched again while TorBox has it (checked daily)";
  if (r.next_due <= 0) return "";
  if (r.fresh && r.outcome !== "failed") return `daily while new (next ${inWords(r.next_due, nowMs)})`;
  const when = inWords(r.next_due, nowMs);
  return when === "now" ? "due again now" : `next search ${when}`;
}

/** "Library search" or "Title check". */
export function sourceWords(s: DebridEquivSearch["source"]): string {
  return s === "check" ? "Title check" : "Library search";
}

/** "About 4 days to search everything once at 30 an hour." and when it's waiting, why. */
export function firstPassLine(o: DebridEquivOverview): string {
  const rate = `${o.per_hour.toLocaleString()} an hour`;
  if (o.waiting) return o.waiting;
  if ((o.never_searched ?? 0) === 0) {
    return o.total === 0 ? "Nothing to search: every file is cached exactly, or skipped." : `Everything has been searched once. It carries on at ${rate} as titles fall due.`;
  }
  return `About ${spanWords(o.first_pass_seconds)} to search everything once at ${rate}.`;
}

/** The overview's numbers, as label/value pairs. */
export function overviewRows(o: DebridEquivOverview): { label: string; value: string }[] {
  const rows = [
    { label: "Searched", value: `${o.searched.toLocaleString()} of ${n(o.total, "film or season", "films and seasons")}` },
    { label: "Not searched yet", value: (o.never_searched ?? 0).toLocaleString() },
    { label: "Found", value: o.found > 0 ? `${o.found.toLocaleString()} ${filesSize(o.found_files, o.found_bytes)}` : "0" },
    { label: "Nothing found", value: (o.empty ?? 0).toLocaleString() },
    { label: "Due again", value: (o.due ?? 0).toLocaleString() },
    { label: "Failed (retrying)", value: (o.failed ?? 0).toLocaleString() },
  ];
  const skipped: string[] = [];
  if ((o.keep_local ?? 0) > 0) skipped.push(`${(o.keep_local ?? 0).toLocaleString()} Keep local`);
  if ((o.anime ?? 0) > 0) skipped.push(`${(o.anime ?? 0).toLocaleString()} anime`);
  rows.push({ label: "Skipped", value: skipped.length ? skipped.join(", ") : "0" });
  rows.push({ label: "Rate", value: `${n(o.per_hour, "search", "searches")} an hour` });
  return rows;
}
