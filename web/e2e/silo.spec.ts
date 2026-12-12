import type { Page } from "@playwright/test";
import { test, expect, type MockedApi } from "./mockApi";
import { connections, jellyfinConnected } from "./fixtures/media";
import { personas } from "./fixtures/users";
import { status } from "./fixtures/system";
import type { MockRoute } from "./fixtures/routes";
import type { ConnectionItem } from "../src/lib/connectionsApi";

// Silo (#135) connects through the Jellyfin slot, by its Jellyfin-compatible API, with one
// more field: Silo's own address. The card's words follow the Server choice, and from then
// on the app names and draws the slot as Silo — the card, the login button and its sheet
// (Quick Connect included: Silo has it). Every call is a fixture; no Silo is contacted.

async function installExtra(page: Page, api: MockedApi, extra: MockRoute[]) {
  await page.route((u) => u.pathname.startsWith("/api/"), async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    for (const r of extra) {
      if (r.method !== req.method()) continue;
      const m = typeof r.path === "string" ? (url.pathname === r.path ? [] : null) : url.pathname.match(r.path);
      if (!m) continue;
      let body: unknown;
      try { body = req.postDataJSON(); } catch { body = req.postData(); }
      api.calls.push({ method: req.method(), path: url.pathname + url.search, body });
      const out = r.respond ? r.respond({ url, params: m.slice(1), body }) : r.body;
      return route.fulfill({ status: r.status ?? 200, contentType: "application/json", body: JSON.stringify(out ?? {}) });
    }
    return route.fallback();
  });
}

test.describe("admin", () => {
  test.use({ persona: "admin" });

  test("the connection card connects Silo: its two addresses, words, test and save", async ({ page, api }) => {
    await page.goto("/settings/connections#jellyfin");
    const jf = page.locator("#jellyfin");
    const form = jf.getByRole("form", { name: "Jellyfin connection" });
    await expect(form).toBeVisible();
    await expect(form.getByLabel("Silo address")).toHaveCount(0);

    await form.getByLabel("Server", { exact: true }).selectOption("silo");
    const silo = jf.getByRole("form", { name: "Silo connection" });
    await expect(silo).toBeVisible();
    await expect(silo.getByText(/Allow Jellyfin apps to connect/)).toBeVisible();
    await expect(silo.getByText("Make one in Silo while signed in as an administrator: in Silo's Settings, open API keys and add one with no scopes. It's never shown again once saved.")).toBeVisible();

    await silo.getByLabel("Jellyfin-compatible API URL").fill("http://silo:8096");
    await silo.getByLabel("API key").fill("sa_silo-key-1");
    // Without Silo's own address the test passes and says what it would add.
    await silo.getByRole("button", { name: "Test" }).click();
    await expect(silo.getByRole("status")).toContainText("✓ Connected to Attic · Silo 12.1.0");
    await expect(silo.getByRole("status")).toContainText("Add Silo's own address too");
    expect(api.callsTo("POST", "/api/v1/jellyfin/test").slice(-1)[0]?.body).toEqual({ server_kind: "silo", url: "http://silo:8096", api_key: "sa_silo-key-1" });

    // The public address follows Silo's own address until it's typed in.
    await silo.getByLabel("Silo address").fill("http://silo:8090");
    await expect(silo.getByLabel("Public address for Watch links")).toHaveValue("http://silo:8090");
    await silo.getByRole("button", { name: "Test" }).click();
    await expect(silo.getByRole("status")).toHaveText("✓ Connected to Attic · Silo 12.1.0");
    expect(api.callsTo("POST", "/api/v1/jellyfin/test").slice(-1)[0]?.body).toEqual({ server_kind: "silo", url: "http://silo:8096", silo_url: "http://silo:8090", api_key: "sa_silo-key-1" });

    await silo.getByRole("button", { name: "Save" }).click();
    await expect(page.getByText("Silo connection saved")).toBeVisible();
    expect(api.callsTo("PUT", "/api/v1/jellyfin")[0].body).toEqual({ server_kind: "silo", url: "http://silo:8096", public_url: "", silo_url: "http://silo:8090", api_key: "sa_silo-key-1" });
    await expect(silo.getByLabel("API key")).toHaveValue("");
    await expect(silo.getByLabel("Silo address")).toHaveValue("http://silo:8090");
    expect(await page.content()).not.toContain("sa_silo-key-1");
  });

  test("a connected Silo is named and drawn as Silo, and a new Silo address asks for the key again", async ({ page, api }) => {
    const siloOn: ConnectionItem = {
      kind: "jellyfin", ref: "default", card: "jellyfin", name: "Silo", subtitle: "http://silo:8096", configured: true, enabled: true,
      state: "ok", testable: true, used_for: ["watch", "library"],
    };
    await installExtra(page, api, [
      { method: "GET", path: "/api/v1/status", body: { ...status(personas.admin), jellyfin_server_kind: "silo" } },
      { method: "GET", path: "/api/v1/jellyfin", body: { ...jellyfinConnected, server_kind: "silo", url: "http://silo:8096", public_url: "", silo_url: "http://silo:8090", version: "12.1.0" } },
      {
        method: "GET", path: "/api/v1/connections",
        body: { sections: connections.sections.map((s) => s.id !== "other" ? s : { ...s, items: [siloOn, ...s.items.filter((x) => x.kind !== "jellyfin")] }) },
      },
    ]);
    await page.goto("/settings/connections");
    const card = page.locator("#jellyfin");
    await expect(card.getByText("Attic · Silo 12.1.0")).toBeVisible();
    await expect(card.getByRole("list", { name: "What Arrmada uses Silo for" })).toHaveText("Watch linksLibrary updates");
    await expect(card.getByText("Jellyfin", { exact: true })).toHaveCount(0);

    await card.getByRole("button", { name: "Edit" }).click();
    const form = card.getByRole("form", { name: "Silo connection" });
    await expect(form.getByLabel("Server", { exact: true })).toHaveValue("silo");
    await expect(form.getByLabel("Silo address")).toHaveValue("http://silo:8090");
    await expect(form.getByLabel("Public address for Watch links")).toHaveValue("http://silo:8090");
    // The key goes to Silo's own address too, so moving it asks for the key.
    await form.getByLabel("Silo address").fill("http://other-silo:8090");
    await expect(form.getByText(/New address: enter its API key/)).toBeVisible();
    await expect(form.getByRole("button", { name: "Save" })).toBeDisabled();
  });
});

