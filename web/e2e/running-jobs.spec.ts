import AxeBuilder from "@axe-core/playwright";
import type { Page, WebSocketRoute } from "@playwright/test";
import { test, expect } from "./mockApi";
import { NOW } from "./fixtures/clock";
import { busy, DELETE_JOB, onePick, PICK_JOB } from "./fixtures/runningJobs";
import type { RunningList } from "../src/lib/runningJobs";

// The sidebar's running-jobs list: just above you at the sidebar's foot, staff only. It
// shows nothing while nothing runs; one line ("3 running · 1 waiting") with a combined bar
// that opens into a row per job (its words, its title linked, its bar, message and time
// so far); it follows job.updated on the live socket, keeps a finished job for a minute
// with its ✓ and then lets it go.

async function liveSocket(page: Page): Promise<{ send: (topic: string, data?: unknown) => void; opened: () => number }> {
  const sockets: WebSocketRoute[] = [];
  await page.routeWebSocket("**/api/v1/ws", (ws) => { sockets.push(ws); });
  return {
    send: (topic, data = {}) => { for (const ws of sockets) ws.send(JSON.stringify({ topic, data })); },
    opened: () => sockets.length,
  };
}

// Answers the widget's read with list (the mock's own table answers everything else).
async function runningList(page: Page, list: () => RunningList, reads: { n: number }) {
  await page.route((u) => u.pathname === "/api/v1/jobs" && u.searchParams.get("status") === "queued,running", (route) => {
    reads.n++;
    return route.fulfill({ contentType: "application/json", body: JSON.stringify(list()) });
  });
}

const widget = (page: Page) => page.getByTestId("running-jobs");
const toggle = (page: Page) => widget(page).getByRole("button", { name: /^Background jobs:/ });

