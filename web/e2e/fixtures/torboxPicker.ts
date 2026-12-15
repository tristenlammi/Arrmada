import type { MockRoute } from "./routes";
import { NOW } from "./clock";
import type { Job, ReleaseList } from "../../src/lib/api";
import type { PickPlan, PickSummary, PickerList } from "../../src/lib/torboxPicker";

// TorBox's manual picker: the TorBox section of Choose release. Only asked for by an admin
// while TorBox is on or paused (debrid-picker.spec.ts turns it on).

export const PICK_JOB = 4501;
const GB = 1024 ** 3;

const PACK = "Harbour.Lights.S01.1080p.WEB-DL.x264-GRP";
const MISSING = "Harbour.Lights.S01.2160p.WEB-DL.x265-FILL";
const UNCHECKED = "Harbour.Lights.S01.720p.HDTV.x264-TOR";

// A season's search: the season packs (the TorBox section asks about them by token) and an
// episode release.
export const seasonReleases: ReleaseList = {
  profile: "HD 1080p",
  searched: 1,
  releases: [
    { title: PACK, indexer: "Fixture Tracker", token: "tok-pack", size_gb: 40, seeders: 20, summary: "1080p WEB-DL · season pack", eligible: true, recommended: true },
    { title: MISSING, indexer: "Fixture Tracker", token: "tok-fill", size_gb: 60, seeders: 8, summary: "2160p WEB-DL · season pack", eligible: true, recommended: false },
    { title: UNCHECKED, indexer: "Fixture Tracker", token: "tok-tor", size_gb: 20, seeders: 3, summary: "720p HDTV · season pack", eligible: true, recommended: false },
    { title: "Harbour.Lights.S01E02.1080p.WEB-DL.x264-GRP", indexer: "Fixture Tracker", token: "tok-ep", size_gb: 2, seeders: 30, summary: "1080p WEB-DL", eligible: true, recommended: false },
  ],
};

export const seasonSection: PickerList = {
  checked: 2,
  rows: [
    {
      token: "tok-pack", title: PACK, quality: "1080p WEB-DL", size_bytes: 40 * GB, pack: "season", pack_label: "Season pack",
      coverage: { covered: 4, total: 4, label: "4/4 episodes" }, fill: 2, replace: 2, stays: 0, compare: "mixed",
      warnings: ["May lose French audio (going by the release name)", "Lower quality than 1 of your files under the profile"], amber: true, usable: true,
    },
    {
      token: "tok-fill", title: MISSING, quality: "2160p WEB-DL", size_bytes: 60 * GB, pack: "season", pack_label: "Season pack",
      fill: 2, replace: 0, stays: 0, usable: true,
    },
  ],
  unchecked: [{ token: "tok-tor", title: UNCHECKED }],
};

export const packPlan: PickPlan = {
  release: PACK, quality: "1080p WEB-DL", size_bytes: 40 * GB, pack: "season", pack_label: "Season pack",
  coverage: { covered: 4, total: 4, label: "4/4 episodes" },
  fill: [
    { label: "S01E03", rows: [{ kind: "episode", id: 103 }], file: `${PACK}/Harbour.Lights.S01E03.1080p.WEB-DL.x264-GRP.mkv`, size: 2 * GB },
    { label: "S01E04", rows: [{ kind: "episode", id: 104 }], file: `${PACK}/Harbour.Lights.S01E04.1080p.WEB-DL.x264-GRP.mkv`, size: 2 * GB },
  ],
  swap: [
    { label: "S01E01", rows: [{ kind: "episode", id: 101 }], local: "Harbour Lights - S01E01 - Pilot.mkv", local_size: 3 * GB,
      file: `${PACK}/Harbour.Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv`, file_size: 2 * GB, compare: "better", lost_langs: ["fr"] },
    { label: "S01E02", rows: [{ kind: "episode", id: 102 }], local: "Harbour Lights - S01E02 - Embers.mkv", local_size: 3 * GB,
      file: `${PACK}/Harbour.Lights.S01E02.1080p.WEB-DL.x264-GRP.mkv`, file_size: 2 * GB, compare: "lower", why: "its resolution is lower than the local file's",
      edition: "the standard cut on TorBox, the Extended cut here" },
  ],
  stay: [{ label: "S01E05", reason: "already playing from this release" }],
  freed_bytes: 6 * GB,
  keep_local: true,
  notes: ["This title is set to Keep local. Picking a TorBox release is your choice, so it still works; Keep local stays set for new downloads."],
  usable: true,
  tolerance_seconds: 120,
};

