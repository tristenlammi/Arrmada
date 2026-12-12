import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";
import { status } from "./fixtures/system";
import { personas, type Persona } from "./fixtures/users";
import * as debrid from "./fixtures/debrid";
import type { DebridLibrary, DebridTitleFiles } from "../src/lib/debridApi";

// Served from TorBox, told apart from local files (docs/debrid.md, "What to expect"). A
// film or episode served from TorBox is a link into the mount with no local file: it says
// "On TorBox" with a cloud in TorBox's own blue, never the green "Downloaded" of a local
// file nor the "TorBox"/"Cached" chip of a local file TorBox also has. Sizes split into on
// disk and on TorBox. None of it shows while TorBox is off, or to requesters.

async function debridOn(page: Page, persona: Persona, state: "on" | "paused" = "on") {
  await page.route("**/api/v1/status", (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas[persona]), debrid: state }) }));
}

async function answer(page: Page, path: string, body: DebridTitleFiles | DebridLibrary) {
  await page.route((u) => u.pathname === path, (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(body) }) : route.fallback());
}

test.describe("a show wholly on TorBox", () => {
  test.use({ persona: "manager" });

  test("every episode, season and the header say On TorBox, and nothing reads Downloaded", async ({ page }) => {
    await debridOn(page, "manager");
    await answer(page, "/api/v1/debrid/series/1", debrid.seriesAllServed);
    await page.goto("/series/1?season=1");
    const season = page.getByRole("region", { name: "Season 1" });
    const cards = season.getByTestId("episode-card");
    await expect(cards).toHaveCount(10);
    await expect(season.getByTestId("served-chip")).toHaveCount(10);
    await expect(season.getByTestId("served-chip").first()).toHaveAttribute("title", "Plays from TorBox; no local file.");
    await expect(season.getByTestId("served-chip").first()).toContainText("On TorBox");
    // Not the local file's words, nor the cached chip.
    await expect(season.getByText("Downloaded", { exact: true })).toHaveCount(0);
    await expect(season.getByText("TorBox", { exact: true })).toHaveCount(0);
    // The season header: served apart from cached.
    await expect(season.getByTestId("season-served-chip")).toContainText("On TorBox 10/10");
    await expect(season.getByText(/^TorBox \d+\/\d+$/)).toHaveCount(0);
    // The season cards: a season served whole is marked at a glance.
    const rail = page.getByRole("group", { name: "Seasons" });
    const s1 = rail.getByRole("button", { name: /Season 1/ });
    await expect(s1).toHaveAttribute("data-served", "all");
    await expect(s1.getByTestId("season-card-served")).toContainText("All on TorBox");
    await expect(rail.getByRole("button", { name: /Season 2/ })).toHaveAttribute("data-served", "all");
    // The header: nothing on disk, all of it on TorBox.
    const facts = page.getByTestId("series-facts");
    await expect(facts).toContainText("17/21 monitored episodes");
    await expect(facts.getByTestId("series-size-split")).toContainText("0 B on disk");
    await expect(facts.getByTestId("series-size-split")).toContainText("195.6 GB on TorBox");
  });
});

