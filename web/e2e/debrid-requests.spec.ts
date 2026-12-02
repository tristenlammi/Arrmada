import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";
import { status } from "./fixtures/system";
import { personas, type Persona } from "./fixtures/users";
import { requestList } from "./fixtures/discover";
import { historyEvents } from "./fixtures/media";

// Debrid (TorBox) requests, docs/roadmap/DEBRID.md Phase 3. Off: the quality profiles,
// title pages, requests and history show nothing about it and nothing asks. On: each
// profile has a TorBox policy, a title can be kept local, and a pick served from TorBox
// reads "From TorBox" on its request and in the history.

async function debridOn(page: Page, persona: Persona) {
  await page.route("**/api/v1/status", (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas[persona]), debrid: "on" }) }));
}

/** The staff request list with the first request served from TorBox. */
async function torboxRequest(page: Page) {
  await page.route((u) => u.pathname === "/api/v1/requests", (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    const list = requestList(new URL(route.request().url()), true);
    list.requests = list.requests.map((r, i) => (i === 0 ? { ...r, from_torbox: true } : r));
    return route.fulfill({ contentType: "application/json", body: JSON.stringify(list) });
  });
}

/** The history with one grab served from TorBox on top. */
async function torboxHistory(page: Page) {
  const ev = { ...historyEvents[0], event: "grabbed", category: "grabbed", detail: "From TorBox: The.Cartographer.2024.1080p.BluRay.x264-FIXTURE · Fixture", id: 99 };
  await page.route((u) => u.pathname === "/api/v1/history", (route) =>
    route.fulfill({ contentType: "application/json", body: JSON.stringify({ events: [ev, ...historyEvents], next_before: "" }) }));
}

test.describe("off (the default)", () => {
  test.use({ persona: "admin" });

  test("profiles, title pages and requests show nothing about TorBox and never ask", async ({ page, api }) => {
    await page.goto("/quality");
    await expect(page.getByText("HD 1080p").first()).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("debrid-policy")).toHaveCount(0);

    await page.goto("/movies/1");
    await expect(page.getByRole("heading", { name: "The Cartographer" }).first()).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("debrid-keep-local")).toHaveCount(0);

    await page.goto("/requests?tab=active");
    await api.quiet();
    await expect(page.getByText("From TorBox")).toHaveCount(0);

    expect(api.calls.filter((c) => c.path.startsWith("/api/v1/debrid") && c.path !== "/api/v1/debrid")).toEqual([]);
  });
});

test.describe("on", () => {
  test.use({ persona: "admin" });

  test("each quality profile has a TorBox policy, saved at once", async ({ page, api }) => {
    await debridOn(page, "admin");
    await page.goto("/quality");
    const policy = page.getByTestId("debrid-policy").first();
    await expect(policy.getByLabel("TorBox policy")).toHaveValue("prefer");
    await expect(policy).toContainText("Take the best release TorBox has cached");
    await policy.getByLabel("TorBox policy").selectOption("never");
    await expect.poll(() => api.callsTo("PUT", "/api/v1/debrid/policies")[0]?.body).toEqual({ profile: "hd-1080p", policy: "never" });
    await expect(policy.getByLabel("TorBox policy")).toHaveValue("never");
    await expect(policy).toContainText("Always download");
  });

  test("a title can be kept local", async ({ page, api }) => {
    await debridOn(page, "admin");
    await page.goto("/movies/1");
    const keep = page.getByTestId("debrid-keep-local");
    await expect(keep).not.toBeChecked();
    await keep.click();
    await expect.poll(() => api.callsTo("PUT", "/api/v1/debrid/movies/1/keep-local")[0]?.body).toEqual({ keep_local: true });
    await expect(keep).toBeChecked();
  });

  test("a request and a grab served from TorBox say so", async ({ page }) => {
    await debridOn(page, "admin");
    await torboxRequest(page);
    await page.goto("/requests?tab=active");
    await expect(page.getByText("From TorBox", { exact: true }).first()).toBeVisible();

    await torboxHistory(page);
    await page.goto("/activity/history");
    await expect(page.getByText("From TorBox", { exact: true }).first()).toBeVisible();
  });
});
