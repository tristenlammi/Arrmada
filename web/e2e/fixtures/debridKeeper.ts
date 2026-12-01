import type { MockRoute } from "./routes";
import { statusOn } from "./debrid";
import type { DebridStatus } from "../../src/lib/debridApi";

// Debrid (TorBox), Phase 5: the keeper's report and turning off with files served from
// TorBox. Admin only, on the Debrid card, and only while TorBox is on or paused
// (debrid-keeper.spec.ts turns it on).

/** On, with 3 files served from TorBox, a keeper run that added two back, and one item it can't. */
export const statusServed: DebridStatus = {
  ...statusOn,
  served: 3,
  keeper: { at: 1_790_000_000, items: 4, missing: 3, readded: 2, found: 0, lost: 1, waiting: 0, readded_total: 5 },
  unavailable: [{ torrent_id: "321", name: "Tears.of.Steel.2012.1080p", files: 1, reason: "TorBox no longer has it cached", since: 1_790_000_000 }],
};

/** Turning off by bringing files back: 1 of 3 back, 1 not monitored. */
export const statusBringingBack: DebridStatus = {
  ...statusServed,
  state: "paused",
  turn_off: { mode: "bring_back", started_at: 1_790_000_000, total: 3, left: 2, not_searched: 1 },
};

/** Turning off by dropping: 2 TorBox items still being removed. */
export const statusDropping: DebridStatus = {
  ...statusServed,
  state: "paused",
  served: 1,
  turn_off: { mode: "drop", started_at: 1_790_000_000, total: 3, left: 1, items: 2 },
};

/** Dropping, with one file that keeps failing and one unfinished Delete (Locally) that can be forgotten. */
export const statusStuck: DebridStatus = {
  ...statusDropping,
  turn_off: { ...statusDropping.turn_off!, stuck: [{ path: "/media/movies/Sintel (2010)/Sintel (2010).mkv", error: "Arrmada isn't allowed to change this file or its folder (check the folder's permissions)" }] },
  unfinished_deletes: [{ path: "/media/movies/Heat (1995)/Heat (1995).mkv", error: "the original file can't be found beside its path, and another file is at the path; nothing was changed", forgettable: true }],
};

export function routes(): MockRoute[] {
  return [
    { method: "POST", path: "/api/v1/debrid/turn-off", body: statusBringingBack },
    { method: "POST", path: "/api/v1/debrid/unfinished-deletes/forget", body: statusDropping },
  ];
}
