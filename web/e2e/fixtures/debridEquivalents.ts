import type { MockRoute } from "./routes";
import { statusOn } from "./debrid";
import type { DebridStatus, DebridTitleFiles, LocalDeleteSummary } from "../../src/lib/debridApi";

// Debrid (TorBox): other releases TorBox has cached for files with no recorded torrent (the
// paced search), and Delete (Locally) onto them. Admin only, and only while TorBox is on
// or paused (debrid-equivalents.spec.ts turns it on).

export const EQUIV_DELETE_JOB = 4501;

/** On, with the search for other releases part way. */
export const statusSearching: DebridStatus = {
  ...statusOn,
  equivalents: { per_hour: 30, total: 900, searched: 120, found: 40, found_files: 310, found_bytes: 3.2 * 1024 ** 4, last_at: 1_790_000_000 },
};

/** The card after the pace is set to 12 an hour. */
export const statusSlower: DebridStatus = { ...statusSearching, equivalents: { ...statusSearching.equivalents!, per_hour: 12 } };

const other = { release: "The.Cartographer.2021.2160p.WEB-DL.DDP5.1.HEVC-NEW", quality: "2160p WEB-DL", resolution: "2160p", indexer: "Prowlarr" };

/** The Cartographer: no recorded torrent, another release cached. */
export const movieOther: DebridTitleFiles = { files: [{ state: "equivalent", checked_at: 1_790_000_000, size_bytes: 9_000_000_000, other }] };

/** Harbour Lights season 1: E01 the same file, E02 and E03 another release. */
export const seriesOther: DebridTitleFiles = {
  files: [
    { season: 1, episode: 1, state: "exact", checked_at: 1_790_000_000, size_bytes: 2_000_000_000 },
    { season: 1, episode: 2, state: "equivalent", checked_at: 1_790_000_000, size_bytes: 2_000_000_000,
      other: { release: "Harbour.Lights.S01.1080p.WEB-DL-GRP", quality: "1080p WEB-DL", resolution: "1080p" } },
    { season: 1, episode: 3, state: "equivalent", checked_at: 1_790_000_000, size_bytes: 2_000_000_000,
      other: { release: "Harbour.Lights.S01.1080p.WEB-DL-GRP", quality: "1080p WEB-DL", resolution: "1080p" } },
    { season: 2, episode: 1, state: "none", checked_at: 1_790_000_000, size_bytes: 2_000_000_000 },
  ],
};

export const equivSummary: LocalDeleteSummary = {
  results: [{ label: "Main file", version_id: 0, done: true, bytes: 9_000_000_000, release: other.release }],
  moved: 1, stayed: 0, freed_bytes: 9_000_000_000,
};

export function routes(): MockRoute[] {
  return [
    { method: "PUT", path: "/api/v1/debrid/equivalents", body: statusSlower },
  ];
}
