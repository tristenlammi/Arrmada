import { describe, expect, it } from "vitest";
import {
  agoWords, firstPassLine, inWords, nextDueWords, outcomeWords, overviewRows, searchChain, spanWords, unitHref, unitName,
  type DebridEquivOverview, type DebridEquivSearch,
} from "./debridActivity";

const NOW = Date.parse("2026-10-09T12:00:00Z");
const nowSec = NOW / 1000;
const GB = 1024 ** 3;

function search(over: Partial<DebridEquivSearch>): DebridEquivSearch {
  return {
    media: "movie", title_id: 1, season: 0, title: "Heat", year: 1995, at: nowSec - 600, source: "library", outcome: "none",
    releases: 0, in_profile: 0, cached: 0, matched: 0, matched_files: 0, matched_bytes: 0, next_due: 0, ...over,
  };
}

const overview: DebridEquivOverview = {
  state: "on", per_hour: 30, total: 3275, searched: 58, found: 9, found_files: 31, found_bytes: 627 * GB,
  never_searched: 2880, due: 300, empty: 40, failed: 37, keep_local: 4, anime: 12, first_pass_seconds: 2880 * 120,
};

describe("the search's times", () => {
  it("says spans, ago and in, in words", () => {
    expect(spanWords(30)).toBe("under a minute");
    expect(spanWords(20 * 60)).toBe("20 minutes");
    expect(spanWords(3 * 3600)).toBe("3 hours");
    expect(spanWords(4 * 86400)).toBe("4 days");
    expect(agoWords(nowSec - 10, NOW)).toBe("just now");
    expect(agoWords(nowSec - 2 * 3600, NOW)).toBe("2 hours ago");
    expect(inWords(nowSec + 30 * 86400, NOW)).toBe("in 30 days");
    expect(inWords(nowSec - 5, NOW)).toBe("now");
  });
});

describe("a recorded search", () => {
  it("names the film or season, and links to its page", () => {
    expect(unitName(search({}))).toBe("Heat (1995)");
    expect(unitHref(search({}))).toBe("/movies/1");
    const season = search({ media: "series", title_id: 7, season: 2, title: "Harbour Lights", year: undefined });
    expect(unitName(season)).toBe("Harbour Lights · Season 2");
    expect(unitHref(season)).toBe("/series/7?season=2");
    expect(unitHref({ ...season, season: 0 })).toBe("/series/7");
    expect(unitName({ ...season, gone: true, title: "" })).toBe("A deleted show · Season 2");
    expect(unitHref({ ...season, gone: true })).toBeNull();
    expect(unitName(search({ gone: true, title: "" }))).toBe("A deleted film");
  });

  it("says what the search saw, step by step", () => {
    expect(searchChain(search({ releases: 140, in_profile: 22, cached: 9, matched: 2, matched_files: 2, matched_bytes: 31 * GB })))
      .toBe("140 releases → 22 in profile → 9 cached → 2 matched (2 files, 31 GB)");
    expect(searchChain(search({ releases: 140, in_profile: 22, cached: 0 }))).toBe("140 releases → 22 in profile → none cached");
    expect(searchChain(search({ releases: 1 }))).toBe("1 release → none in profile");
    expect(searchChain(search({ releases: 12, in_profile: 3, cached: 2 }))).toBe("12 releases → 3 in profile → 2 cached → none matched");
    expect(searchChain(search({}))).toBe("No releases found");
  });

  it("says each outcome in plain words", () => {
    expect(outcomeWords(search({ outcome: "none" }))).toBe("Nothing cached (no releases found)");
    expect(outcomeWords(search({ outcome: "failed", error: "indexer down" }))).toBe("Indexer failed — tries again tomorrow");
    expect(outcomeWords(search({ outcome: "skipped", reason: "keep_local" }))).toBe("Skipped — the title is set to Keep local");
    expect(outcomeWords(search({ outcome: "skipped", reason: "anime" }))).toMatch(/^Skipped — anime/);
    expect(outcomeWords(search({ outcome: "skipped", reason: "pace" }))).toMatch(/^Not searched/);
    expect(outcomeWords(search({ outcome: "rechecked", reason: "pace", matched_files: 2, matched_bytes: 31 * GB })))
      .toBe("Already found — checked with TorBox (2 files, 31 GB)");
    expect(outcomeWords(search({ outcome: "rechecked", reason: "dropped" }))).toBe("TorBox no longer has the release found — searches again now");
  });

  it("says when it's searched again", () => {
    expect(nextDueWords(search({ next_due: nowSec + 30 * 86400 }), NOW)).toBe("next search in 30 days");
    expect(nextDueWords(search({ next_due: nowSec + 86400, fresh: true }), NOW)).toBe("daily while new (next in 24 hours)");
    expect(nextDueWords(search({ next_due: nowSec + 86400, fresh: true, outcome: "failed" }), NOW)).toBe("next search in 24 hours");
    expect(nextDueWords(search({ next_due: -1, outcome: "found" }), NOW)).toBe("not searched again while TorBox has it (checked daily)");
    expect(nextDueWords(search({ next_due: nowSec }), NOW)).toBe("due again now");
    expect(nextDueWords(search({ next_due: 0 }), NOW)).toBe("");
  });
});

describe("the overview", () => {
  it("estimates the first pass from the never-searched count and the rate", () => {
    expect(firstPassLine(overview)).toBe("About 4 days to search everything once at 30 an hour.");
    expect(firstPassLine({ ...overview, never_searched: 0 })).toBe("Everything has been searched once. It carries on at 30 an hour as titles fall due.");
    expect(firstPassLine({ ...overview, never_searched: 0, total: 0 })).toMatch(/^Nothing to search/);
    expect(firstPassLine({ ...overview, waiting: "TorBox isn't answering; the search waits until it does." })).toBe("TorBox isn't answering; the search waits until it does.");
  });

  it("lists the numbers, skipped ones included", () => {
    const rows = Object.fromEntries(overviewRows(overview).map((r) => [r.label, r.value]));
    expect(rows.Searched).toBe("58 of 3,275 films and seasons");
    expect(rows.Found).toBe("9 (31 files, 627 GB)");
    expect(rows["Failed (retrying)"]).toBe("37");
    expect(rows["Nothing found"]).toBe("40");
    expect(rows.Skipped).toBe("4 Keep local, 12 anime");
    expect(rows.Rate).toBe("30 searches an hour");
  });
});
