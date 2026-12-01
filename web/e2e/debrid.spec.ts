import type { Page } from "@playwright/test";
import { test, expect } from "./mockApi";
import { status } from "./fixtures/system";
import { personas, type Persona } from "./fixtures/users";
import * as debrid from "./fixtures/debrid";

// Debrid (TorBox), docs/roadmap/DEBRID.md. Off by default: nothing about it shows anywhere
// but its Settings card, and no page asks the server about it. On (or Paused), the Movies
// and TV lists get a badge, a "Cached on TorBox" filter and a total, and title pages a
// TorBox panel; season and episode rows get a chip.

/** /status as the server says it with debrid switched on. */
async function debridOn(page: Page, persona: Persona, state: "on" | "paused" = "on") {
  await page.route("**/api/v1/status", (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...status(personas[persona]), debrid: state }) }));
}

test.describe("off (the default)", () => {
  test.use({ persona: "manager" });

  test("the lists and title pages show nothing about TorBox and never ask", async ({ page, api }) => {
    await page.goto("/movies");
    await expect(page.getByText("The Cartographer").first()).toBeVisible();
    await api.quiet();
    await expect(page.getByText("Cached on TorBox")).toHaveCount(0);
    await expect(page.getByTestId("debrid-total")).toHaveCount(0);
    await expect(page.getByRole("img", { name: /cached on TorBox/i })).toHaveCount(0);

    await page.goto("/movies/1");
    await expect(page.getByRole("heading", { name: "The Cartographer" }).first()).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("debrid-panel")).toHaveCount(0);

    await page.goto("/series/1?season=1");
    await expect(page.getByRole("region", { name: "Season 1" })).toBeVisible();
    await api.quiet();
    await expect(page.getByTestId("debrid-panel")).toHaveCount(0);
    await expect(page.getByText(/^TorBox/)).toHaveCount(0);

    await page.goto("/series");
    await api.quiet();
    await expect(page.getByTestId("debrid-total")).toHaveCount(0);

    expect(api.calls.filter((c) => c.path.startsWith("/api/v1/debrid"))).toEqual([]);
  });
});