test.describe("running jobs in the sidebar", () => {
  test.use({ persona: "admin" });

  test("nothing shows while nothing runs", async ({ page, api }) => {
    await page.goto("/movies");
    await expect(page.getByRole("heading", { name: "Movies" }).first()).toBeVisible();
    await expect.poll(() => api.callsTo("GET", "/api/v1/jobs?status=queued%2Crunning&tasks=1").length
      + api.callsTo("GET", "/api/v1/jobs?status=queued,running&tasks=1").length).toBe(1);
    await expect(widget(page)).toHaveCount(0);
  });

  test("one line collapsed, a row per job opened, each linked to its title", async ({ page }) => {
    const reads = { n: 0 };
    await runningList(page, () => busy, reads);
    await page.goto("/movies");
    const sidebar = page.getByRole("complementary");
    // Above you: the widget comes before the account link in the sidebar's foot.
    await expect(sidebar.getByTestId("running-jobs")).toBeVisible();
    await expect(toggle(page)).toHaveText(/3 running · 1 waiting/);
    await expect(toggle(page)).toHaveAttribute("aria-expanded", "false");
    await expect(page.getByRole("status").filter({ hasText: "Background jobs: 3 running · 1 waiting" })).toHaveCount(1);
    await expect(widget(page).getByRole("list")).toHaveCount(0);

    // Keyboard: Enter opens it.
    await toggle(page).focus();
    await page.keyboard.press("Enter");
    await expect(toggle(page)).toHaveAttribute("aria-expanded", "true");
    const rows = widget(page).getByRole("list", { name: "Background jobs" }).getByRole("listitem");
    await expect(rows).toHaveCount(4);
    // Running, longest first (the pick, the task, the scan), then what's waiting.
    await expect(rows.nth(0)).toContainText("Take from TorBox");
    await expect(rows.nth(0)).toContainText("Arrival (2016)");
    await expect(rows.nth(0)).toContainText("File 41 of 327");
    await expect(rows.nth(0)).toContainText("13%");
    await expect(rows.nth(0)).toContainText("1 h 5 min");
    await expect(rows.nth(0).getByRole("progressbar", { name: "Take from TorBox progress" })).toHaveAttribute("aria-valuenow", "13");
    await expect(rows.nth(1)).toContainText("Refresh books");
    await expect(rows.nth(1).getByRole("link")).toHaveAttribute("href", "/settings/status#tasks");
    await expect(rows.nth(2)).toContainText("Scan the movies folder");
    await expect(rows.nth(2)).toContainText("12s");
    await expect(rows.nth(2).getByRole("progressbar")).toHaveCount(0); // no bar without progress
    await expect(rows.nth(3)).toContainText("Search for a movie");
    await expect(rows.nth(3)).toContainText("Heat (1995)");
    await expect(rows.nth(3)).toContainText("Waiting");
    await expect(rows.nth(3).getByRole("link")).toHaveAttribute("href", "/movies/2");

    // Accessible, opened: axe's WCAG A/AA rules over the widget.
    const res = await new AxeBuilder({ page }).include('[data-testid="running-jobs"]').withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"]).analyze();
    expect(res.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);

    // A row opens its title's page.
    await rows.nth(0).getByRole("link").click();
    await expect(page).toHaveURL(/\/movies\/1$/);

    // Enter again closes it.
    await toggle(page).focus();
    await page.keyboard.press("Enter");
    await expect(toggle(page)).toHaveAttribute("aria-expanded", "false");
  });

  test("follows job.updated: bars move, a new job is named, a finished one shows ✓ for a minute", async ({ page }) => {
    const live = await liveSocket(page);
    let list: RunningList = onePick;
    const reads = { n: 0 };
    await runningList(page, () => list, reads);
    await page.goto("/movies");
    await expect.poll(() => live.opened()).toBe(1);
    await expect(toggle(page)).toHaveText(/1 running/);
    await toggle(page).click();
    const rows = widget(page).getByRole("listitem");
    await expect(rows).toHaveCount(1);
    const before = reads.n;

    // The bar and message move from the event alone.
    live.send("job.updated", { id: PICK_JOB, kind: "debrid.torbox_pick", label: "Take from TorBox", target: "movie:1", status: "running", progress: 0.5, message: "File 164 of 327", error: "" });
    await expect(rows.nth(0)).toContainText("File 164 of 327");
    await expect(rows.nth(0)).toContainText("50%");
    await page.waitForTimeout(800);
    expect(reads.n).toBe(before);

    // A job the list hasn't named: its words come with the event, its title with one read.
    // (Not a scan: the Movies page follows its own scan jobs.)
    const del = { id: DELETE_JOB, kind: "debrid.delete_local", label: "Delete (Locally)", target: "movie:2", error: "" };
    list = { jobs: [...onePick.jobs, { ...busy.jobs[2], ...del, status: "running", progress: 0, message: "", started_at: busy.jobs[0].started_at }], tasks: [] };
    live.send("job.updated", { ...del, status: "running", progress: 0, message: "" });
    await expect(toggle(page)).toHaveText(/2 running/);
    await expect(widget(page).getByText("Delete (Locally)")).toBeVisible();
    await expect.poll(() => reads.n).toBe(before + 1);
    await expect(rows.filter({ hasText: "Delete (Locally)" })).toContainText("Heat (1995)");

    // Both finish: ✓, and "Finished" for a minute; a failure keeps its error.
    live.send("job.updated", { ...del, status: "failed", progress: 0, message: "", error: "TorBox is switched off" });
    live.send("job.updated", { id: PICK_JOB, kind: "debrid.torbox_pick", label: "Take from TorBox", target: "movie:1", status: "succeeded", progress: 1, message: "Finishing up", error: "" });
    await expect(toggle(page)).toHaveText(/1 failed · 1 finished/);
    await expect(rows.filter({ hasText: "Take from TorBox" })).toContainText("Done");
    const failed = rows.filter({ hasText: "Delete (Locally)" });
    await expect(failed).toContainText("TorBox is switched off");
    await expect(failed.getByRole("link")).toHaveAttribute("title", "TorBox is switched off");

    // A minute on, they're gone, and so is the widget.
    await page.clock.setFixedTime(NOW + 61_000);
    await expect(widget(page)).toHaveCount(0);
  });

  test("in the phone drawer too", async ({ page }) => {
    await page.setViewportSize({ width: 375, height: 812 });
    const reads = { n: 0 };
    await runningList(page, () => onePick, reads);
    await page.goto("/movies");
    await page.getByRole("button", { name: /^Open menu/ }).click();
    await expect(toggle(page)).toBeVisible();
    await expect(toggle(page)).toHaveText(/1 running/);
  });
});

test.describe("running jobs for a requester", () => {
  test.use({ persona: "requester" });

  test("aren't shown, nor asked for", async ({ page, api }) => {
    await page.goto("/discover");
    await api.quiet(500);
    await expect(widget(page)).toHaveCount(0);
    expect(api.callsTo("GET", "/api/v1/jobs")).toEqual([]);
  });
});
