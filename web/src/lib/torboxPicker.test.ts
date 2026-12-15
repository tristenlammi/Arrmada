import { describe, expect, it } from "vitest";
import { normalizeList, normalizePlan, normalizeSummary, pickSummaryLine, planLine, planRows, rowCounts, toleranceWords, type PickPlan, type PickSummary, type PickerList, type PickerRow } from "./torboxPicker";

const GB = 1024 ** 3;

function plan(over: Partial<PickPlan> = {}): PickPlan {
  return {
    release: "Show.S01.1080p.WEB-DL.x264-GRP", quality: "1080p WEB-DL", size_bytes: 40 * GB, pack: "season", pack_label: "Season pack",
    fill: [], swap: [], stay: [], freed_bytes: 0, usable: true, tolerance_seconds: 120, ...over,
  };
}

describe("TorBox's manual picker", () => {
  it("says what a pick does, in one line", () => {
    const p = plan({
      fill: [{ label: "S01E03", rows: [{ kind: "episode", id: 3 }] }],
      swap: [
        { label: "S01E01", rows: [{ kind: "episode", id: 1 }], local: "a.mkv", local_size: 2 * GB, compare: "better" },
        { label: "S01E02", rows: [{ kind: "episode", id: 2 }, { kind: "episode", id: 9 }], local: "b.mkv", local_size: 2 * GB, compare: "lower" },
      ],
      stay: [{ label: "S01E04", reason: "already served from TorBox" }],
      freed_bytes: 4 * GB,
    });
    expect(planLine(p)).toBe("Fills 1 missing · replaces 2 local files (frees 4 GB) · 1 stays as it is");
    expect(planLine(plan())).toBe("Nothing to do");
    // The pick confirms exactly the rows the dialog showed: the fills and the swaps (a double
    // episode's both), never a file that stays.
    expect(planRows(p)).toEqual([{ kind: "episode", id: 3 }, { kind: "episode", id: 1 }, { kind: "episode", id: 2 }, { kind: "episode", id: 9 }]);
  });

  it("switches what plays from another TorBox release", () => {
    const p = plan({ switch: [{ label: "S01E01", rows: [{ kind: "episode", id: 1 }], from: "Show.S01.720p", compare: "better" }] });
    expect(planLine(p)).toBe("Switches 1 to this TorBox release");
    expect(planRows(p)).toEqual([{ kind: "episode", id: 1 }]);
    expect(rowCounts({ fill: 0, replace: 0, switch: 8, stays: 0 } as PickerRow)).toBe("switches 8");
    expect(pickSummaryLine({ release: "x", results: [], linked: 0, switched: 8, replaced: 0, stayed: 0, freed_bytes: 0 })).toBe("8 switched to this release.");
  });

  it("sums up a finished pick", () => {
    expect(pickSummaryLine({ release: "x", results: [], linked: 2, replaced: 21, stayed: 2, freed_bytes: 48 * GB }))
      .toBe("2 linked from TorBox, 21 replaced (48 GB freed), 2 stayed as they were.");
    expect(pickSummaryLine({ release: "x", results: [], linked: 0, replaced: 0, stayed: 1, freed_bytes: 0 })).toBe("1 stayed as it was.");
    expect(pickSummaryLine({ release: "x", results: [], linked: 0, replaced: 0, stayed: 0, freed_bytes: 0 })).toBe("Nothing was taken from TorBox.");
  });

  it("counts a row and words the running-time gate", () => {
    const row = { fill: 2, replace: 21, stays: 1 } as PickerRow;
    expect(rowCounts(row)).toBe("fills 2 · replaces 21 · 1 stays");
    expect(toleranceWords(120)).toBe("2 minutes");
    expect(toleranceWords(60)).toBe("1 minute");
    expect(toleranceWords(90)).toBe("90 seconds");
  });
});

// A server that sends null for an empty list (nothing cached, nothing to fill) must not
// crash the picker: every list reads as empty.
describe("the picker's answers with null lists", () => {
  it("reads a null list as empty", () => {
    const l = normalizeList({ rows: null, checked: 3 } as unknown as PickerList);
    expect(l.rows).toEqual([]);
    expect(l.unchecked).toEqual([]);
    expect(l.checked).toBe(3);
    const p = normalizePlan({ fill: null, swap: null, stay: null, usable: true } as unknown as PickPlan);
    expect(p.fill).toEqual([]);
    expect(p.swap).toEqual([]);
    expect(p.stay).toEqual([]);
    expect(planRows(p)).toEqual([]);
    expect(normalizeSummary({ results: null } as unknown as PickSummary)?.results).toEqual([]);
    expect(normalizeSummary(null)).toBeNull();
  });
});
