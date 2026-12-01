import type { Page } from "@playwright/test";
import type { MockRoute } from "./routes";
import { status } from "./system";
import type { PersonaInfo } from "./users";
import type { DebridLibrary, DebridMount, DebridStatus, DebridTitleFiles } from "../../src/lib/debridApi";

// Debrid (TorBox). Off by default, as on a real install: the Settings card's GET is the
// only call any page makes while it's off. debrid.spec.ts turns it on with /status.

export const statusOff: DebridStatus = { state: "off", key_set: false };

export const statusOn: DebridStatus = {
  state: "on",
  key_set: true,
  check: { ok: true, at: 1_790_000_000, account: { plan: 3, plan_name: "Standard", paid: true, slots: 5, permanent_bytes: 500 * 1024 ** 3 } },
  last_sweep: { at: 1_790_000_000, files: 12, exact: 5, none: 4, no_hash: 3, hashes: 9, cached: 4, exact_bytes: 2.5 * 1024 ** 4 },
};

// The Cartographer (1) is cached; Lanterns (4) has one of two tracks cached; Harbour
// Lights (series 1) has 3 of 4 episode files cached.
export const movies: DebridLibrary = {
  titles: {
    "1": { files: 1, exact: 1, none: 0, exact_bytes: 9_000_000_000 },
    "4": { files: 2, exact: 1, none: 1, exact_bytes: 30_000_000_000 },
    "5": { files: 1, exact: 0, none: 1, exact_bytes: 0 },
  },
  exact_bytes: 39_000_000_000,
  last_sweep: statusOn.last_sweep,
};

export const series: DebridLibrary = {
  titles: { "1": { files: 4, exact: 3, none: 1, exact_bytes: 6_000_000_000 } },
  exact_bytes: 6_000_000_000,
  last_sweep: statusOn.last_sweep,
};

export const movieFiles: DebridTitleFiles = { files: [{ state: "exact", checked_at: 1_790_000_000, size_bytes: 9_000_000_000 }] };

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

export function routes(): MockRoute[] {
  return [
    { method: "GET", path: "/api/v1/debrid/mount", body: mount },
    { method: "DELETE", path: /^\/api\/v1\/debrid\/cleanup\/[^/]+$/, body: statusOn },
    { method: "GET", path: "/api/v1/debrid", body: statusOff },
    { method: "GET", path: "/api/v1/debrid/movies", body: movies },
    { method: "GET", path: "/api/v1/debrid/series", body: series },
    { method: "GET", path: /^\/api\/v1\/debrid\/movies\/\d+$/, body: movieFiles },
    { method: "GET", path: /^\/api\/v1\/debrid\/series\/\d+$/, body: seriesFiles },
    { method: "POST", path: /^\/api\/v1\/debrid\/movies\/\d+\/check$/, body: movieFiles },
    { method: "POST", path: /^\/api\/v1\/debrid\/series\/\d+\/check$/, body: seriesFiles },
    { method: "POST", path: "/api/v1/debrid/sweep", status: 202, body: { job_id: 77, existing: false } },
  ];
}

/** Debrid switched on, as /status and the Settings card say it (for the contrast audit). */
export async function mockDebridOn(page: Page, persona: PersonaInfo) {
  await page.route("**/api/v1/status", (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(persona), debrid: "on" }) }));
  await page.route("**/api/v1/debrid", (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(statusOn) }) : route.fallback());
}
