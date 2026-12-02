import { describe, expect, it } from "vitest";
import { bulkOffloadPlan, debridActive, debridSize, equivSearchLine, fullyCached, partlyCached, titleCacheLabel, type DebridLibrary } from "../../lib/debridApi";
import { cachedTitleText, withDebrid } from "./debrid";
import { bulkPlanLines, bulkResultLine } from "./DebridBulkDelete";
import type { LibraryConfig, LibraryItem } from "./types";

const base: LibraryConfig<LibraryItem> = {
  noun: { one: "movie", many: "movies" },
  storageKey: "movies",
  detailPath: (m) => `/movies/${m.id}`,
  filters: [{ key: "all", label: "All" }],
  searchText: (m) => m.title,
  compare: (a, b) => a.title.localeCompare(b.title),
  columns: [],
  tableMinWidth: 1000,
  card: { meta: () => "", status: () => ({ label: "", color: "" }) },
  sorts: [{ key: "title", label: "Title" }],
};

const lib: DebridLibrary = {
  titles: {
    // Every file on TorBox: one exactly, one another release.
    "1": { files: 2, exact: 1, none: 0, exact_bytes: 10, equivalent: 1, cached: 2, offload: 2, offload_bytes: 30 },
    // One of three.
    "2": { files: 3, exact: 1, none: 2, exact_bytes: 5, cached: 1, offload: 1, offload_bytes: 5 },
    // Nothing.
    "3": { files: 1, exact: 0, none: 1, exact_bytes: 0, cached: 0, offload: 0, offload_bytes: 0 },
    // Served from TorBox already: fully cached, nothing left to delete locally.
    "5": { files: 1, exact: 1, none: 0, exact_bytes: 7, served: 1, cached: 1, offload: 0, offload_bytes: 0 },
  },
  exact_bytes: 22,
};

const item = (id: number) => ({ id, title: `t${id}` });

describe("withDebrid", () => {
  it("leaves the config exactly as it was while debrid is off", () => {
    expect(withDebrid(base, null)).toBe(base);
  });

  it("adds the fully and partly cached filters and a column when on", () => {
    const c = withDebrid(base, lib);
    const full = c.filters.find((x) => x.key === "torbox");
    const part = c.filters.find((x) => x.key === "torbox-partly");
    expect(full?.label).toBe("Fully cached on TorBox");
    expect(part?.label).toBe("Partly cached on TorBox");
    expect([1, 2, 3, 4, 5].filter((id) => full?.match?.(item(id)))).toEqual([1, 5]);
    expect([1, 2, 3, 4, 5].filter((id) => part?.match?.(item(id)))).toEqual([2]);
    expect(c.columns.map((x) => x.key)).toEqual(["torbox"]);
    expect(base.filters).toHaveLength(1); // the base config isn't changed
  });

  it("reads an older answer without the new counts by its exact files", () => {
    const old = { files: 2, exact: 2, none: 0, exact_bytes: 4 };
    expect(fullyCached(old)).toBe(true);
    expect(partlyCached({ files: 2, exact: 1, none: 1, exact_bytes: 4 })).toBe(true);
  });
});

describe("labels", () => {
  it("says what a title has cached", () => {
    expect(titleCacheLabel(lib.titles["1"])).toBe("all");
    expect(titleCacheLabel(lib.titles["2"])).toBe("some");
    expect(titleCacheLabel(lib.titles["3"])).toBe("");
    expect(titleCacheLabel(undefined)).toBe("");
    expect(cachedTitleText(lib.titles["1"])).toBe("All 2 files cached on TorBox");
    expect(cachedTitleText({ files: 1, exact: 1, none: 0, exact_bytes: 1 })).toBe("Cached on TorBox");
    expect(cachedTitleText(lib.titles["2"])).toBe("1 of 3 files cached on TorBox");
  });

  it("reads the switch and sizes", () => {
    expect(debridActive("on")).toBe(true);
    expect(debridActive("paused")).toBe(true);
    expect(debridActive("off")).toBe(false);
    expect(debridActive(undefined)).toBe(false);
    expect(debridSize(2.5 * 1024 ** 4)).toBe("2.5 TB");
    expect(debridSize(39_000_000_000)).toBe("36 GB");
  });

  it("says what a check's search found", () => {
    expect(equivSearchLine({ releases: 140, eligible: 22, cached: 9, matched: 2, seasons_searched: 12, seasons_total: 31 }, "series"))
      .toBe("Searched 12 of 31 seasons: 140 releases, 22 season packs within your profile, 9 cached on TorBox, 2 matched your files.");
    expect(equivSearchLine({ releases: 35, eligible: 6, cached: 2, matched: 1 }, "movie"))
      .toBe("Searched: 35 releases, 6 within your profile, 2 cached on TorBox, 1 matched.");
  });
});

describe("bulk Delete (Locally)", () => {
  it("counts what goes, what stays and what's skipped", () => {
    const plan = bulkOffloadPlan(lib, [1, 2, 3, 4, 5]);
    expect(plan).toEqual({ titles: 2, files: 3, bytes: 35, partly: 1, skipped: 3 });
    expect(bulkPlanLines(plan, { one: "film", many: "films" })).toEqual([
      "3 files of 2 films go to TorBox, freeing 35 B.",
      "1 film is only partly cached: its other files stay on disk.",
      "3 films have nothing cached on TorBox and are skipped.",
    ]);
  });

  it("sums up the run", () => {
    expect(bulkResultLine({ titles: [], moved: 3, stayed: 1, skipped: 2, freed_bytes: 12 * 1024 ** 3 }))
      .toBe("3 files deleted locally (12 GB freed) · 1 stayed local · 2 titles skipped.");
    expect(bulkResultLine({ titles: [], moved: 0, stayed: 0, skipped: 1, freed_bytes: 0, stopped: "TorBox isn't on" }))
      .toBe("0 files deleted locally (0 B freed) · 1 title skipped. Stopped: TorBox isn't on.");
  });
});
