import { req } from "./api";
import { debridSize } from "./debridApi";

// TorBox's manual picker: the TorBox section of Choose release (docs/debrid.md, "Choosing
// a TorBox release yourself"). Admin only, and only asked while TorBox is on or paused
// (paused: read only). Releases are named by the search's own tokens; the server keeps
// the links.

export type PickerKind = "movie" | "series";

export interface PickerCoverage {
  covered: number;
  total: number;
  /** "23/23 episodes", "S01–S15: 327/327". */
  label: string;
}

export type PickerCompare = "better" | "same" | "lower" | "mixed" | "unknown";

export interface PickerRow {
  token: string;
  title: string;
  quality: string;
  size_bytes: number;
  pack: "film" | "season" | "seasons" | "complete";
  pack_label: string;
  /** Absent when TorBox listed no files: coverage is unknown until it's added. */
  coverage?: PickerCoverage;
  fill: number;
  replace: number;
  /** Files served from another TorBox release that this one would take over. */
  switch?: number;
  stays: number;
  compare?: PickerCompare;
  warnings?: string[];
  /** Lower quality, or something lost: allowed, but shown in amber. */
  amber?: boolean;
  usable: boolean;
  why?: string;
}

export interface PickerList {
  rows: PickerRow[];
  unchecked?: { token: string; title: string }[];
  checked: number;
  read_only?: boolean;
  keep_local?: boolean;
  bin_off?: boolean;
  anime?: boolean;
}

export interface PickRowRef {
  kind: "movie" | "version" | "episode";
  id: number;
}

export interface PickFill {
  label: string;
  rows: PickRowRef[];
  file?: string;
  size?: number;
}

export interface PickSwap {
  label: string;
  rows: PickRowRef[];
  local: string;
  local_size: number;
  file?: string;
  file_size?: number;
  compare: "better" | "same" | "lower" | "unknown";
  why?: string;
  lost_langs?: string[];
  edition?: string;
}

/** A film or episode served from another TorBox release, which this one takes over. */
export interface PickSwitch {
  label: string;
  rows: PickRowRef[];
  /** The release it plays from now. */
  from: string;
  file?: string;
  file_size?: number;
  compare: "better" | "same" | "lower" | "unknown";
  why?: string;
  edition?: string;
}

export interface PickPlan {
  release: string;
  quality: string;
  size_bytes: number;
  pack: string;
  pack_label: string;
  coverage?: PickerCoverage;
  fill: PickFill[];
  switch?: PickSwitch[];
  swap: PickSwap[];
  stay: { label: string; reason: string }[];
  freed_bytes: number;
  keep_local?: boolean;
  bin_off?: boolean;
  read_only?: boolean;
  anime?: boolean;
  over_limit?: boolean;
  usable: boolean;
  why?: string;
  notes?: string[];
  tolerance_seconds: number;
}

export interface PickResult {
  label: string;
  action: "linked" | "switched" | "replaced";
  done: boolean;
  reason?: string;
  bytes?: number;
  note?: string;
  warnings?: string[];
}

export interface PickSummary {
  release: string;
  results: PickResult[];
  linked: number;
  switched?: number;
  replaced: number;
  stayed: number;
  freed_bytes: number;
}

const base = (kind: PickerKind, id: number) => `/api/v1/debrid/${kind === "movie" ? "movies" : "series"}/${id}/torbox-releases`;
const post = (body: unknown) => ({ method: "POST", body: JSON.stringify(body) });

/** A listing with its lists always present: an older server sent null for an empty one. */
export function normalizeList(l: PickerList): PickerList {
  return { ...l, rows: l.rows ?? [], unchecked: l.unchecked ?? [] };
}

/** A plan with its lists always present (they may come as null, or not at all). */
export function normalizePlan(p: PickPlan): PickPlan {
  return { ...p, fill: p.fill ?? [], swap: p.swap ?? [], switch: p.switch ?? [], stay: p.stay ?? [] };
}

/** A pick's outcome with its results always present. */
export function normalizeSummary(s: PickSummary | null | undefined): PickSummary | null {
  return s ? { ...s, results: s.results ?? [] } : null;
}

export const pickerApi = {
  list: (kind: PickerKind, id: number, tokens: string[]) => req<PickerList>(base(kind, id), post({ tokens })).then(normalizeList),
  check: (kind: PickerKind, id: number, token: string) => req<PickerList>(`${base(kind, id)}/check`, post({ token })).then(normalizeList),
  plan: (kind: PickerKind, id: number, token: string) => req<PickPlan>(`${base(kind, id)}/plan`, post({ token })).then(normalizePlan),
  /** Runs as a job whose result is a PickSummary. */
  pick: (kind: PickerKind, id: number, token: string, rows: PickRowRef[]) =>
    req<{ job_id?: number; existing?: boolean }>(`${base(kind, id)}/pick`, post({ token, rows })),
};

export const COMPARE_LABEL: Record<PickerCompare, string> = {
  better: "Better than yours",
  same: "As good as yours",
  lower: "Lower than yours",
  mixed: "Lower than some of yours",
  unknown: "Quality not comparable",
};

/** Every row the dialog shows going: the fills, the switches and the swaps. */
export function planRows(p: PickPlan): PickRowRef[] {
  return [...p.fill.flatMap((f) => f.rows), ...(p.switch ?? []).flatMap((s) => s.rows), ...p.swap.flatMap((s) => s.rows)];
}

/** "Fills 2 missing · replaces 21 local files (frees 48 GB) · 2 stay as they are". */
export function planLine(p: PickPlan): string {
  const parts: string[] = [];
  if (p.fill.length) parts.push(`fills ${p.fill.length} missing`);
  if (p.switch?.length) parts.push(`switches ${p.switch.length} to this TorBox release`);
  if (p.swap.length) parts.push(`replaces ${p.swap.length} local file${p.swap.length === 1 ? "" : "s"} (frees ${debridSize(p.freed_bytes)})`);
  if (p.stay.length) parts.push(`${p.stay.length} stay${p.stay.length === 1 ? "s" : ""} as ${p.stay.length === 1 ? "it is" : "they are"}`);
  const s = parts.join(" · ");
  return s ? s[0].toUpperCase() + s.slice(1) : "Nothing to do";
}

/** "2 linked from TorBox, 21 replaced (48 GB freed), 2 stayed." */
export function pickSummaryLine(s: PickSummary): string {
  const parts: string[] = [];
  if (s.linked) parts.push(`${s.linked} linked from TorBox`);
  if (s.switched) parts.push(`${s.switched} switched to this release`);
  if (s.replaced) parts.push(`${s.replaced} replaced (${debridSize(s.freed_bytes)} freed)`);
  if (s.stayed) parts.push(`${s.stayed} stayed as ${s.stayed === 1 ? "it was" : "they were"}`);
  return parts.length ? parts.join(", ") + "." : "Nothing was taken from TorBox.";
}

/** A row's counts: "fills 2 · replaces 2". */
export function rowCounts(r: PickerRow): string {
  const parts: string[] = [];
  if (r.fill) parts.push(`fills ${r.fill}`);
  if (r.switch) parts.push(`switches ${r.switch}`);
  if (r.replace) parts.push(`replaces ${r.replace}`);
  if (r.stays) parts.push(`${r.stays} stay${r.stays === 1 ? "s" : ""}`);
  return parts.join(" · ");
}

/** The running-time gate in words: "2 minutes". */
export function toleranceWords(seconds: number): string {
  if (seconds % 60 === 0) return `${seconds / 60} minute${seconds === 60 ? "" : "s"}`;
  return `${seconds} seconds`;
}
