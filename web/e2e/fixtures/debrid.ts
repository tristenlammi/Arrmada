import type { Page } from "@playwright/test";
import type { MockRoute } from "./routes";
import { status } from "./system";
import type { PersonaInfo } from "./users";
import { NOW } from "./clock";
import type { Job } from "../../src/lib/api";
import type { BulkLocalDeleteSummary, DebridLibrary, DebridMount, DebridStatus, DebridTitleFiles } from "../../src/lib/debridApi";
import type { DebridEquivActivity } from "../../src/lib/debridActivity";

// Debrid (TorBox). Off by default, as on a real install: the Settings card's GET is the
// only call any page makes while it's off. debrid.spec.ts turns it on with /status.

export const statusOff: DebridStatus = { state: "off", key_set: false };

export const statusOn: DebridStatus = {
  state: "on",
  key_set: true,
  check: { ok: true, at: 1_790_000_000, account: { plan: 3, plan_name: "Standard", paid: true, slots: 5, permanent_bytes: 500 * 1024 ** 3 } },
  last_sweep: { at: 1_790_000_000, files: 12, exact: 5, none: 4, no_hash: 3, hashes: 9, cached: 4, exact_bytes: 2.5 * 1024 ** 4 },
};

// The Cartographer (1) is cached; Lanterns (4) has one of two tracks cached (partly); Iron
// Tide (5) has nothing; Harbour Lights (series 1) has 3 of 4 episode files cached.
export const movies: DebridLibrary = {
  titles: {
    "1": { files: 1, exact: 1, none: 0, exact_bytes: 9_000_000_000, equivalent: 0, served: 0, cached: 1, offload: 1, offload_bytes: 9_000_000_000 },
    "4": { files: 2, exact: 1, none: 1, exact_bytes: 30_000_000_000, equivalent: 0, served: 0, cached: 1, offload: 1, offload_bytes: 30_000_000_000 },
    "5": { files: 1, exact: 0, none: 1, exact_bytes: 0, equivalent: 0, served: 0, cached: 0, offload: 0, offload_bytes: 0 },
  },
  exact_bytes: 39_000_000_000,
  last_sweep: statusOn.last_sweep,
};

export const series: DebridLibrary = {
  titles: { "1": { files: 4, exact: 3, none: 1, exact_bytes: 6_000_000_000, equivalent: 0, served: 0, cached: 3, offload: 3, offload_bytes: 6_000_000_000 } },
  exact_bytes: 6_000_000_000,
  last_sweep: statusOn.last_sweep,
};

/** The job a bulk Delete (Locally) starts, and its per-title result. */
export const BULK_DELETE_JOB = 4410;

export const bulkMovieSummary: BulkLocalDeleteSummary = {
  titles: [
    { id: 1, title: "The Cartographer", summary: { results: [{ label: "Main file", version_id: 0, done: true, bytes: 9_000_000_000 }], moved: 1, stayed: 0, freed_bytes: 9_000_000_000 } },
    { id: 4, title: "Lanterns", kept: 1, summary: { results: [{ label: "Main file", version_id: 0, done: true, bytes: 30_000_000_000 }], moved: 1, stayed: 0, freed_bytes: 30_000_000_000 } },
    { id: 2, title: "Anchor Point", skipped: "nothing cached on TorBox" },
  ],
  moved: 2, stayed: 0, skipped: 1, freed_bytes: 39_000_000_000,
};

function bulkJob(): Job {
  const at = new Date(NOW).toISOString();
  return { id: BULK_DELETE_JOB, kind: "debrid.delete_local_bulk", target: "movie:selection", trigger: "user:1", status: "succeeded", progress: 1, message: "", error: "", result: bulkMovieSummary, created_at: at, started_at: at, finished_at: at };
}

export const movieFiles: DebridTitleFiles = { files: [{ state: "exact", checked_at: 1_790_000_000, size_bytes: 9_000_000_000 }] };

/** A film's Check TorBox answer: its files, and what the search for other releases found. */
export const movieCheck: DebridTitleFiles = { ...movieFiles, equivalents_search: { releases: 35, eligible: 6, cached: 2, matched: 1 } };

export const seriesFiles: DebridTitleFiles = {
  files: [
    { season: 1, episode: 1, state: "exact", checked_at: 1_790_000_000, size_bytes: 2_000_000_000 },
    { season: 1, episode: 2, state: "exact", checked_at: 1_790_000_000, size_bytes: 2_000_000_000 },
    { season: 1, episode: 3, state: "none", checked_at: 1_790_000_000, size_bytes: 2_000_000_000 },
    { season: 2, episode: 1, state: "exact", checked_at: 1_790_000_000, size_bytes: 2_000_000_000 },
  ],
};

