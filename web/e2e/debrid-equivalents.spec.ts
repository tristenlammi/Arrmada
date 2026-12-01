import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";
import { status } from "./fixtures/system";
import { personas } from "./fixtures/users";
import { NOW } from "./fixtures/clock";
import { MOVIE_DELETE_JOB } from "./fixtures/debridOffload";
import * as eq from "./fixtures/debridEquivalents";
import type { DebridStatus, DebridTitleFiles } from "../src/lib/debridApi";

// Debrid (TorBox), docs/roadmap/DEBRID.md "As built (equivalents)": the paced search for
// another cached release of files with no recorded torrent, shown and paced on the Debrid
// card; badges that tell the same file from another release; and Delete (Locally) onto
// another release, whose question names the release and says the file is replaced by it.

async function on(page: Page, card: DebridStatus = eq.statusSearching) {
  await page.route("**/api/v1/status", (route) =>
    route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas.admin), debrid: card.state }) }));
  await page.route("**/api/v1/debrid", (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(card) }) : route.fallback());
}

async function titleFiles(page: Page, kind: "movies" | "series", files: DebridTitleFiles) {
  await page.route((u) => u.pathname === `/api/v1/debrid/${kind}/1`, (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(files) }) : route.fallback());
}

test.describe("admin, TorBox on", () => {
  test.use({ persona: "admin" });

  test("the card shows the search for other releases, and its pace can be set", async ({ page, api }) => {
    await on(page);
    await page.goto("/settings/connections#debrid");
    const c = page.locator("#debrid");
    await expect(c.getByTestId("debrid-equivalents")).toContainText("searched 120 of 900 films and seasons not cached exactly; 40 have another release cached (3.2 TB).");
    await expect(c).not.toContainText("can't be checked");
    await expect(c).toContainText("the search below looks for another release of them");
    const rate = c.getByLabel("Searches an hour");
    await expect(rate).toHaveValue("30");
    const save = c.getByRole("button", { name: "Save", exact: true });
    await expect(save).toBeDisabled();
    await rate.fill("0");
    await expect(save).toBeDisabled();
    await rate.fill("12");
    await save.click();
    await expect.poll(() => api.callsTo("PUT", "/api/v1/debrid/equivalents")[0]?.body).toEqual({ per_hour: 12 });
    await expect(rate).toHaveValue("12");
  });

  test("a film with another release cached says so, and Delete (Locally) names the release it's replaced by", async ({ page, api }) => {
    await on(page);
    await titleFiles(page, "movies", eq.movieOther);
    const at = new Date(NOW).toISOString();
    await page.route(`**/api/v1/jobs/${MOVIE_DELETE_JOB}`, (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({
      id: MOVIE_DELETE_JOB, kind: "debrid.delete_local", target: "movie:1", trigger: "user:1", status: "succeeded", progress: 1, message: "", error: "",
      result: eq.equivSummary, created_at: at, started_at: at, finished_at: at,
    }) }));
    await page.goto("/movies/1");
    const panel = page.getByTestId("debrid-panel");
    await expect(panel.getByTestId("debrid-file-state")).toHaveText("On TorBox (other release: 2160p WEB-DL)");
    await expect(panel.getByTestId("debrid-similar")).toContainText("1 file has another release cached on TorBox.");
    await page.getByTestId("delete-locally").first().click();
    const dialog = page.getByRole("dialog");
    const other = dialog.getByTestId("delete-locally-other");
    await expect(other).toContainText("TorBox doesn't have this exact file. It's replaced by a different release:");
    await expect(other).toContainText("The.Cartographer.2021.2160p.WEB-DL.DDP5.1.HEVC-NEW (2160p WEB-DL)");
    await expect(other).toContainText("at least as good as your file");
    await expect(dialog).toContainText("These files will be deleted from disk.");
    await dialog.getByRole("button", { name: "Delete (Locally)" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/movies/1/delete-local")[0]?.body).toEqual({ version_ids: [0] });
    await expect(page.getByTestId("offload-results").first()).toContainText("Deleted locally (now The.Cartographer.2021.2160p.WEB-DL.DDP5.1.HEVC-NEW)");
  });

  test("a season's Delete (Locally) takes both kinds, and lists the files replaced by another release", async ({ page, api }) => {
    await on(page);
    await titleFiles(page, "series", eq.seriesOther);
    await page.goto("/series/1?season=1");
    const season = page.getByRole("region", { name: "Season 1" });
    await expect(page.getByText("TorBox 3/3").first()).toBeVisible();
    await season.getByTestId("season-delete-locally").click();
    const dialog = page.getByRole("dialog");
    await expect(dialog).toContainText("Delete 3 files of Season 1 locally?");
    const other = dialog.getByTestId("delete-locally-other");
    await expect(other).toContainText("2 of these files aren't on TorBox exactly. They're replaced by a different release:");
    await expect(other).toContainText("S01E02: Harbour.Lights.S01.1080p.WEB-DL-GRP (1080p WEB-DL)");
    await expect(other).toContainText("S01E03: Harbour.Lights.S01.1080p.WEB-DL-GRP (1080p WEB-DL)");
    await dialog.getByRole("button", { name: "Delete (Locally)" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/delete-local")[0]?.body).toEqual({ season: 1 });
  });

  test("an episode with another release cached has its chip and Delete (Locally) in its menu", async ({ page, api }) => {
    await on(page);
    await titleFiles(page, "series", eq.seriesOther);
    await page.goto("/series/1?season=1");
    await expect(page.getByText("TorBox (other)").first()).toBeVisible();
    await page.getByRole("button", { name: "Actions for S01E02" }).click();
    await page.getByRole("menuitem", { name: "Delete (Locally)…" }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByTestId("delete-locally-other")).toContainText("Harbour.Lights.S01.1080p.WEB-DL-GRP (1080p WEB-DL)");
    await dialog.getByRole("button", { name: "Delete (Locally)" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/delete-local")[0]?.body).toEqual({ season: 1, episode: 2 });
  });
});

test.describe("admin, TorBox on, the pace", () => {
  test.use({ persona: "admin" });

  test("a check that comes too soon after another says when the search for other releases can run", async ({ page }) => {
    await on(page);
    const note = "The search for other releases ran for a title 2m0s ago, to spare your indexers; it can run again in 4m0s.";
    await page.route((u) => u.pathname === "/api/v1/debrid/movies/1/check", (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...eq.movieOther, equivalents_note: note }) }));
    await page.goto("/movies/1");
    await page.getByTestId("debrid-panel").getByRole("button", { name: "Check TorBox" }).click();
    await expect(page.getByTestId("debrid-equiv-note")).toHaveText(note);
  });
});

test.describe("off (the default)", () => {
  test.use({ persona: "admin" });

  test("the card shows no search and sets no pace", async ({ page, api }) => {
    await page.goto("/settings/connections#debrid");
    await expect(page.locator("#debrid")).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("debrid-equivalents")).toHaveCount(0);
    await expect(page.getByLabel("Searches an hour")).toHaveCount(0);
    expect(api.calls.filter((c) => c.path.includes("/debrid/equivalents"))).toEqual([]);
  });
});