export const fillPlan: PickPlan = {
  release: MISSING, quality: "2160p WEB-DL", size_bytes: 60 * GB, pack: "season", pack_label: "Season pack",
  fill: [
    { label: "S01E03", rows: [{ kind: "episode", id: 103 }] },
    { label: "S01E04", rows: [{ kind: "episode", id: 104 }] },
  ],
  swap: [], stay: [], freed_bytes: 0, usable: true, tolerance_seconds: 120,
  notes: ["TorBox didn't list this release's files, so coverage is unknown: each file is matched by its SxxEyy once the release is added, and anything it doesn't hold stays as it is."],
};

export const pickSummary: PickSummary = {
  release: PACK,
  results: [
    { label: "S01E03", action: "linked", done: true },
    { label: "S01E04", action: "linked", done: true },
    { label: "S01E01", action: "replaced", done: true, bytes: 3 * GB, warnings: ["TorBox's copy has no French audio"] },
    { label: "S01E02", action: "replaced", done: false, reason: "TorBox's copy doesn't look like the same film or episode: 44m0s long here, 47m30s on TorBox (more than 2m0s apart)" },
  ],
  linked: 2, replaced: 1, stayed: 1, freed_bytes: 3 * GB,
};

// The film's section: one of its search's releases is cached.
export const filmSection: PickerList = {
  checked: 3,
  rows: [{
    token: "tok-2", title: "Anchor.Point.2022.1080p.WEB-DL.H264-GRP2", quality: "1080p WEB-DL", size_bytes: 5 * GB, pack: "film", pack_label: "Film",
    coverage: { covered: 1, total: 1, label: "Film" }, fill: 0, replace: 1, stays: 0, compare: "same", usable: true,
  }],
};

function job(result: unknown): Job {
  const at = new Date(NOW).toISOString();
  return { id: PICK_JOB, kind: "debrid.torbox_pick", target: "series:1", trigger: "user:1", status: "succeeded", progress: 1, message: "", error: "", result, created_at: at, started_at: at, finished_at: at };
}

export function routes(): MockRoute[] {
  return [
    { method: "GET", path: /^\/api\/v1\/series\/\d+\/releases$/, body: seasonReleases },
    { method: "POST", path: /^\/api\/v1\/debrid\/series\/\d+\/torbox-releases$/, body: seasonSection },
    { method: "POST", path: /^\/api\/v1\/debrid\/movies\/\d+\/torbox-releases$/, body: filmSection },
    { method: "POST", path: /^\/api\/v1\/debrid\/series\/\d+\/torbox-releases\/check$/, body: { checked: 1, rows: [] } },
    {
      method: "POST", path: /^\/api\/v1\/debrid\/(series|movies)\/\d+\/torbox-releases\/plan$/,
      respond: ({ body }) => ((body as { token?: string })?.token === "tok-fill" ? fillPlan : packPlan),
    },
    { method: "POST", path: /^\/api\/v1\/debrid\/(series|movies)\/\d+\/torbox-releases\/pick$/, status: 202, body: { job_id: PICK_JOB, existing: false } },
    { method: "GET", path: `/api/v1/jobs/${PICK_JOB}`, body: job(pickSummary) },
  ];
}
