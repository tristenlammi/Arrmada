import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";
import { status } from "./fixtures/system";
import { personas, type Persona } from "./fixtures/users";
import { movieServed, seriesServed } from "./fixtures/debridOffload";
import type { DebridTitleFiles } from "../src/lib/debridApi";

// Debrid (TorBox), docs/roadmap/DEBRID.md Phase 4: Delete (Locally) and Bring back
// locally. Admin only and hidden while TorBox is off; Delete (Locally) only while it's on
// (not paused), only for files TorBox has cached exactly, always asked first, with the
// outcome shown file by file.

async function debridState(page: Page, persona: Persona, state: "on" | "paused") {
  await page.route("**/api/v1/status", (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas[persona]), debrid: state }) }));
}

async function titleFiles(page: Page, kind: "movies" | "series", files: DebridTitleFiles) {
  await page.route((u) => u.pathname === `/api/v1/debrid/${kind}/1`, (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(files) }) : route.fallback());
}

const offloadCalls = (path: string) => /\/(delete-local|bring-back)$/.test(path);

test.describe("off (the default)", () => {
  test.use({ persona: "admin" });

  test("no Delete (Locally) or Bring back anywhere, and nothing asks", async ({ page, api }) => {
    await page.goto("/movies/1");
    await expect(page.getByRole("heading", { name: "The Cartographer" }).first()).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("delete-locally")).toHaveCount(0);
    await expect(page.getByTestId("bring-back")).toHaveCount(0);
    // The file's buttons are exactly main's: nothing added, not even an empty wrapper.
    const column = page.getByRole("button", { name: "Delete file" }).first().locator("xpath=..");
    await expect(column.locator("xpath=./*")).toHaveCount(2);

    await page.goto("/series/1?season=1");
    await expect(page.getByRole("region", { name: "Season 1" })).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("season-delete-locally")).toHaveCount(0);
    await page.getByRole("button", { name: "Actions for S01E01" }).click();
    await expect(page.getByRole("menuitem", { name: /Delete \(Locally\)/ })).toHaveCount(0);
    await expect(page.getByRole("menuitem", { name: "Bring back locally" })).toHaveCount(0);
    expect(api.calls.filter((c) => offloadCalls(c.path))).toEqual([]);
  });
});

test.describe("on, not an admin", () => {
  test.use({ persona: "manager" });

  test("a manager sees the TorBox panel but no Delete (Locally)", async ({ page, api }) => {
    await debridState(page, "manager", "on");
    await page.goto("/movies/1");
    await expect(page.getByTestId("debrid-panel")).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("delete-locally")).toHaveCount(0);
  });
});

test.describe("on, admin", () => {
  test.use({ persona: "admin" });

  test("Delete (Locally) sits next to Delete file, says plainly what happens, and reports the file", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    await page.goto("/movies/1");
    const btn = page.getByTestId("delete-locally").first();
    await expect(btn).toBeVisible();
    await btn.click();
    const dialog = page.getByRole("dialog");
    await expect(dialog).toContainText("These files will be deleted from disk.");
    await expect(dialog).toContainText("plays from TorBox from now on");
    await expect(dialog).toContainText("Frees 8 GB.");
    await dialog.getByRole("button", { name: "Delete (Locally)" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/movies/1/delete-local")[0]?.body).toEqual({ version_ids: [0] });
    const results = page.getByTestId("offload-results").first();
    await expect(results).toContainText("1 file deleted locally (8 GB freed).");
    await expect(results).toContainText("Main file");
  });

  test("cancelling asks nothing", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    await page.goto("/movies/1");
    await page.getByTestId("delete-locally").first().click();
    await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click();
    await api.quiet();
    expect(api.calls.filter((c) => offloadCalls(c.path))).toEqual([]);
  });

  test("a film served from TorBox can be brought back locally", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    await titleFiles(page, "movies", movieServed);
    await page.goto("/movies/1");
    await expect(page.getByTestId("delete-locally")).toHaveCount(0);
    await page.getByTestId("bring-back").first().click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/movies/1/bring-back")[0]?.body).toEqual({ version_ids: [0] });
    await expect(page.getByText("Coming back locally").first()).toBeVisible();
    await expect(page.getByTestId("bring-back")).toHaveCount(0);
  });

  test("a season runs file by file, and each episode's outcome is shown", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    await page.goto("/series/1?season=1");
    const season = page.getByRole("region", { name: "Season 1" });
    await season.getByTestId("season-delete-locally").click();
    const dialog = page.getByRole("dialog");
    await expect(dialog).toContainText("Delete 2 files of Season 1 locally?");
    await dialog.getByRole("button", { name: "Delete (Locally)" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/delete-local")[0]?.body).toEqual({ season: 1 });
    const results = season.getByTestId("offload-results");
    await expect(results).toContainText("1 file deleted locally");
    await expect(results).toContainText("1 stayed local.");
    await expect(results).toContainText("S01E02");
    await expect(results).toContainText("Stayed local: TorBox's copy doesn't play like the local file");
  });

  test("an episode's menu has Delete (Locally) next to Delete file", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    await page.goto("/series/1?season=1");
    await page.getByRole("button", { name: "Actions for S01E01" }).click();
    const items = page.getByRole("menu", { name: "Actions for S01E01" }).getByRole("menuitem");
    await expect(items.filter({ hasText: "Delete file…" })).toHaveCount(1);
    await page.getByRole("menuitem", { name: "Delete (Locally)…" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Delete (Locally)" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/delete-local")[0]?.body).toEqual({ season: 1, episode: 1 });
  });

  test("episodes served from TorBox can be brought back, a season at a time", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    await titleFiles(page, "series", seriesServed);
    await page.goto("/series/1?season=1");
    const season = page.getByRole("region", { name: "Season 1" });
    await season.getByTestId("season-bring-back").click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/bring-back")[0]?.body).toEqual({ season: 1 });
    await expect(page.getByTestId("debrid-coming-back")).toContainText("Coming back locally: 2 files.");
  });
});

test.describe("paused, admin", () => {
  test.use({ persona: "admin" });

  test("no new Delete (Locally); bringing files back still works", async ({ page, api }) => {
    await debridState(page, "admin", "paused");
    await titleFiles(page, "movies", { files: [...movieServed.files, { version_id: 9, label: "4K", state: "exact", size_bytes: 1 }] });
    await page.goto("/movies/1");
    await expect(page.getByTestId("bring-back").first()).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("delete-locally")).toHaveCount(0);
  });
});
