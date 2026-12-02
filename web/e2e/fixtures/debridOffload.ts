import type { MockRoute } from "./routes";
import { movieFiles, seriesFiles } from "./debrid";
import { NOW } from "./clock";
import type { Job } from "../../src/lib/api";
import type { DebridTitleFiles, LocalDeleteSummary } from "../../src/lib/debridApi";

// Debrid (TorBox), Phase 4: Delete (Locally) and Bring back locally. Admin only, and only
// called while TorBox is on (debrid-offload.spec.ts turns it on).

export const MOVIE_DELETE_JOB = 4401;
export const SERIES_DELETE_JOB = 4402;
export const MOVIE_BRING_BACK_JOB = 4403;
export const SERIES_BRING_BACK_JOB = 4404;

export const movieSummary: LocalDeleteSummary = {
  results: [{ label: "Main file", version_id: 0, done: true, bytes: 9_000_000_000 }],
  moved: 1, stayed: 0, freed_bytes: 9_000_000_000,
};

export const seasonSummary: LocalDeleteSummary = {
  results: [
    { label: "S01E01", season: 1, episode: 1, done: true, bytes: 2_000_000_000 },
    { label: "S01E02", season: 1, episode: 2, done: false, reason: "TorBox's copy doesn't play like the local file" },
  ],
  moved: 1, stayed: 1, freed_bytes: 2_000_000_000,
};

function job(id: number, kind: string, target: string, result: unknown): Job {
  const at = new Date(NOW).toISOString();
  return { id, kind, target, trigger: "user:1", status: "succeeded", progress: 1, message: "", error: "", result, created_at: at, started_at: at, finished_at: at };
}

/** A film served from TorBox (after Delete (Locally)). */
export const movieServed: DebridTitleFiles = { files: movieFiles.files.map((f) => ({ ...f, served: true })) };
/** The same, coming back locally. */
export const movieComingBack: DebridTitleFiles = { files: movieServed.files.map((f) => ({ ...f, bringing_back: true })) };
/** Season 1's first two episodes served from TorBox. */
export const seriesServed: DebridTitleFiles = {
  files: seriesFiles.files.map((f) => (f.season === 1 && (f.episode ?? 0) <= 2 ? { ...f, served: true } : f)),
};

export function routes(): MockRoute[] {
  return [
    { method: "POST", path: /^\/api\/v1\/debrid\/movies\/\d+\/delete-local$/, status: 202, body: { job_id: MOVIE_DELETE_JOB, existing: false } },
    { method: "POST", path: /^\/api\/v1\/debrid\/series\/\d+\/delete-local$/, status: 202, body: { job_id: SERIES_DELETE_JOB, existing: false } },
    { method: "POST", path: /^\/api\/v1\/debrid\/movies\/\d+\/bring-back$/, body: { marked: 1, job_id: MOVIE_BRING_BACK_JOB, files: movieComingBack } },
    {
      method: "POST", path: /^\/api\/v1\/debrid\/series\/\d+\/bring-back$/,
      body: { marked: 2, job_id: SERIES_BRING_BACK_JOB, files: { files: seriesServed.files.map((f) => (f.served ? { ...f, bringing_back: true } : f)) } },
    },
    { method: "GET", path: `/api/v1/jobs/${MOVIE_DELETE_JOB}`, body: job(MOVIE_DELETE_JOB, "debrid.delete_local", "movie:1", movieSummary) },
    { method: "GET", path: `/api/v1/jobs/${SERIES_DELETE_JOB}`, body: job(SERIES_DELETE_JOB, "debrid.delete_local", "series:1", seasonSummary) },
  ];
}
