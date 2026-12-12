import type { NamedJob, RunningList } from "../../src/lib/runningJobs";
import { NOW } from "./clock";

// The sidebar's running-jobs list (GET /api/v1/jobs?status=queued,running&tasks=1): a TorBox
// pick swapping a complete series file by file, a movie scan with no bar, a search waiting
// its turn, and a scheduled task that's been running ten minutes.

const iso = (ms: number) => new Date(ms).toISOString();

function job(over: Partial<NamedJob> & Pick<NamedJob, "id" | "kind" | "label">): NamedJob {
  return {
    target: "all", trigger: "user:1", status: "running", progress: 0, message: "", error: "",
    created_at: iso(NOW - 5 * 60_000), started_at: iso(NOW - 5 * 60_000), finished_at: null, ...over,
  };
}

export const PICK_JOB = 501;
export const SCAN_JOB = 502;
export const SEARCH_JOB = 503;
export const DELETE_JOB = 504;

export const pickJob = job({
  id: PICK_JOB, kind: "debrid.torbox_pick", label: "Take from TorBox", target: "movie:1", progress: 0.125,
  message: "File 41 of 327", title: "Arrival (2016)", title_path: "/movies/1", started_at: iso(NOW - 65 * 60_000),
});

export const busy: RunningList = {
  jobs: [
    pickJob,
    job({ id: SCAN_JOB, kind: "movie.scan", label: "Scan the movies folder", started_at: iso(NOW - 12_000) }),
    job({ id: SEARCH_JOB, kind: "movie.search", label: "Search for a movie", status: "queued", started_at: null, title: "Heat (1995)", title_path: "/movies/2" }),
  ],
  tasks: [{ name: "refresh-books", label: "Refresh books", started_at: iso(NOW - 10 * 60_000) }],
};

export const onePick: RunningList = { jobs: [pickJob], tasks: [] };