test.describe("a show partly on TorBox", () => {
  test.use({ persona: "manager" });

  test("served episodes say On TorBox, local ones Downloaded with their cached chip", async ({ page }) => {
    await debridOn(page, "manager", "paused");
    await answer(page, "/api/v1/debrid/series/1", debrid.seriesMixedServed);
    await page.goto("/series/1?season=2");
    const s2 = page.getByRole("region", { name: "Season 2" });
    await expect(s2.getByTestId("episode-card").first()).toBeVisible();
    await expect(s2.getByTestId("served-chip")).toHaveCount(0);
    await expect(s2.getByText("Downloaded", { exact: true })).toHaveCount(5);
    await expect(s2.getByText("TorBox", { exact: true })).toHaveCount(5); // cached, still on disk: as before
    await expect(s2.getByText("TorBox 5/5")).toBeVisible();
    await expect(s2.getByTestId("season-served-chip")).toHaveCount(0);

    const rail = page.getByRole("group", { name: "Seasons" });
    await expect(rail.getByRole("button", { name: /Season 1/ })).toHaveAttribute("data-served", "all");
    await expect(rail.getByRole("button", { name: /Season 2/ })).not.toHaveAttribute("data-served", /.+/);
    await expect(rail.getByRole("button", { name: /Season 2/ }).getByTestId("season-card-served")).toHaveCount(0);

    const split = page.getByTestId("series-size-split");
    await expect(split).toContainText("182.5 GB on disk");
    await expect(split).toContainText("13.0 GB on TorBox");

    await rail.getByRole("button", { name: /Season 1/ }).click();
    const s1 = page.getByRole("region", { name: "Season 1" });
    await expect(s1.getByTestId("served-chip")).toHaveCount(10);
    await expect(s1.getByText("Downloaded", { exact: true })).toHaveCount(0);
    await expect(s1.getByTestId("season-served-chip")).toContainText("On TorBox 10/10");

    // The Files tab says which seasons' files aren't on disk.
    await page.getByRole("tab", { name: "Files" }).click();
    await expect(page.getByTestId("files-served-chip")).toHaveCount(1);
    await expect(page.getByTestId("files-served-chip")).toContainText("On TorBox 10/10");
  });
});

test.describe("a film on TorBox", () => {
  test.use({ persona: "manager" });

  test("its file panel says On TorBox, not On disk", async ({ page }) => {
    await debridOn(page, "manager");
    await answer(page, "/api/v1/debrid/movies/1", debrid.movieServedFiles);
    await page.goto("/movies/1");
    const panel = page.getByTestId("file-panel");
    await expect(panel).toHaveAttribute("data-served", "true");
    await expect(panel).toContainText("On TorBox");
    await expect(panel).not.toContainText("On disk");
    await expect(panel.getByTestId("file-panel-served")).toContainText("Plays from TorBox; no local file.");
    // The header's status says it too, not Downloaded.
    await expect(page.getByTestId("movie-served-chip")).toContainText("On TorBox");
  });

  test("a film on disk still says On disk", async ({ page }) => {
    await debridOn(page, "manager");
    await page.goto("/movies/1");
    const panel = page.getByTestId("file-panel");
    await expect(panel).toContainText("On disk");
    await expect(page.getByTestId("debrid-panel")).toBeVisible();
    await expect(panel.getByTestId("file-panel-served")).toHaveCount(0);
    await expect(page.getByTestId("movie-served-chip")).toHaveCount(0);
  });
});

