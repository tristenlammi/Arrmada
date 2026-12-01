import { describe, expect, it } from "vitest";
import { offloadSummaryLine } from "./debridApi";

describe("offloadSummaryLine", () => {
  it("says what moved, what it freed and what stayed", () => {
    expect(offloadSummaryLine({ results: [], moved: 2, stayed: 1, freed_bytes: 3 * 1024 ** 3 })).toBe("2 files deleted locally (3 GB freed). 1 stayed local.");
    expect(offloadSummaryLine({ results: [], moved: 1, stayed: 0, freed_bytes: 1024 ** 3 })).toBe("1 file deleted locally (1 GB freed).");
    expect(offloadSummaryLine({ results: [], moved: 0, stayed: 0, freed_bytes: 0 })).toBe("Nothing to delete locally.");
  });
});
