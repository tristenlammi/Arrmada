import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";
import { status } from "./fixtures/system";
import { personas, type Persona } from "./fixtures/users";

// TorBox's manual picker (docs/debrid.md, "Choosing a TorBox release yourself"): a TorBox
// section in Choose release, apart from the normal list. Admin only, only while TorBox is
// on (paused: read only), never asked for otherwise. Picking asks first, listing exactly
// what happens to each file.

async function debridState(page: Page, persona: Persona, state: "on" | "paused") {
  await page.route("**/api/v1/status", (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas[persona]), debrid: state }) }));
}

const pickerCalls = (path: string) => path.includes("/torbox-releases");

async function openSeasonChoose(page: Page) {
  await page.goto("/series/1?season=1");
  const season = page.getByRole("region", { name: "Season 1" });
  await season.getByRole("button", { name: "Choose release…" }).click();
  const modal = page.getByRole("dialog");
  await expect(modal.getByText("Harbour.Lights.S01E02.1080p.WEB-DL.x264-GRP")).toBeVisible();
  return modal;
}

test.describe("off (the default)", () => {
  test.use({ persona: "admin" });

  test("Choose release has no TorBox section, and nothing asks", async ({ page, api }) => {
    const modal = await openSeasonChoose(page);
    await api.quiet();
    await expect(modal.getByTestId("torbox-section")).toHaveCount(0);
    expect(api.calls.filter((c) => pickerCalls(c.path))).toEqual([]);
  });
});

test.describe("on, not an admin", () => {
  test.use({ persona: "manager" });

  test("a manager's Choose release has no TorBox section", async ({ page, api }) => {
    await debridState(page, "manager", "on");
    const modal = await openSeasonChoose(page);
    await api.quiet();
    await expect(modal.getByTestId("torbox-section")).toHaveCount(0);
    expect(api.calls.filter((c) => pickerCalls(c.path))).toEqual([]);
  });
});