test.describe("the lists", () => {
  test.use({ persona: "manager" });

  test("Movies: a cloud badge, the On TorBox filter, the served total and the table's columns", async ({ page }) => {
    await debridOn(page, "manager");
    await answer(page, "/api/v1/debrid/movies", debrid.moviesServed);
    await page.goto("/movies");
    const served = page.getByTestId("debrid-served-total");
    await expect(served).toContainText("Served from TorBox: 1 film, 8.4 GB");
    // The Cartographer's poster: the cloud, not the cached badge.
    await expect(page.getByRole("img", { name: "Plays from TorBox; no local file." })).toHaveCount(1);
    await expect(page.getByRole("img", { name: /still on disk/ })).toHaveCount(1); // Lanterns, cached
    await page.getByRole("button", { name: /^On TorBox/ }).click();
    await expect(page.getByText("The Cartographer").first()).toBeVisible();
    await expect(page.getByText("Lanterns Over the Northern Sea")).toHaveCount(0);
    await page.getByRole("button", { name: /^All/ }).first().click();

    await page.getByRole("button", { name: "table", exact: true }).click();
    const row = page.getByRole("row", { name: /The Cartographer/ });
    await expect(row.getByTestId("torbox-cell")).toContainText("On TorBox 1/1");
    await expect(row.getByTestId("size-cell")).toHaveText("0 B on disk,8.4 GB on TorBox");
    const lanterns = page.getByRole("row", { name: /Lanterns/ });
    await expect(lanterns.getByTestId("torbox-cell")).toContainText("Cached 1/2");
    await expect(page.getByRole("columnheader", { name: /Size/ })).toHaveAttribute("title", /Sorting goes by the size on disk/);
  });

  test("TV: On TorBox apart from Cached, and Size sorts by what's on disk", async ({ page }) => {
    await debridOn(page, "manager");
    await answer(page, "/api/v1/debrid/series", debrid.seriesServedList);
    await page.goto("/series");
    await expect(page.getByTestId("debrid-served-total")).toContainText("Served from TorBox: 2 shows, 80.1 GB");
    await expect(page.getByRole("img", { name: "All 40 files play from TorBox; no local file." })).toHaveCount(1);
    await expect(page.getByRole("img", { name: "4 of 14 files play from TorBox; no local file." })).toHaveCount(1);

    await page.getByRole("button", { name: "table", exact: true }).click();
    const keepers = page.getByRole("row", { name: /The Lighthouse Keepers/ });
    await expect(keepers.getByTestId("torbox-cell")).toContainText("On TorBox 40/40");
    await expect(keepers.getByTestId("size-cell")).toHaveText("0 B on disk,74.5 GB on TorBox");
    const harbour = page.getByRole("row", { name: /Harbour Lights/ });
    await expect(harbour.getByTestId("torbox-cell")).toContainText("On TorBox 4 · Cached 6/14");
    await expect(harbour.getByTestId("size-cell")).toHaveText("14.0 GB on disk,5.6 GB on TorBox");
    const saltwind = page.getByRole("row", { name: /Saltwind/ });
    await expect(saltwind.getByTestId("torbox-cell")).toContainText("Cached 9/18");
    await expect(saltwind.getByTestId("torbox-cell")).not.toContainText("On TorBox");

    // Biggest on disk first: Saltwind (30 GB), Harbour Lights (14 GB), then The Lighthouse
    // Keepers (nothing on disk, last).
    const header = page.getByRole("columnheader", { name: /Size/ });
    await header.getByRole("button").click();
    await expect(header).toHaveAttribute("aria-sort", "descending");
    const titles = page.getByRole("row").filter({ hasText: /Saltwind|Harbour Lights|The Lighthouse Keepers/ });
    await expect(titles.nth(0)).toContainText("Saltwind");
    await expect(titles.nth(1)).toContainText("Harbour Lights");
    await expect(titles.nth(2)).toContainText("The Lighthouse Keepers");

    await page.getByRole("button", { name: /^On TorBox/ }).click();
    await expect(page.getByRole("row", { name: /Saltwind/ })).toHaveCount(0);
    await expect(page.getByRole("row", { name: /Harbour Lights/ })).toHaveCount(1);
  });
});

test.describe("off", () => {
  test.use({ persona: "manager" });

  test("nothing says On TorBox, even for files that were served", async ({ page, api }) => {
    await answer(page, "/api/v1/debrid/series/1", debrid.seriesAllServed);
    await answer(page, "/api/v1/debrid/movies/1", debrid.movieServedFiles);
    await page.goto("/series/1?season=1");
    await expect(page.getByRole("region", { name: "Season 1" }).getByTestId("episode-card").first()).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("served-chip")).toHaveCount(0);
    await expect(page.getByTestId("season-card-served")).toHaveCount(0);
    await expect(page.getByTestId("series-size-split")).toHaveCount(0);
    await page.goto("/movies/1");
    await expect(page.getByTestId("file-panel")).toContainText("On disk");
    await api.quiet();
    await expect(page.getByTestId("movie-served-chip")).toHaveCount(0);
    await page.goto("/movies");
    await api.quiet();
    await expect(page.getByTestId("debrid-served-total")).toHaveCount(0);
    await expect(page.getByTestId("served-badge")).toHaveCount(0);
    expect(api.calls.filter((c) => c.path.startsWith("/api/v1/debrid"))).toEqual([]);
  });
});

test.describe("a requester", () => {
  test.use({ persona: "requester" });

  test("never sees or asks about TorBox", async ({ page, api }) => {
    for (const path of ["/discover", "/requests", "/calendar"]) {
      await page.goto(path);
      await expect(page.getByRole("heading").first()).toBeVisible();
      await api.quiet();
      await expect(page.getByTestId("served-chip")).toHaveCount(0);
      await expect(page.getByTestId("served-badge")).toHaveCount(0);
    }
    expect(api.calls.filter((c) => c.path.startsWith("/api/v1/debrid"))).toEqual([]);
  });
});