export const mount: DebridMount = {
  arrmada_root: "/mnt/debrid/arrmada",
  torbox_root: "/mnt/debrid/torbox",
  path: "/dav/debrid/",
  user: "arrmada",
  password: "e2e-mount-password-0123456789abcdef",
};

const nowSec = Math.floor(NOW / 1000);
const GB = 1024 ** 3;

/** The Debrid card's view of the search for other releases, working (TorBox on). */
export const equivActivity: DebridEquivActivity = {
  overview: {
    state: "on", per_hour: 30, total: 3275, searched: 58, found: 9, found_files: 31, found_bytes: 627 * GB, failed: 2,
    never_searched: 2880, due: 335, empty: 47, keep_local: 3, anime: 12, first_pass_seconds: 2880 * 120,
    last_at: nowSec - 300, next_at: nowSec + 1500, last_check_at: nowSec - 6 * 3600,
  },
  recent: [
    { media: "series", title_id: 1, season: 2, title: "Harbour Lights", year: 2019, at: nowSec - 300, source: "library", outcome: "found",
      releases: 140, in_profile: 22, cached: 9, matched: 2, matched_files: 2, matched_bytes: 31 * GB, next_due: -1 },
    { media: "movie", title_id: 5, season: 0, title: "Iron Tide", year: 2023, at: nowSec - 2100, source: "library", outcome: "none",
      releases: 35, in_profile: 6, cached: 0, matched: 0, matched_files: 0, matched_bytes: 0, next_due: nowSec - 2100 + 30 * 86400 },
    { media: "movie", title_id: 4, season: 0, title: "Lanterns", year: 2022, at: nowSec - 3900, source: "library", outcome: "failed",
      releases: 0, in_profile: 0, cached: 0, matched: 0, matched_files: 0, matched_bytes: 0, error: "every indexer timed out", next_due: nowSec - 3900 + 86400 },
    { media: "movie", title_id: 1, season: 0, title: "The Cartographer", year: 2021, at: nowSec - 7200, source: "check", outcome: "rechecked", reason: "pace",
      releases: 0, in_profile: 0, cached: 0, matched: 0, matched_files: 1, matched_bytes: 9 * GB, next_due: 0 },
    { media: "movie", title_id: 77, season: 0, title: "", at: nowSec - 9000, source: "library", outcome: "none", gone: true,
      releases: 3, in_profile: 0, cached: 0, matched: 0, matched_files: 0, matched_bytes: 0, next_due: 0 },
  ],
  next: [
    { media: "movie", title_id: 2, season: 0, title: "Anchor Point", year: 2020, bytes: 58 * GB, at: nowSec + 1500 },
    { media: "series", title_id: 1, season: 1, title: "Harbour Lights", year: 2019, bytes: 40 * GB, at: nowSec + 3300 },
  ],
  found: [
    { media: "series", title_id: 1, season: 2, title: "Harbour Lights", year: 2019, release: "Harbour.Lights.S02.1080p.WEB-DL-GRP", releases: 1, files: 2, bytes: 31 * GB, found_at: nowSec - 300 },
    { media: "movie", title_id: 1, season: 0, title: "The Cartographer", year: 2021, release: "The.Cartographer.2021.2160p.WEB-DL.DDP5.1.HEVC-NEW", releases: 1, files: 1, bytes: 9 * GB },
  ],
  found_total: 9,
};

export function routes(): MockRoute[] {
  return [
    { method: "GET", path: "/api/v1/debrid/mount", body: mount },
    { method: "GET", path: "/api/v1/debrid/equivalents/activity", body: equivActivity },
    { method: "DELETE", path: /^\/api\/v1\/debrid\/cleanup\/[^/]+$/, body: statusOn },
    { method: "GET", path: "/api/v1/debrid", body: statusOff },
    { method: "GET", path: "/api/v1/debrid/movies", body: movies },
    { method: "GET", path: "/api/v1/debrid/series", body: series },
    { method: "GET", path: /^\/api\/v1\/debrid\/movies\/\d+$/, body: movieFiles },
    { method: "GET", path: /^\/api\/v1\/debrid\/series\/\d+$/, body: seriesFiles },
    { method: "POST", path: /^\/api\/v1\/debrid\/movies\/\d+\/check$/, body: movieCheck },
    { method: "POST", path: /^\/api\/v1\/debrid\/series\/\d+\/check$/, body: seriesFiles },
    { method: "POST", path: "/api/v1/debrid/sweep", status: 202, body: { job_id: 77, existing: false } },
    { method: "POST", path: "/api/v1/debrid/delete-local", status: 202, body: { job_id: BULK_DELETE_JOB, existing: false } },
    { method: "GET", path: `/api/v1/jobs/${BULK_DELETE_JOB}`, body: bulkJob() },
  ];
}

