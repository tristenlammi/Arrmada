import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";

// #156: a show's release search filtered by typed words, with the releases that weren't
// recognised listed under it, and Manual import told which episode a file is.

const rel = (title: string, over: object = {}) => ({
  title, indexer: "Feed", token: title, size_gb: 3.2, seeders: 12, peers: 15, summary: "S01E02 · 1080p · WEB-DL", eligible: true, recommended: false, transport: "torrent", ...over,
});

async function serve(page: Page): Promise<string[]> {
  const asked: string[] = [];
  await page.route((u) => u.pathname === "/api/v1/series/1/releases", (route) => {
    asked.push(new URL(route.request().url()).searchParams.get("q") ?? "");
    return route.fulfill({ json: { profile: "p", searched: 2, releases: [
      rel("Show.S01E02.1080p.WEB-DL.DDP5.1.x265-FLUX", { recommended: true }), rel("Show.S01E02.1080p.WEB-DL.x264-NTb"),
    ], others: [rel("Die.Schau.Folge.2.German.1080p.WEB.x265-FLUX", { eligible: false, reject_reason: "Not recognised as Show: its name reads as \"Die Schau Folge 2\"" })] } });
  });
  await page.route((u) => u.pathname === "/api/v1/series/1/manualimport", (route) => route.request().method() === "POST"
    ? route.fulfill({ json: { status: "imported" } })
    : route.fulfill({ json: { path: "/downloads", candidates: [
      { path: "/downloads/Show.S01E02.mkv", filename: "Show.S01E02.1080p.mkv", season: 1, episode: 2, size_bytes: 3e9, quality: "1080p" },
      { path: "/downloads/Folge.mkv", filename: "Die Schau - Der lange Weg nach Hause.mkv", season: 0, episode: 0, size_bytes: 2e9 },
    ] } }));
  return asked;
}

test("filters by group and shows what wasn't recognised", async ({ page }, info) => {
  const asked = await serve(page);
  await page.goto("/series/1");
  await page.getByRole("button", { name: "Choose release…" }).first().click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Filter these results").fill("flux");
  await expect(dialog.getByText("x264-NTb")).toHaveCount(0);
  await dialog.getByRole("button", { name: /Show 1 matching release not recognised/ }).click();
  await expect(dialog.getByText(/Not recognised as Show/)).toBeVisible();
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/search-${info.project.name}.png` });
  await dialog.getByRole("button", { name: "Search with your own words" }).click();
  await dialog.getByLabel("Search the indexers for").fill("Die Schau FLUX");
  await dialog.getByRole("button", { name: "Search", exact: true }).click();
  await expect.poll(() => asked[asked.length - 1]).toBe("Die Schau FLUX");
});

test("imports a file as the episode chosen", async ({ page }, info) => {
  await serve(page);
  await page.goto("/series/1");
  await page.getByRole("button", { name: "More actions" }).first().click();
  await page.getByRole("menuitem", { name: /Manual import/ }).click();
  const dialog = page.getByRole("dialog");
  const file = "Die Schau - Der lange Weg nach Hause.mkv";
  await dialog.getByLabel(`Season for ${file}`).fill("1");
  await dialog.getByLabel(`Episode for ${file}`).fill("3");
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/import-${info.project.name}.png` });
  const sent = page.waitForRequest((r) => r.method() === "POST" && r.url().endsWith("/series/1/manualimport"));
  await dialog.getByRole("button", { name: "Import", exact: true }).last().click();
  expect((await sent).postDataJSON()).toEqual({ path: "/downloads/Folge.mkv", season: 1, episodes: [3] });
});

// #159: a show's Discover page gives its seasons, episode counts and episode length.
test("a show's Discover page lists its seasons", async ({ page }, info) => {
  await page.route((u) => u.pathname === "/api/v1/media/series/1009", (route) => route.fulfill({ json: {
    media_type: "series", tmdb_id: 1009, title: "Undertow", year: 2025, overview: "A harbour town keeps its secrets.", genres: ["Drama"], cast: [], episode_runtime: 47,
    next_episode: { season: 2, episode: 4, air_date: "2027-01-09" },
    seasons: [{ number: 1, name: "Season 1", episode_count: 8, air_date: "2025-02-01" }, { number: 2, name: "Season 2", episode_count: 10, air_date: "2026-12-12" }],
  } }));
  await page.goto("/discover/series/1009");
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("2 seasons · 18 episodes")).toBeVisible();
  await expect(dialog.getByText("47 min episodes")).toBeVisible();
  await expect(dialog.getByText(/Next episode: S02E04/)).toBeVisible();
  await expect(dialog.getByRole("region", { name: "Seasons" }).getByText("10 episodes · 2026")).toBeVisible();
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/discover-${info.project.name}.png` });
});