test.describe("login page", () => {
  test.use({ persona: "requester" });

  test("Sign in with Silo: profiles by name#profile, and Quick Connect approved in Silo", async ({ page, api }) => {
    await installExtra(page, api, [
      { method: "GET", path: "/api/v1/auth/me", status: 401, body: { status: "error", message: "authentication required" } },
      { method: "GET", path: "/api/v1/status", body: { ...status(personas.requester), authenticated: false, plex_login: false, jellyfin_login: true, jellyfin_quickconnect: true, jellyfin_server_kind: "silo" } },
      { method: "POST", path: "/api/v1/auth/jellyfin", body: { user: personas.requester.user } },
      { method: "POST", path: "/api/v1/auth/jellyfin/quickconnect", body: { id: "qc-1", code: "482913" } },
      { method: "GET", path: /^\/api\/v1\/auth\/jellyfin\/quickconnect\/qc-1$/, body: { pending: true } },
    ]);
    await page.addInitScript(() => { if (!sessionStorage.getItem("e2e-once")) { sessionStorage.setItem("e2e-once", "1"); sessionStorage.setItem("arrmada.next", "/requests"); } });
    await page.goto("/");
    await expect(page.getByRole("button", { name: "Sign in with Jellyfin" })).toHaveCount(0);
    await page.getByRole("button", { name: "Sign in with Silo" }).click();
    const sheet = page.getByRole("dialog", { name: "Sign in with Silo" });
    await expect(sheet).toBeVisible();
    await expect(sheet.getByText("For one of your profiles, add it after a #, like alice#Kids.")).toBeVisible();

    await sheet.getByRole("button", { name: "Use Quick Connect" }).click();
    await expect(sheet.getByText("482913")).toBeVisible();
    await expect(sheet.getByText(/Approve this code in a Silo app, or on your Silo server's \/activate page/)).toBeVisible();
    await sheet.getByRole("button", { name: "Use a password instead" }).click();

    await sheet.getByLabel("Silo username").fill("alice#Kids");
    await sheet.getByLabel("Password").fill("kid-password");
    await sheet.getByRole("button", { name: "Sign in", exact: true }).click();
    await expect(page).toHaveURL(/\/requests$/, { timeout: 10_000 });
    const posts = api.callsTo("POST", "/api/v1/auth/jellyfin").filter((c) => c.path === "/api/v1/auth/jellyfin");
    expect(posts.map((c) => c.body)).toEqual([{ username: "alice#Kids", password: "kid-password" }]);
  });
});
