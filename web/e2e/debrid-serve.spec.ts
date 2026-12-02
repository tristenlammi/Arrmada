import { test, expect } from "./mockApi";
import { dashboard } from "./fixtures/media";
import * as debrid from "./fixtures/debrid";
import { personas } from "./fixtures/users";
import { status } from "./fixtures/system";

// Debrid serving (Phase 2): the mount login on the Debrid card, fetched only when asked
// for, and the dashboard's "served from TorBox" line, which is never local disk space.

test.describe("admin, on", () => {
  test.use({ persona: "admin" });

  test("the card shows the rclone mount login only when asked", async ({ page, api }) => {
    await debrid.mockDebridOn(page, personas.admin);
    await page.goto("/settings/connections#debrid");
    const card = page.locator("#debrid");
    await expect(card.getByRole("radio", { name: "On" })).toHaveAttribute("aria-checked", "true");
    await api.quiet();
    expect(api.callsTo("GET", "/api/v1/debrid/mount")).toEqual([]);
    await expect(card.getByText(debrid.mount.password)).toHaveCount(0);

    await card.getByRole("button", { name: "Show mount login" }).click();
    const login = card.getByRole("definition").filter({ hasText: debrid.mount.password });
    await expect(login).toBeVisible();
    await expect(card.getByText(/\/dav\/debrid\/$/)).toBeVisible();
    await expect(card.getByText("/mnt/debrid/torbox")).toBeVisible();
  });
});

test.describe("dashboard", () => {
  test.use({ persona: "admin" });

  test("what's served from TorBox is its own line, not disk space", async ({ page }) => {
    await page.route("**/api/v1/dashboard", (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...dashboard, debrid: { files: 3, bytes: 2.5 * 1024 ** 4 } }) }));
    await page.goto("/");
    await expect(page.getByText("Served from TorBox: 2.5 TB (3 files)")).toBeVisible();
  });

  test("off, the dashboard says nothing about TorBox", async ({ page, api }) => {
    await page.goto("/");
    await expect(page.getByText("Storage").first()).toBeVisible();
    await api.quiet();
    await expect(page.getByText(/Served from TorBox/)).toHaveCount(0);
  });
});

test.describe("admin, on, with trouble", () => {
  test.use({ persona: "admin" });

  test("the card lists TorBox removals that failed and a mount folder that overlaps", async ({ page }) => {
    await page.route("**/api/v1/status", (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas.admin), debrid: "on" }) }));
    await page.route("**/api/v1/debrid", (route) =>
      route.request().method() === "GET"
        ? route.fulfill({
            contentType: "application/json",
            body: JSON.stringify({
              ...debrid.statusOn,
              mount_problem: "the TorBox mount folder /media overlaps /media/movies",
              cleanup_failures: [
                { torrent_id: "888", name: "Stuck Item", attempts: 2, error: "TorBox is down", at: 1_790_000_000 },
                { torrent_id: "999", name: "Given Up", attempts: 5, error: "TorBox is down", at: 1_790_000_100, dropped: true },
              ],
            }),
          })
        : route.fallback());
    await page.goto("/settings/connections#debrid");
    const card = page.locator("#debrid");
    await expect(card.getByText(/overlaps \/media\/movies/)).toBeVisible();
    const failures = card.getByRole("alert", { name: "TorBox removals that failed" });
    await expect(failures).toContainText("Stuck Item: TorBox is down. Tried 2 times");
    await expect(failures).toContainText("Given Up: TorBox is down. Arrmada stopped trying");
  });

  test("a failed removal can be dismissed", async ({ page, api }) => {
    let failures = [{ torrent_id: "999", name: "Given Up", attempts: 5, error: "TorBox is down", at: 1_790_000_100, dropped: true }];
    await page.route("**/api/v1/status", (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas.admin), debrid: "on" }) }));
    await page.route("**/api/v1/debrid", (route) =>
      route.request().method() === "GET"
        ? route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...debrid.statusOn, cleanup_failures: failures }) })
        : route.fallback());
    await page.goto("/settings/connections#debrid");
    const card = page.locator("#debrid");
    await expect(card.getByText(/Given Up: TorBox is down/)).toBeVisible();
    failures = [];
    await card.getByRole("button", { name: "Dismiss Given Up" }).click();
    await expect.poll(() => api.callsTo("DELETE", "/api/v1/debrid/cleanup/999").length).toBe(1);
    await expect(card.getByText(/Given Up: TorBox is down/)).toHaveCount(0);
  });
});
