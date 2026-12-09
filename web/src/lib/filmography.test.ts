import { describe, expect, it } from "vitest";
import { sortByDate } from "./filmography";

describe("sortByDate", () => {
  it("puts the newest first, year-only between dated, undated last in server order", () => {
    const rows = [
      { id: 1, year: 0 },
      { id: 2, year: 2019, release_date: "2019-05-01" },
      { id: 3, year: 2023, release_date: "2023-03-03" },
      { id: 4, year: 0 },
      { id: 5, year: 2021 },
      { id: 6, year: 2023, release_date: "2023-11-20" },
    ];
    expect(sortByDate(rows).map((r) => r.id)).toEqual([6, 3, 5, 2, 1, 4]);
    expect(rows[0].id).toBe(1); // the input is left alone
  });
});
