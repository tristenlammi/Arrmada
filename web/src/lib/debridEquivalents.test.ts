import { describe, expect, it } from "vitest";
import { cacheLabel, equivalentsLine, otherReleaseName } from "./debridApi";
import { offloadable } from "../components/TorBoxActions";

describe("TorBox badges", () => {
  it("tells the same file from another release, with its quality", () => {
    expect(cacheLabel({ state: "exact" })).toBe("On TorBox (same file)");
    expect(cacheLabel({ state: "equivalent", other: { release: "Heat.1995.1080p.WEB-DL-GRP", quality: "1080p WEB-DL" } })).toBe("On TorBox (other release: 1080p WEB-DL)");
    expect(cacheLabel({ state: "equivalent" })).toBe("On TorBox (other release)");
    expect(cacheLabel({ state: "none" })).toBe("Not cached");
  });

  it("names another release with its quality", () => {
    expect(otherReleaseName({ release: "Heat.1995.2160p.WEB-DL-GRP", quality: "2160p WEB-DL" })).toBe("Heat.1995.2160p.WEB-DL-GRP (2160p WEB-DL)");
    expect(otherReleaseName({ release: "Heat.1995-GRP" })).toBe("Heat.1995-GRP");
  });
});

describe("Delete (Locally)", () => {
  it("is offered for the same file and for another release, never for a served or uncached file", () => {
    expect(offloadable({ state: "exact" })).toBe(true);
    expect(offloadable({ state: "equivalent" })).toBe(true);
    expect(offloadable({ state: "equivalent", served: true })).toBe(false);
    expect(offloadable({ state: "none" })).toBe(false);
    expect(offloadable({ state: "" })).toBe(false);
  });
});

describe("the search for other releases", () => {
  it("says how far it got and what it found", () => {
    expect(equivalentsLine({ per_hour: 30, total: 900, searched: 120, found: 40, found_files: 300, found_bytes: 3.2 * 1024 ** 4 }))
      .toBe("Other releases: searched 120 of 900 films and seasons not cached exactly; 40 have another release cached (3.2 TB).");
    expect(equivalentsLine({ per_hour: 30, total: 1, searched: 1, found: 1, found_files: 1, found_bytes: 8 * 1024 ** 3 }))
      .toBe("Other releases: searched 1 of 1 films and seasons not cached exactly; 1 has another release cached (8 GB).");
  });
});
