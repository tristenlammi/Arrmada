import type { Page } from "@playwright/test";
import { test, expect, type MockedApi } from "./mockApi";
import type { StoredProfile } from "../src/lib/api";
import { qualityProfiles } from "./fixtures/media";

// FE-25: the Quality editor has its own address (/quality/:media/new, /:key, /:key/copy),
// a refresh reopens it, a deleted profile's address says so, and the unsaved-edits guard
// asks before a sidebar link or Back throws a half-built profile away — but not after Save.

const hd: StoredProfile = {
  id: 7, media_type: "movie", name: "HD 1080p", allowed_resolutions: ["1080p"], min_source: "WEB-DL", max_source: "",
  bitrate_cap_mbps: 0, small_bias: 0, min_format_score: 0, format_scores: {}, min_seeders: 1, stall_minutes: 0,
  upgrades_enabled: true, upgrade_min_percent: 0, ideal: {},
};

// The editor's live calls, answered here; everything else falls through to the fixtures.
async function mockEditor(page: Page, api: MockedApi) {
  await page.route((u) => u.pathname.startsWith("/api/v1/quality/") || u.pathname === "/api/v1/library/fit/preview", async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    let body: unknown;
    try { body = req.postDataJSON(); } catch { body = undefined; }
    const json = (b: unknown, status = 200) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify(b) });
    const call = () => api.calls.push({ method: req.method(), path: url.pathname, body });
    switch (`${req.method()} ${url.pathname}`) {
      case "GET /api/v1/quality/profiles/hd-1080p":
        call();
        return json(hd);
      case "GET /api/v1/quality/profiles/gone":
        return json({ message: "quality profile not found" }, 404);
      case "GET /api/v1/quality/profiles/uhd-2160p":
        return json({ message: "database is locked" }, 500);
      case "POST /api/v1/quality/preview":
        return json({ profile: "", decision: { winner: null, eligible: [], rejected: [] } });
      case "POST /api/v1/library/fit/preview":
        return json({ scope: "library", counts: { titles: 0, files: 0, fits: 0, over: 0, under: 0, mismatch: 0 } });
      case "POST /api/v1/quality/impact":
        return json({ replace: { files: 0, bytes: 0, examples: [] }, search: { files: 0, bytes: 0, examples: [] } });
      case "PUT /api/v1/quality/profiles/7":
      case "POST /api/v1/quality/profiles":
        call();
        return json({ status: "ok" });
    }
    return route.fallback();
  });
}

const nameBox = (page: Page) => page.getByRole("textbox", { name: "Name", exact: true });