test.describe("on, admin", () => {
  test.use({ persona: "admin" });

  test("a season's Choose release lists what TorBox has cached, apart from the list", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    const modal = await openSeasonChoose(page);
    const section = modal.getByTestId("torbox-section");
    await expect(section).toContainText("Cached on TorBox now");
    // The section names this search's releases by their tokens; the server keeps the links.
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/torbox-releases")[0]?.body).toEqual({ tokens: ["tok-pack", "tok-fill", "tok-tor", "tok-ep"] });
    const rows = section.getByTestId("torbox-row");
    await expect(rows).toHaveCount(2);
    await expect(rows.nth(0)).toContainText("Season pack");
    await expect(rows.nth(0).getByTestId("torbox-coverage")).toHaveText("4/4 episodes");
    await expect(rows.nth(0)).toContainText("fills 2 · replaces 2");
    await expect(rows.nth(0)).toContainText("Lower than some of yours");
    await expect(rows.nth(0)).toContainText("May lose French audio");
    await expect(rows.nth(1).getByTestId("torbox-coverage")).toHaveText("Coverage unknown: TorBox didn't list its files");
    // The normal list is still there, unchanged.
    await expect(modal.getByRole("button", { name: "Grab" })).toHaveCount(4);

    // A release whose hash wasn't read is checked on its own.
    await section.getByText("1 more release couldn't be checked").click();
    await section.getByRole("button", { name: "Check" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/torbox-releases/check")[0]?.body).toEqual({ token: "tok-tor" });
    await expect(section).toContainText("1 checked: not cached on TorBox.");
  });

  test("the confirm lists each file's mapping, the counts and the warnings, then reports each file", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    const modal = await openSeasonChoose(page);
    await modal.getByTestId("torbox-row").nth(0).getByRole("button", { name: "Use this…" }).click();
    const dialog = page.getByTestId("torbox-pick-dialog");
    await expect(dialog.getByTestId("torbox-plan-line")).toHaveText("Fills 2 missing · replaces 2 local files (frees 6 GB) · 1 stays as it is.");
    const swap = dialog.getByTestId("torbox-plan-swap");
    await expect(swap).toContainText("S01E01");
    await expect(swap).toContainText("Harbour Lights - S01E01 - Pilot.mkv (3 GB) → Harbour.Lights.S01E01.1080p.WEB-DL.x264-GRP.mkv (2 GB)");
    await expect(swap).toContainText("Better than yours");
    await expect(swap).toContainText("May lose FR audio");
    await expect(swap).toContainText("Lower quality: its resolution is lower than the local file's");
    await expect(swap).toContainText("A different cut: the standard cut on TorBox, the Extended cut here");
    await expect(dialog.getByTestId("torbox-plan-fill")).toContainText("S01E03");
    await expect(dialog.getByTestId("torbox-plan-stay")).toContainText("S01E05 — already playing from this release");
    await expect(dialog.getByTestId("torbox-plan-gates")).toContainText("run within 2 minutes of your file");
    await expect(dialog).toContainText("This title is set to Keep local");
    await dialog.getByRole("button", { name: "Take from TorBox" }).click();
    // Exactly the rows the dialog showed: the fills and the swaps, never a file that stays.
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/torbox-releases/pick")[0]?.body).toEqual({
      token: "tok-pack",
      rows: [{ kind: "episode", id: 103 }, { kind: "episode", id: 104 }, { kind: "episode", id: 101 }, { kind: "episode", id: 102 }],
    });
    const results = modal.getByTestId("torbox-pick-results");
    await expect(results).toContainText("2 linked from TorBox, 1 replaced (3 GB freed), 1 stayed as it was.");
    await expect(results).toContainText("Stayed as it was: TorBox's copy doesn't look like the same film or episode");
    await expect(results).toContainText("TorBox's copy has no French audio");
  });

  test("picking onto missing episodes only links them", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    const modal = await openSeasonChoose(page);
    await modal.getByTestId("torbox-row").nth(1).getByRole("button", { name: "Use this…" }).click();
    const dialog = page.getByTestId("torbox-pick-dialog");
    await expect(dialog.getByTestId("torbox-plan-line")).toHaveText("Fills 2 missing.");
    await expect(dialog.getByTestId("torbox-plan-swap")).toHaveCount(0);
    await expect(dialog.getByTestId("torbox-plan-gates")).toHaveCount(0);
    await expect(dialog).toContainText("coverage is unknown");
    await dialog.getByRole("button", { name: "Take from TorBox" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/torbox-releases/pick")[0]?.body).toEqual({
      token: "tok-fill", rows: [{ kind: "episode", id: 103 }, { kind: "episode", id: 104 }],
    });
  });

  test("a season already on TorBox can be switched to another release; the one it plays from offers nothing", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    const row = { quality: "1080p WEB-DL", size_bytes: 1, pack: "season", pack_label: "Season pack", coverage: { covered: 2, total: 2, label: "2/2 episodes" }, fill: 0, replace: 0 };
    await page.route((u) => u.pathname === "/api/v1/debrid/series/1/torbox-releases", (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify({ checked: 2, rows: [
        { ...row, token: "tok-pack", title: "Harbour.Lights.S01.1080p.WEB-DL.x264-GRP", switch: 0, stays: 2, usable: false, why: "already playing from this release" },
        { ...row, token: "tok-fill", title: "Harbour.Lights.S01.2160p.WEB-DL.x265-FILL", switch: 2, stays: 0, compare: "better", usable: true },
      ] }) }));
    await page.route((u) => u.pathname === "/api/v1/debrid/series/1/torbox-releases/plan", (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify({
        release: "Harbour.Lights.S01.2160p.WEB-DL.x265-FILL", quality: "2160p WEB-DL", size_bytes: 1, pack: "season", pack_label: "Season pack",
        fill: [], swap: [], stay: [], freed_bytes: 0, usable: true, tolerance_seconds: 120,
        switch: [101, 102].map((id, i) => ({ label: `S01E0${i + 1}`, rows: [{ kind: "episode", id }], from: "Harbour.Lights.S01.1080p.WEB-DL.x264-GRP", compare: "better" })),
      }) }));
    const modal = await openSeasonChoose(page);
    const rows = modal.getByTestId("torbox-row");
    await expect(rows.nth(0)).toContainText("already playing from this release");
    await expect(rows.nth(0).getByRole("button")).toHaveCount(0);
    await expect(rows.nth(1)).toContainText("switches 2");
    await rows.nth(1).getByRole("button", { name: "Use this…" }).click();
    const dialog = page.getByTestId("torbox-pick-dialog");
    await expect(dialog.getByTestId("torbox-plan-line")).toHaveText("Switches 2 to this TorBox release.");
    await expect(dialog.getByTestId("torbox-plan-switch")).toContainText("Harbour.Lights.S01.1080p.WEB-DL.x264-GRP");
    await dialog.getByRole("button", { name: "Take from TorBox" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/series/1/torbox-releases/pick")[0]?.body).toEqual({
      token: "tok-fill", rows: [{ kind: "episode", id: 101 }, { kind: "episode", id: 102 }],
    });
  });

  test("cancelling the confirm takes nothing", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    const modal = await openSeasonChoose(page);
    await modal.getByTestId("torbox-row").nth(0).getByRole("button", { name: "Use this…" }).click();
    await page.getByTestId("torbox-pick-dialog").getByRole("button", { name: "Cancel" }).click();
    await api.quiet();
    expect(api.callsTo("POST", "/api/v1/debrid/series/1/torbox-releases/pick")).toEqual([]);
  });

  test("a film's search has the section too", async ({ page, api }) => {
    await debridState(page, "admin", "on");
    await page.goto("/movies/1");
    await page.getByRole("button", { name: "More actions" }).first().click();
    await page.getByRole("menuitem", { name: "Interactive search" }).click();
    const section = page.getByRole("dialog").getByTestId("torbox-section");
    await expect(section.getByTestId("torbox-row")).toHaveCount(1);
    await expect(section).toContainText("As good as yours");
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/movies/1/torbox-releases").length).toBe(1);
  });
});

test.describe("paused, admin", () => {
  test.use({ persona: "admin" });

  test("the section is read only", async ({ page, api }) => {
    await debridState(page, "admin", "paused");
    await page.route((u) => u.pathname === "/api/v1/debrid/series/1/torbox-releases", (route) =>
      route.fulfill({ contentType: "application/json", body: JSON.stringify({ checked: 1, read_only: true, rows: [{ token: "tok-pack", title: "Harbour.Lights.S01.1080p.WEB-DL.x264-GRP", quality: "1080p WEB-DL", size_bytes: 1, pack: "season", pack_label: "Season pack", fill: 1, replace: 0, stays: 0, usable: true }] }) }));
    const modal = await openSeasonChoose(page);
    const section = modal.getByTestId("torbox-section");
    await expect(section.getByTestId("torbox-readonly")).toContainText("TorBox is paused");
    await expect(section.getByRole("button", { name: "Use this…" })).toBeDisabled();
    await api.quiet();
    expect(api.callsTo("POST", "/api/v1/debrid/series/1/torbox-releases/plan")).toEqual([]);
  });
});
