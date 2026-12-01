import { describe, expect, it } from "vitest";
import { debridActive, debridSize, titleCacheLabel, type DebridLibrary } from "../../lib/debridApi";
import { cachedTitleText, withDebrid } from "./debrid";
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
  titles: { "1": { files: 2, exact: 2, none: 0, exact_bytes: 10 }, "2": { files: 3, exact: 1, none: 2, exact_bytes: 5 }, "3": { files: 1, exact: 0, none: 1, exact_bytes: 0 } },
  exact_bytes: 15,
};

describe("withDebrid", () => {
  it("leaves the config exactly as it was while debrid is off", () => {
    expect(withDebrid(base, null)).toBe(base);
  });

  it("adds the Cached on TorBox filter and a column when on", () => {
    const c = withDebrid(base, lib);
    const f = c.filters.find((x) => x.key === "torbox");
    expect(f?.label).toBe("Cached on TorBox");
    const item = (id: number) => ({ id, title: `t${id}` });
    expect([1, 2, 3, 4].filter((id) => f?.match?.(item(id)))).toEqual([1, 2]);
    expect(c.columns.map((x) => x.key)).toEqual(["torbox"]);
    expect(base.filters).toHaveLength(1); // the base config isn't changed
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
});
