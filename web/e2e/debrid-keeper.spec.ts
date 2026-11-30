import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";
import { status } from "./fixtures/system";
import { personas } from "./fixtures/users";
import * as debrid from "./fixtures/debrid";
import * as keeper from "./fixtures/debridKeeper";
import type { DebridStatus } from "../src/lib/debridApi";

// Debrid (TorBox), Phase 5: the keeper's report and the unavailable items on the Debrid
// card, and turning off with films or episodes served from TorBox (bring them back
// locally, or drop them), with its progress.

/** /status and the card's GET as the server says them; `card` can change between calls. */
async function serve(page: Page, card: () => DebridStatus) {
  await page.route("**/api/v1/status", (route) =>
    route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas.admin), debrid: card().state }) }));
  await page.route("**/api/v1/debrid", (route) =>
    route.request().method() === "GET" ? route.fulfill({ contentType: "application/json", body: JSON.stringify(card()) }) : route.fallback());
}

test.describe("admin, on", () => {
  test.use({ persona: "admin" });

  test("the card shows the keeper's last run and what TorBox can't give back", async ({ page }) => {
    await serve(page, () => keeper.statusServed);
    await page.goto("/settings/connections#debrid");
    const card = page.locator("#debrid");
    await expect(card.getByLabel("TorBox keeper")).toContainText("Added back 2 items TorBox had removed.");
    await expect(card.getByLabel("TorBox keeper")).toContainText("5 items added back so far.");
    const lost = card.getByRole("alert", { name: "Not available on TorBox" });
    await expect(lost).toContainText("Tears.of.Steel.2012.1080p (1 file): TorBox no longer has it cached.");
    await expect(lost).toContainText("searched for again");
  });

  test("turning off with files on TorBox asks first, and bringing them back shows progress", async ({ page, api }) => {
    let card: DebridStatus = keeper.statusServed;
    await serve(page, () => card);
    await page.route("**/api/v1/debrid/turn-off", async (route) => {
      const body = route.request().postDataJSON() as { mode: string };
      api.calls.push({ method: "POST", path: "/api/v1/debrid/turn-off", body });
      card = body.mode === "drop" ? keeper.statusDropping : keeper.statusBringingBack;
      return route.fulfill({ contentType: "application/json", body: JSON.stringify(card) });
    });
    await page.goto("/settings/connections#debrid");
    const c = page.locator("#debrid");
    await c.getByRole("radio", { name: "Off" }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByRole("heading", { name: "Turn TorBox off" })).toBeVisible();
    await expect(dialog).toContainText("3 films and episodes play from TorBox");
    await expect(dialog).toContainText("Local files are never touched.");
    // Nothing is sent until a way is confirmed; a plain PUT off is never made.
    expect(api.callsTo("PUT", "/api/v1/debrid")).toEqual([]);
    await dialog.getByRole("button", { name: "Bring them back" }).click();
    await expect(dialog).toHaveCount(0);
    expect(api.callsTo("POST", "/api/v1/debrid/turn-off")[0]?.body).toEqual({ mode: "bring_back" });

    const progress = c.getByRole("status", { name: "Turning off" });
    await expect(progress).toContainText("bringing files back locally");
    await expect(progress).toContainText("1 of 3 files done, 2 left.");
    await expect(progress).toContainText("1 file won't come back because it isn't monitored");
    await expect(c.getByText("Turning off", { exact: true })).toBeVisible();
    await expect(c.getByRole("radio", { name: "On" })).toBeDisabled();

    // The admin drops the rest: only Drop is offered now.
    await progress.getByRole("button", { name: "Drop the rest" }).click();
    await expect(dialog.getByRole("radio", { name: /Bring them back locally/ })).toBeDisabled();
    await dialog.getByRole("button", { name: "Drop them" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/turn-off").length).toBe(2);
    expect(api.callsTo("POST", "/api/v1/debrid/turn-off")[1]?.body).toEqual({ mode: "drop" });
    await expect(progress).toContainText("dropping TorBox files");
    await expect(progress).toContainText("Removing 2 items from your TorBox account.");
  });

  test("when the server finds something on TorBox, Off asks how", async ({ page, api }) => {
    // The card's count says nothing is left, but TorBox items are still being tidied up.
    const card: DebridStatus = { ...debrid.statusOn, served: 0, traces: 0 };
    await serve(page, () => card);
    await page.route("**/api/v1/debrid", async (route) => {
      if (route.request().method() !== "PUT") return route.fallback();
      api.calls.push({ method: "PUT", path: "/api/v1/debrid", body: route.request().postDataJSON() });
      return route.fulfill({ status: 409, contentType: "application/json", body: JSON.stringify({ status: "error", message: "some films or episodes are served from TorBox", turn_off_choice: true }) });
    });
    await page.goto("/settings/connections#debrid");
    await page.locator("#debrid").getByRole("radio", { name: "Off" }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByRole("heading", { name: "Turn TorBox off" })).toBeVisible();
    await expect(dialog).toContainText("still tidying up TorBox items");
    expect(api.callsTo("PUT", "/api/v1/debrid")).toHaveLength(1);
  });

  test("files that can't be dropped and unfinished deletes show, and one can be forgotten", async ({ page, api }) => {
    let card: DebridStatus = keeper.statusStuck;
    await serve(page, () => card);
    await page.route("**/api/v1/debrid/unfinished-deletes/forget", async (route) => {
      api.calls.push({ method: "POST", path: "/api/v1/debrid/unfinished-deletes/forget", body: route.request().postDataJSON() });
      card = keeper.statusDropping;
      return route.fulfill({ contentType: "application/json", body: JSON.stringify(card) });
    });
    await page.goto("/settings/connections#debrid");
    const c = page.locator("#debrid");
    const stuck = c.getByRole("alert", { name: "Files that can't be dropped yet" });
    await expect(stuck).toContainText("Sintel (2010).mkv");
    await expect(stuck).toContainText("check the folder's permissions");
    const unfinished = c.getByRole("alert", { name: "Unfinished Delete (Locally)" });
    await expect(unfinished).toContainText("Heat (1995).mkv");
    await unfinished.getByRole("button", { name: /Forget the unfinished delete/ }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog).toContainText("/media/movies/Heat (1995)/Heat (1995).mkv");
    await expect(dialog).toContainText("No file is touched");
    await dialog.getByRole("button", { name: "Forget it" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/unfinished-deletes/forget").length).toBe(1);
    expect(api.callsTo("POST", "/api/v1/debrid/unfinished-deletes/forget")[0]?.body).toEqual({ path: "/media/movies/Heat (1995)/Heat (1995).mkv" });
    await expect(c.getByRole("alert", { name: "Unfinished Delete (Locally)" })).toHaveCount(0);
  });

  test("with nothing on TorBox, Off is a plain switch", async ({ page, api }) => {
    await debrid.mockDebridOn(page, personas.admin);
    await page.route("**/api/v1/debrid", async (route) => {
      if (route.request().method() !== "PUT") return route.fallback();
      api.calls.push({ method: "PUT", path: "/api/v1/debrid", body: route.request().postDataJSON() });
      return route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...debrid.statusOn, state: "off" }) });
    });
    await page.goto("/settings/connections#debrid");
    const c = page.locator("#debrid");
    await c.getByRole("radio", { name: "Off" }).click();
    await expect(c.getByRole("radio", { name: "Off" })).toHaveAttribute("aria-checked", "true");
    await expect(page.getByRole("dialog")).toHaveCount(0);
    expect(api.callsTo("POST", "/api/v1/debrid/turn-off")).toEqual([]);
  });
});

test.describe("admin, off", () => {
  test.use({ persona: "admin" });

  test("off, the card shows only the switch: no keeper, no turn-off", async ({ page, api }) => {
    await page.goto("/settings/connections#debrid");
    const c = page.locator("#debrid");
    await expect(c.getByRole("radio", { name: "Off" })).toHaveAttribute("aria-checked", "true");
    await api.quiet();
    await expect(c.getByLabel("TorBox keeper")).toHaveCount(0);
    await expect(c.getByRole("status", { name: "Turning off" })).toHaveCount(0);
    expect(api.callsTo("POST", "/api/v1/debrid/turn-off")).toEqual([]);
  });
});
