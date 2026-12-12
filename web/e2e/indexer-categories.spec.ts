import { test, expect } from "./mockApi";
import { indexerCategories } from "./fixtures/media";

// Issue #139: an indexer's editor shows, per kind of search, what Automatic asks for (its
// standard category, the subcategories and its own named ones), and the owner can choose
// exact categories, or every category, per kind. Saving sends search_categories.
test.describe("admin", () => {
  test.use({ persona: "admin" });

  test("the category picker shows Automatic and saves a choice per kind", async ({ page, api }) => {
    await page.route("**/api/v1/indexers/1", async (route) => {
      if (route.request().method() !== "PUT") return route.fallback();
      api.calls.push({ method: "PUT", path: "/api/v1/indexers/1", body: route.request().postDataJSON() });
      return route.fulfill({ status: 204 });
    });
    await page.goto("/settings/connections#search");
    const card = page.locator("#indexer-1");
    await card.getByRole("button", { name: "Edit", exact: true }).click();
    const picker = card.getByRole("region", { name: "Search categories" });
    await expect(picker).toBeVisible();
    await expect(picker.getByTestId("categories-read")).toContainText("11 categories");

    // Automatic, in plain words, per kind.
    await expect(picker.getByTestId("categories-auto-movie")).toHaveText("Asks Movies (2000), Movies/HD (2040), Movies/UHD (2045), Movies-DE (100001).");
    await expect(picker.getByTestId("categories-auto-series")).toHaveText("Asks TV (5000), TV/HD (5040), TV/Serien DE (100003).");

    // Choose starts from what Automatic asks: untick UHD, tick nothing else.
    const movies = picker.getByRole("group", { name: "Movies categories" });
    await movies.getByRole("button", { name: "Choose" }).click();
    const list = movies.getByRole("list", { name: "Movies: categories to ask" });
    await expect(list.getByRole("checkbox", { name: /Movies-DE/ })).toBeChecked();
    await expect(list.getByRole("checkbox", { name: /Games/ })).not.toBeChecked();
    await list.getByRole("checkbox", { name: /Movies\/UHD/ }).uncheck();

    // TV asks every category; Music stays on Automatic.
    await picker.getByRole("group", { name: "TV categories" }).getByRole("button", { name: "Every category" }).click();

    await card.getByRole("button", { name: "Save changes" }).click();
    await expect.poll(() => api.callsTo("PUT", "/api/v1/indexers/1").length).toBe(1);
    const body = api.callsTo("PUT", "/api/v1/indexers/1")[0].body as { search_categories: unknown };
    expect(body.search_categories).toEqual({ movie: [2000, 2040, 100001], series: [] });
  });

  test("an indexer whose categories haven't been read offers to read them", async ({ page, api }) => {
    let read = false;
    await page.route("**/api/v1/indexers/1/categories", (route) =>
      route.fulfill({
        contentType: "application/json",
        body: JSON.stringify(read ? indexerCategories : { supported: true, read: false, names_read: false, categories: [], automatic: {}, default_categories_on: false }),
      }));
    await page.route("**/api/v1/indexers/1/test", (route) => {
      read = true;
      api.calls.push({ method: "POST", path: "/api/v1/indexers/1/test", body: null });
      return route.fulfill({ contentType: "application/json", body: JSON.stringify({ ok: true, caps_summary: "Movies · TV · 11 categories" }) });
    });
    await page.goto("/settings/connections#search");
    const card = page.locator("#indexer-1");
    await card.getByRole("button", { name: "Edit", exact: true }).click();
    const picker = card.getByRole("region", { name: "Search categories" });
    await expect(picker.getByTestId("categories-read")).toContainText("haven't been read yet");
    // The global setting off is said in plain words.
    await expect(picker.getByTestId("categories-setting-off")).toContainText("Automatic asks every category right now");
    await expect(picker.getByTestId("categories-auto-movie")).toHaveText("Asks every category.");

    await picker.getByRole("button", { name: "Read them now" }).click();
    await expect(picker.getByTestId("categories-read")).toContainText("11 categories");
    await expect(picker.getByTestId("categories-auto-movie")).toContainText("Movies-DE (100001)");
    expect(api.callsTo("POST", "/api/v1/indexers/1/test")).toHaveLength(1);
  });
});
