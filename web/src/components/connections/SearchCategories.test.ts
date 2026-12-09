import { describe, expect, it } from "vitest";
import { categoryChoice, categoryState } from "./SearchCategories";

// An indexer's search_categories and the picker's state: a kind left out is Automatic, an
// empty list every category, a list exactly those; Choose with nothing ticked saves as
// Automatic, never as "every category".
describe("search categories", () => {
  it("reads a saved choice per kind", () => {
    const s = categoryState({ movie: [100001, 2000], series: [] });
    expect(s.mode).toEqual({ movie: "choose", series: "every", book: "auto", music: "auto" });
    expect(s.picks.movie).toEqual([100001, 2000]);
    expect(categoryState(undefined).mode.movie).toBe("auto");
  });

  it("round-trips, sorted", () => {
    expect(categoryChoice(categoryState({ movie: [100001, 2000], series: [] }))).toEqual({ movie: [2000, 100001], series: [] });
    expect(categoryChoice(categoryState(undefined))).toEqual({});
  });

  it("saves Choose with nothing ticked as Automatic, and keeps picks while on another mode", () => {
    const s = categoryState({ movie: [2000] });
    expect(categoryChoice({ ...s, picks: { ...s.picks, movie: [] } })).toEqual({});
    expect(categoryChoice({ ...s, mode: { ...s.mode, movie: "auto" } })).toEqual({});
    expect(categoryChoice({ ...s, mode: { ...s.mode, movie: "every" } })).toEqual({ movie: [] });
  });
});
