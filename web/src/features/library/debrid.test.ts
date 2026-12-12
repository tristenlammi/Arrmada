import { describe, expect, it } from "vitest";
import { bulkOffloadPlan, debridActive, debridSize, equivSearchLine, fullyCached, partlyCached, titleCacheLabel, type DebridLibrary } from "../../lib/debridApi";
import { cachedTitleText, servedTitleText, withDebrid } from "./debrid";
import { cachedLocalFiles, onTorBox, sizeOnDisk, storedSize } from "../../lib/debridApi";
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
    "5": { files: 1, exact: 1, none: 0, exact_bytes: 7, served: 1, cached: 1, offload: 0, offload_bytes: 0, served_bytes: 7 },
    // A show partly served: 20 served, 40 cached and still on disk, of 472.
    "6": { files: 472, exact: 60, none: 412, exact_bytes: 70, served: 20, cached: 60, offload: 40, offload_bytes: 50, served_bytes: 20 },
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
    const served = c.filters.find((x) => x.key === "torbox-served");
    expect(served?.label).toBe("On TorBox");
    // Fully and partly cached count served files as on TorBox too; On TorBox is served only.
    expect([1, 2, 3, 4, 5, 6].filter((id) => full?.match?.(item(id)))).toEqual([1, 5]);
    expect([1, 2, 3, 4, 5, 6].filter((id) => part?.match?.(item(id)))).toEqual([2, 6]);
    expect([1, 2, 3, 4, 5, 6].filter((id) => served?.match?.(item(id)))).toEqual([5, 6]);
    expect(c.columns.map((x) => x.key)).toEqual(["torbox"]);
    expect(base.filters).toHaveLength(1); // the base config isn't changed
  });

  it("reads an older answer without the new counts by its exact files", () => {
    const old = { files: 2, exact: 2, none: 0, exact_bytes: 4 };
    expect(fullyCached(old)).toBe(true);
    expect(partlyCached({ files: 2, exact: 1, none: 1, exact_bytes: 4 })).toBe(true);
  });
});

describe("size on disk", () => {
  const sized = (size: number) => ({ id: 6, title: "t6", size });
  const sizeCol = { key: "size", label: "Size", sort: (m: LibraryItem & { size?: number }) => m.size || undefined, cell: () => null };
  const withSize = { ...base, columns: [sizeCol], sorts: [...base.sorts, { key: "size", label: "Size", dir: "desc" as const, value: (m: LibraryItem & { size?: number }) => m.size || undefined }] } as LibraryConfig<LibraryItem>;

  it("subtracts what plays from TorBox, and sorts by it", () => {
    expect(sizeOnDisk(100, lib.titles["6"])).toBe(80);
    expect(sizeOnDisk(5, lib.titles["5"])).toBe(0); // never below nothing
    expect(sizeOnDisk(100, undefined)).toBe(100);
    const c = withDebrid(withSize, lib);
    const col = c.columns.find((x) => x.key === "size");
    expect(col?.title).toMatch(/size on disk/i);
    expect(col?.sort?.(sized(100) as LibraryItem)).toBe(80);
    const so = c.sorts.find((x) => x.key === "size");
    expect(so?.label).toBe("Size on disk");
    expect(so?.value?.(sized(100) as LibraryItem)).toBe(80);
    // A title wholly on TorBox has nothing on disk: it sorts with the empty ones (last).
    expect(c.columns.find((x) => x.key === "size")?.sort?.({ id: 5, title: "t5", size: 7 } as LibraryItem)).toBeUndefined();
  });

  it("sizes beside on disk and on TorBox", () => {
    expect(storedSize(0)).toBe("0 B");
    expect(storedSize(923.82 * 1024 ** 3)).toBe("923.8 GB");
    expect(storedSize(1.5 * 1024 ** 4)).toBe("1.5 TB");
    expect(storedSize(300 * 1024 ** 2)).toBe("300 MB");
  });
});

describe("labels", () => {
  it("says what a title has cached", () => {
    expect(titleCacheLabel(lib.titles["1"])).toBe("all");
    expect(titleCacheLabel(lib.titles["2"])).toBe("some");
    expect(titleCacheLabel(lib.titles["3"])).toBe("");
    expect(titleCacheLabel(undefined)).toBe("");
    expect(cachedTitleText(lib.titles["1"])).toBe("All 2 files cached on TorBox, still on disk");
    expect(cachedTitleText({ files: 1, exact: 1, none: 0, exact_bytes: 1 })).toBe("Cached on TorBox, still on disk");
    expect(cachedTitleText(lib.titles["2"])).toBe("1 of 3 files cached on TorBox, still on disk");
    // Served files are said apart: they aren't "cached, still on disk".
    expect(cachedTitleText(lib.titles["5"])).toBe("");
    expect(servedTitleText(lib.titles["5"])).toBe("Plays from TorBox; no local file.");
    expect(cachedTitleText(lib.titles["6"])).toBe("40 of 472 files cached on TorBox, still on disk");
    expect(servedTitleText(lib.titles["6"])).toBe("20 of 472 files play from TorBox; no local file.");
    expect(servedTitleText({ files: 327, exact: 327, none: 0, exact_bytes: 1, served: 327, cached: 327 })).toBe("All 327 files play from TorBox; no local file.");
    expect(cachedLocalFiles(lib.titles["6"])).toBe(40);
    expect(onTorBox(lib.titles["1"])).toBe(false);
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