/** Debrid switched on, as /status and the Settings card say it (for the contrast audit), with the search for other releases working. */
export async function mockDebridOn(page: Page, persona: PersonaInfo) {
  const card: DebridStatus = { ...statusOn, equivalents: { per_hour: 30, total: 3275, searched: 58, found: 9, found_files: 31, found_bytes: 627 * GB, failed: 2 } };
  await page.route("**/api/v1/status", (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(persona), debrid: "on" }) }));
  await page.route("**/api/v1/debrid", (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(card) }) : route.fallback());
}

// Served from TorBox (links into the mount, no local file), for debrid-served.spec.ts.
// The Movies list: The Cartographer (1) plays from TorBox; Lanterns (4) is cached and still
// on disk. The TV list: The Lighthouse Keepers (3) plays wholly from TorBox (40/40, all of
// its 80 GB), Harbour Lights (1) is mixed (4 served, 6 cached and still on disk, of 14),
// Saltwind (2) is cached only.
export const moviesServed: DebridLibrary = {
  titles: {
    "1": { files: 1, exact: 1, none: 0, exact_bytes: 9_000_000_000, equivalent: 0, served: 1, cached: 1, offload: 0, offload_bytes: 0, served_bytes: 9_000_000_000 },
    "4": movies.titles["4"],
    "5": movies.titles["5"],
  },
  exact_bytes: 39_000_000_000,
  served_bytes: 9_000_000_000,
  last_sweep: statusOn.last_sweep,
};

export const seriesServedList: DebridLibrary = {
  titles: {
    "1": { files: 14, exact: 10, none: 4, exact_bytes: 14_000_000_000, equivalent: 0, served: 4, cached: 10, offload: 6, offload_bytes: 9_000_000_000, served_bytes: 6_000_000_000 },
    "2": { files: 18, exact: 9, none: 9, exact_bytes: 15_000_000_000, equivalent: 0, served: 0, cached: 9, offload: 9, offload_bytes: 15_000_000_000 },
    "3": { files: 40, exact: 40, none: 0, exact_bytes: 80_000_000_000, equivalent: 0, served: 40, cached: 40, offload: 0, offload_bytes: 0, served_bytes: 80_000_000_000 },
  },
  exact_bytes: 109_000_000_000,
  served_bytes: 86_000_000_000,
  last_sweep: statusOn.last_sweep,
};

// Harbour Lights' episodes as its page has them (seriesDetail.ts): Specials E01, Season 1
// E01–E10, Season 2 E01–E05, Season 3 E01. Its stats say 210 GB.
const harbourFiles: { season: number; episode: number }[] = [
  { season: 0, episode: 1 },
  ...Array.from({ length: 10 }, (_, i) => ({ season: 1, episode: i + 1 })),
  ...Array.from({ length: 5 }, (_, i) => ({ season: 2, episode: i + 1 })),
  { season: 3, episode: 1 },
];

/** Harbour Lights moved wholly onto TorBox: every file served; the 16 regular episodes are its 210 GB. */
export const seriesAllServed: DebridTitleFiles = {
  files: harbourFiles.map((f) => ({ ...f, state: "exact", checked_at: 1_790_000_000, size_bytes: f.season === 0 ? 1_000_000_000 : 13_125_000_000, served: true })),
};

/** Harbour Lights mixed: Season 1 served (10 × 1.4 GB), Season 2 cached and still on disk, the rest local. */
export const seriesMixedServed: DebridTitleFiles = {
  files: harbourFiles.map((f) => ({
    ...f, checked_at: 1_790_000_000, size_bytes: 1_400_000_000,
    state: f.season === 1 || f.season === 2 ? "exact" : "none",
    ...(f.season === 1 ? { served: true } : {}),
  })),
};

/** The Cartographer served from TorBox (its main file a link into the mount). */
export const movieServedFiles: DebridTitleFiles = { files: [{ state: "exact", checked_at: 1_790_000_000, size_bytes: 9_000_000_000, served: true }] };

/** Debrid on with files served from TorBox (the contrast audit): Harbour Lights mixed (Season
 * 1 served, Season 2 cached), The Cartographer served, and the lists' served titles. */
export async function mockDebridServed(page: Page, persona: PersonaInfo) {
  await mockDebridOn(page, persona);
  const bodies: Record<string, unknown> = {
    "/api/v1/debrid/series/1": seriesMixedServed,
    "/api/v1/debrid/movies/1": movieServedFiles,
    "/api/v1/debrid/series": seriesServedList,
    "/api/v1/debrid/movies": moviesServed,
  };
  await page.route((u) => u.pathname in bodies, (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(bodies[new URL(route.request().url()).pathname]) }) : route.fallback());
}