test.describe("Quality editor", () => {
  test.use({ persona: "admin" });

  test("Edit has its own address; a sidebar link and Back ask before discarding edits", async ({ page, api }) => {
    await mockEditor(page, api);
    await page.goto("/quality");
    await page.getByRole("button", { name: "Edit", exact: true }).first().click();
    await expect(page).toHaveURL(/\/quality\/movie\/hd-1080p$/);
    await expect(nameBox(page)).toHaveValue("HD 1080p");
    await nameBox(page).fill("HD 1080p — tuned");

    // A sidebar link asks; Keep editing keeps every change.
    await page.getByRole("complementary").getByRole("link", { name: "Movies" }).click();
    const ask = page.getByRole("dialog", { name: "Discard your changes to this profile?" });
    await expect(ask).toBeVisible();
    await ask.getByRole("button", { name: "Keep editing" }).click();
    await expect(ask).toHaveCount(0);
    await expect(page).toHaveURL(/\/quality\/movie\/hd-1080p$/);
    await expect(nameBox(page)).toHaveValue("HD 1080p — tuned");

    // Back asks the same way; Discard leaves.
    await page.goBack();
    await expect(ask).toBeVisible();
    await ask.getByRole("button", { name: "Discard" }).click();
    await expect(page).toHaveURL(/\/quality$/);
    expect(api.callsTo("PUT", "/api/v1/quality/profiles/")).toEqual([]);
  });

  test("Save goes back to the list without asking", async ({ page, api }) => {
    await mockEditor(page, api);
    await page.goto("/quality/movie/hd-1080p");
    await nameBox(page).fill("HD 1080p — tuned");
    await page.getByRole("button", { name: "Save profile" }).click();
    await expect(page).toHaveURL(/\/quality\?media=movie$/);
    await expect(page.getByRole("dialog")).toHaveCount(0);
    await expect(page.getByText("Saved HD 1080p — tuned.")).toBeVisible();
    expect(api.callsTo("PUT", "/api/v1/quality/profiles/7").map((c) => (c.body as StoredProfile).name)).toEqual(["HD 1080p — tuned"]);
  });

  test("a refresh reopens the profile; a deleted profile's address shows an error", async ({ page, api }) => {
    await mockEditor(page, api);
    await page.goto("/quality/movie/hd-1080p");
    await expect(nameBox(page)).toHaveValue("HD 1080p");
    await page.reload();
    await expect(nameBox(page)).toHaveValue("HD 1080p");

    await page.goto("/quality/movie/gone");
    await expect(page.getByRole("alert")).toContainText("Couldn’t load this quality profile");
    await expect(page.getByRole("alert")).toContainText("quality profile not found");
  });

  test("New: the picker's template opens at /quality/movie/new; a cold visit picks again", async ({ page, api }) => {
    await mockEditor(page, api);
    await page.goto("/quality");
    await page.getByRole("button", { name: "+ New profile" }).click();
    await page.getByRole("dialog", { name: "New movie profile" }).getByRole("button", { name: /Compact/ }).click();
    await expect(page).toHaveURL(/\/quality\/movie\/new$/);
    await expect(page.getByRole("heading", { name: "New profile" })).toBeVisible();
    // The template rides in the history entry, so a reload keeps it.
    await page.reload();
    await expect(page.getByRole("heading", { name: "New profile" })).toBeVisible();

    // A cold visit (a bookmark: a new page load with no history state) has no template.
    await page.goto("/");
    await page.goto("/quality/movie/new");
    await expect(page).toHaveURL(/\/quality\?media=movie$/);
    await expect(page.getByRole("dialog", { name: "New movie profile" })).toBeVisible();
  });

  test("book and music profiles open their own builders at their own addresses", async ({ page, api }) => {
    await mockEditor(page, api);
    for (const [media, heading] of [["book", "New book profile"], ["music", "New music profile"]] as const) {
      await page.goto(`/quality?media=${media}`);
      await page.getByRole("button", { name: "+ New profile" }).click();
      await expect(page).toHaveURL(new RegExp(`/quality/${media}/new$`));
      await expect(page.getByRole("heading", { name: heading })).toBeVisible();
      // Nothing typed, so Cancel just leaves.
      await page.getByRole("button", { name: "Cancel" }).click();
      await expect(page).toHaveURL(new RegExp(`/quality\\?media=${media}$`));
      await expect(page.getByRole("dialog")).toHaveCount(0);
    }
  });

  test("the guard covers other forms with a Save: a typed mail login asks before leaving Settings", async ({ page }) => {
    await page.goto("/settings/audiobook-server#outgoing-email");
    await page.getByLabel("Username", { exact: true }).fill("me@example.com");
    await page.getByRole("complementary").first().getByRole("link", { name: "Movies" }).click();
    const ask = page.getByRole("dialog", { name: "Discard your unsaved changes?" });
    await ask.getByRole("button", { name: "Keep editing" }).click();
    await expect(page).toHaveURL(/\/settings\/audiobook-server/);
    await expect(page.getByLabel("Username", { exact: true })).toHaveValue("me@example.com");
    await page.getByRole("complementary").first().getByRole("link", { name: "Movies" }).click();
    await ask.getByRole("button", { name: "Discard" }).click();
    await expect(page).toHaveURL(/\/movies$/);
  });

  test("the target's Audio language row: a searched language and Original language, saved with the target", async ({ page, api }) => {
    await mockEditor(page, api);
    // The list's Unwanted catalog, so Rules shows the foreign-only item.
    await page.route((u) => u.pathname === "/api/v1/quality/profiles", (route) => route.fulfill({ json: {
      ...qualityProfiles, unwanted_groups: ["YTS"],
      unwanted: [{ key: "foreign", label: "Foreign-only audio", description: "Dubbed only into a language that is neither the title's original language nor one you keep", default: "avoid" }],
    } }));
    await page.goto("/quality/movie/hd-1080p");
    const row = page.getByTestId("audio-language-row");
    await expect(row).toContainText("No language rules — any audio language is fine.");
    // Add German from the searchable list: it starts as Prefer; make it a Must.
    await row.getByRole("combobox", { name: "Add an audio language" }).fill("germ");
    await page.getByRole("option", { name: /German/ }).click();
    const german = row.getByRole("radiogroup", { name: "German audio" });
    await expect(german.getByRole("radio", { name: /^Prefer/ })).toHaveAttribute("aria-checked", "true");
    await german.getByRole("radio", { name: /^Must/ }).click();
    // "Original language" is each title's own; it's offered once.
    await row.getByRole("button", { name: "＋ Original language" }).click();
    await expect(row.getByRole("button", { name: "＋ Original language" })).toHaveCount(0);
    await expect(row.getByTestId("audio-language").first()).toHaveAttribute("data-lang", "original");
    // With a Must or Prefer language, the Unwanted pack's foreign-only item says it defers.
    await page.getByRole("button", { name: /3 · Rules/ }).click();
    await expect(page.getByTestId("foreign-defers")).toBeVisible();
    if (process.env.LANG_SHOTS) {
      await row.scrollIntoViewIfNeeded();
      await row.screenshot({ path: `${process.env.LANG_SHOTS}/profile-editor.png` });
    }
    // — takes one off again.
    await row.getByRole("radiogroup", { name: "Original language audio" }).getByRole("radio", { name: /^No opinion/ }).click();
    await row.getByRole("button", { name: "＋ Original language" }).click();
    await page.getByRole("button", { name: "Save profile" }).click();
    await expect.poll(() => api.callsTo("PUT", "/api/v1/quality/profiles/7").length).toBe(1);
    const body = api.callsTo("PUT", "/api/v1/quality/profiles/7")[0].body as { ideal?: { language?: Record<string, string> } };
    expect(body.ideal?.language).toEqual({ de: "must", original: "want" });
  });

  // Issue #58: a Must language has to be named in a release; the profile's switch lets MULTi
  // releases that name no language count, for trackers that label the local dub MULTi.
  test("the MULTi switch sits beside a Must audio language, off by default, and saves with the profile", async ({ page, api }) => {
    await mockEditor(page, api);
    await page.goto("/quality/movie/hd-1080p");
    const row = page.getByTestId("audio-language-row");
    const multi = row.getByRole("checkbox", { name: "MULTi and Dual Audio releases count as having a required language" });
    // No Must, no switch: it changes nothing else.
    await expect(multi).toHaveCount(0);
    await row.getByRole("combobox", { name: "Add an audio language" }).fill("fren");
    await page.getByRole("option", { name: /French/ }).click();
    await expect(multi).toHaveCount(0);
    await row.getByRole("radiogroup", { name: "French audio" }).getByRole("radio", { name: /^Must/ }).click();
    await expect(multi).toBeVisible();
    await expect(multi).toHaveAttribute("aria-checked", "false");
    await expect(multi).toHaveAccessibleDescription(/French ones especially/);
    await multi.click();
    await expect(multi).toHaveAttribute("aria-checked", "true");
    await page.getByRole("button", { name: "Save profile" }).click();
    await expect.poll(() => api.callsTo("PUT", "/api/v1/quality/profiles/7").length).toBe(1);
    const body = api.callsTo("PUT", "/api/v1/quality/profiles/7")[0].body as StoredProfile;
    expect(body.multi_counts_language).toBe(true);
    expect(body.ideal?.language).toEqual({ fr: "must" });
  });

  test("a profile saved with the MULTi switch on opens with it on, and turns it off", async ({ page, api }) => {
    await mockEditor(page, api);
    // Registered after mockEditor, so this answer wins for the profile itself.
    await page.route((u) => u.pathname === "/api/v1/quality/profiles/hd-1080p", (route) =>
      route.request().method() === "GET"
        ? route.fulfill({ json: { ...hd, multi_counts_language: true, ideal: { language: { fr: "must" } } } })
        : route.fallback());
    await page.goto("/quality/movie/hd-1080p");
    const multi = page.getByTestId("audio-language-row").getByRole("checkbox", { name: "MULTi and Dual Audio releases count as having a required language" });
    await expect(multi).toHaveAttribute("aria-checked", "true");
    await multi.click();
    await expect(multi).toHaveAttribute("aria-checked", "false");
    await page.getByRole("button", { name: "Save profile" }).click();
    await expect.poll(() => api.callsTo("PUT", "/api/v1/quality/profiles/7").length).toBe(1);
    const body = api.callsTo("PUT", "/api/v1/quality/profiles/7")[0].body as StoredProfile;
    expect(body.multi_counts_language).toBe(false);
    expect(body.ideal?.language).toEqual({ fr: "must" });
  });

  test("Replace for offers Audio language only, explains it, and saves it (#125)", async ({ page, api }) => {
    await mockEditor(page, api);
    await page.goto("/quality/movie/hd-1080p");
    const upgrades = page.getByRole("button", { name: /^4 · Upgrades/ });
    await expect(upgrades).toContainText("for any improvement");
    await upgrades.click();
    const replaceFor = page.getByRole("combobox", { name: "Replace for" });
    await replaceFor.selectOption("language");
    await expect(page.getByText(/Only a release that matches your Audio language row better/)).toBeVisible();
    await expect(page.getByText(/A higher resolution or better source alone never counts/)).toBeVisible();
    await expect(upgrades).toContainText("for audio language only");
    await page.getByRole("button", { name: "Save profile" }).click();
    await expect.poll(() => api.callsTo("PUT", "/api/v1/quality/profiles/7").length).toBe(1);
    const body = api.callsTo("PUT", "/api/v1/quality/profiles/7")[0].body as StoredProfile;
    expect(body.upgrade_trigger).toBe("language");
  });

  test("Duplicate opens a copy; a failed one says so in a toast", async ({ page, api }) => {
    await mockEditor(page, api);
    await page.goto("/quality");
    await page.getByRole("button", { name: "Duplicate" }).first().click();
    await expect(page).toHaveURL(/\/quality\/movie\/hd-1080p\/copy$/);
    await expect(nameBox(page)).toHaveValue("HD 1080p (copy)");
    await expect(page.getByRole("heading", { name: "New profile" })).toBeVisible();

    await page.goto("/quality");
    await page.getByRole("button", { name: "Duplicate" }).nth(1).click();
    await expect(page.getByText(/Couldn't duplicate Ultra HD: database is locked/)).toBeVisible();
    await expect(page).toHaveURL(/\/quality$/);
  });

  test("Ranking: ordered is the default, classic the rollback, and the other runs alongside", async ({ page }) => {
    // The settings fixture has never saved quality_ranking, as on a fresh install.
    await page.goto("/quality");
    const ranking = page.getByRole("radiogroup", { name: "Ranking" });
    await expect(ranking.getByRole("radio", { name: "Ordered" })).toHaveAttribute("aria-checked", "true");
    await expect(ranking.getByRole("radio", { name: "Classic" })).toHaveAttribute("aria-checked", "false");
    await expect(page.getByText("Classic ranking runs alongside on every automatic pick; nothing to compare yet.")).toBeVisible();
  });
});