test.describe("admin, off", () => {
  test.use({ persona: "admin" });

  test("the Settings card is the one place it shows, and the key is write-only", async ({ page, api }) => {
    let state: "off" | "on" = "off";
    let keySet = false;
    await page.route("**/api/v1/debrid/key", async (route) => {
      const body = route.request().postDataJSON() as { value: string };
      api.calls.push({ method: "PUT", path: "/api/v1/debrid/key", body });
      keySet = true;
      return route.fulfill({ contentType: "application/json", body: JSON.stringify({ saved: true, check: debrid.statusOn.check, status: { state, key_set: true, check: debrid.statusOn.check } }) });
    });
    await page.route("**/api/v1/debrid", async (route) => {
      if (route.request().method() !== "PUT") return route.fallback();
      const body = route.request().postDataJSON() as { state: "off" | "on" };
      api.calls.push({ method: "PUT", path: "/api/v1/debrid", body });
      state = body.state;
      return route.fulfill({ contentType: "application/json", body: JSON.stringify({ ...debrid.statusOn, state, key_set: keySet }) });
    });

    await page.goto("/settings/connections#debrid");
    const card = page.locator("#debrid");
    await expect(card.getByText("Debrid (TorBox)")).toBeVisible();
    await expect(card.getByRole("radio", { name: "Off" })).toHaveAttribute("aria-checked", "true");
    // On needs a key first.
    await expect(card.getByRole("radio", { name: "On" })).toBeDisabled();
    await card.getByLabel("TorBox API key").fill("tb-key-from-torbox");
    await card.getByRole("button", { name: "Save key" }).click();
    await expect(card.getByRole("status")).toContainText("Standard plan");
    await expect(card.getByLabel("TorBox API key")).toHaveValue("");
    expect(api.callsTo("PUT", "/api/v1/debrid/key")[0]?.body).toEqual({ value: "tb-key-from-torbox" });

    // The card says up front that the setup guide is needed.
    await expect(card.getByRole("note", { name: "TorBox setup needed" })).toContainText("must follow the setup guide");
    await expect(card.getByRole("link", { name: "setup guide" }).first()).toHaveAttribute("href", /docs\/debrid\.md$/);

    // On asks first; Cancel changes nothing.
    await card.getByRole("radio", { name: "On" }).click();
    const confirm = page.getByRole("dialog", { name: "Turn TorBox on?" });
    await expect(confirm).toContainText("only play if you've followed the setup guide");
    await confirm.getByRole("button", { name: "Cancel" }).click();
    await expect(card.getByRole("radio", { name: "Off" })).toHaveAttribute("aria-checked", "true");
    expect(api.calls.filter((c) => c.method === "PUT" && c.path === "/api/v1/debrid")).toHaveLength(0);

    await card.getByRole("radio", { name: "On" }).click();
    await page.getByRole("dialog", { name: "Turn TorBox on?" }).getByRole("button", { name: "I've set it up, turn on" }).click();
    await expect(card.getByRole("radio", { name: "On" })).toHaveAttribute("aria-checked", "true");
    expect(api.calls.filter((c) => c.method === "PUT" && c.path === "/api/v1/debrid")[0]?.body).toEqual({ state: "on" });

    // On, the card offers a library check now.
    await card.getByRole("button", { name: "Check library now" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/sweep").length).toBe(1);

    // Turned on, the lists show the indicator at once, without a reload.
    await page.getByRole("link", { name: "Movies" }).first().click();
    await expect(page.getByTestId("debrid-total")).toContainText("Could be served from TorBox");
  });
});

test.describe("on", () => {
  test.use({ persona: "manager" });

  test("the Movies list badges, filters and totals what TorBox has cached", async ({ page }) => {
    await debridOn(page, "manager");
    await page.goto("/movies");
    await expect(page.getByTestId("debrid-total")).toContainText("Could be served from TorBox: 36 GB");
    await expect(page.getByTestId("debrid-total")).toContainText("2 films");
    await expect(page.getByRole("img", { name: "Cached on TorBox", exact: true })).toHaveCount(1); // The Cartographer
    await expect(page.getByRole("img", { name: "1 of 2 files cached on TorBox" })).toHaveCount(1); // Lanterns
    await page.getByRole("button", { name: /^Cached on TorBox/ }).click();
    await expect(page.getByText("The Cartographer").first()).toBeVisible();
    await expect(page.getByText("Anchor Point")).toHaveCount(0);
  });

  test("a film's page shows its TorBox state and checks on demand", async ({ page, api }) => {
    await debridOn(page, "manager", "paused");
    await page.goto("/movies/1");
    const panel = page.getByTestId("debrid-panel");
    await expect(panel).toContainText("1 of 1 file cached on TorBox exactly");
    await panel.getByRole("button", { name: "Check TorBox" }).click();
    await expect.poll(() => api.callsTo("POST", "/api/v1/debrid/movies/1/check").length).toBe(1);
  });

  test("a show's season and episode rows carry the TorBox chip", async ({ page }) => {
    await debridOn(page, "manager");
    await page.goto("/series/1?season=1");
    const season = page.getByRole("region", { name: "Season 1" });
    await expect(season.getByText("TorBox 2/3")).toBeVisible();
    await expect(season.getByText("TorBox", { exact: true })).toHaveCount(2);
    await expect(page.getByTestId("debrid-panel")).toContainText("3 of 4 files cached on TorBox exactly");
  });

  test("the TV list totals and filters too", async ({ page }) => {
    await debridOn(page, "manager");
    await page.goto("/series");
    await expect(page.getByTestId("debrid-total")).toContainText("1 show with");
    await page.getByRole("button", { name: /^Cached on TorBox/ }).click();
    await expect(page.getByText("Harbour Lights").first()).toBeVisible();
    await expect(page.getByText("Saltwind")).toHaveCount(0);
  });
});
