import AxeBuilder from "@axe-core/playwright";
import type { Page } from "@playwright/test";
import { test, expect, type MockedApi } from "./mockApi";
import { personas, type Persona } from "./fixtures/users";
import { mockDebridOn, mockDebridServed } from "./fixtures/debrid";
import { mockUsenet, SAB_ID } from "./fixtures/usenet";
import { STAFF_PAGES, REQUESTER_PAGES, PAGE_EXTRA } from "./fixtures/pages";
import { busy as runningBusy } from "./fixtures/runningJobs";

// The colour-contrast guard: every staff page and Settings section, the requester's own
// pages and a few dialogs, in both themes, checked with axe's color-contrast rule (WCAG
// AA: 4.5:1 for body text, 3:1 for large text). It runs at 1440 and 375 px through the
// contrast-1440 / contrast-375 projects in playwright.config.ts.
//
// A failure lists each unreadable element with its colours and ratio. Fix it at the
// token (index.css) or by using a stronger one (ink-dim, not ink-faint, for words people
// need to read) — never by excluding the element here.

// setup answers extra endpoints before the page loads (a usenet client, say); label names
// a variant of a page the list already has.
type Shot = { persona: Persona; path: string; open?: (page: Page) => Promise<void>; setup?: (page: Page, api: MockedApi) => Promise<void>; label?: string };

const shots: Shot[] = [
  ...STAFF_PAGES.map((path) => ({ persona: "admin" as const, path })),
  ...REQUESTER_PAGES.map((path) => ({ persona: "requester" as const, path })),
  // The setup wizard's first step (Run setup again): the keys, required and optional.
  { persona: "admin", path: "/setup" },
  // Its Media server step with both servers picked (a plex.tv return address opens that
  // step; a PIN this tab didn't start is ignored), and Media servers with Jellyfin connected.
  {
    persona: "admin",
    path: "/setup?plexpin=0",
    open: async (page) => {
      await page.getByRole("group", { name: "Which media server do you use?" }).getByText("Both", { exact: true }).click();
      await page.getByRole("checkbox", { name: "Let family sign in with Jellyfin" }).check();
    },
  },
  { persona: "admin", path: "/settings/media-servers#jellyfin-server" },
  // A season whose files carry audio-language badges in each fit colour (issue #12).
  { persona: "admin", path: "/series/1?season=1", label: "audio languages" },
  // The sidebar as a phone's drawer (its foot: the account row and the version badge
  // with its update dot). On a desktop it's always open and every page above covers it.
  {
    persona: "admin",
    path: "/activity/queue",
    open: async (page) => {
      if ((page.viewportSize()?.width ?? 1440) < 1024) await page.getByRole("button", { name: /^Open menu/ }).click();
      await expect(page.getByTestId("version-badge").getByRole("link")).toBeVisible();
    },
  },
  // The sidebar's running-jobs list, opened: running rows with their bars, one waiting,
  // a scheduled task (in the phone's drawer at 375 px).
  {
    persona: "admin",
    path: "/movies",
    label: "running jobs",
    setup: async (page) => {
      await page.route((u) => u.pathname === "/api/v1/jobs" && u.searchParams.get("status") === "queued,running",
        (route) => route.fulfill({ contentType: "application/json", body: JSON.stringify(runningBusy) }));
    },
    open: async (page) => {
      if ((page.viewportSize()?.width ?? 1440) < 1024) await page.getByRole("button", { name: /^Open menu/ }).click();
      await page.getByTestId("running-jobs").getByRole("button", { name: /^Background jobs:/ }).click();
      await expect(page.getByTestId("running-jobs").getByRole("listitem")).toHaveCount(4);
    },
  },
  // Dialogs, sheets and menus: what opens on top of a page is drawn on other surfaces.
  { persona: "requester", path: "/discover/movie/1001" },
  { persona: "admin", path: "/requests?tab=active&type=movie&id=2" },
  {
    persona: "admin",
    path: "/movies/1",
    open: async (page) => {
      await page.getByRole("button", { name: /^more/i }).first().click();
    },
  },
  {
    persona: "admin",
    path: "/movies",
    open: async (page) => {
      await page.getByRole("button", { name: "+ Add movie" }).click();
      await expect(page.getByRole("dialog")).toBeVisible();
    },
  },
  {
    persona: "admin",
    path: "/series",
    open: async (page) => {
      await page.getByRole("button", { name: /^Actions for / }).first().click();
      await page.getByRole("menuitem", { name: "Remove…" }).click();
      await expect(page.getByRole("dialog")).toBeVisible();
    },
  },
  {
    persona: "requester",
    path: "/discover",
    open: async (page) => {
      await page.getByRole("button", { name: /account|deckhand/i }).first().click();
    },
  },
  // Usenet: the SABnzbd card opened, the queue's usenet rows (Downloading and Finishing)
  // and the network preference.
  {
    persona: "admin",
    path: "/settings/connections",
    label: "SABnzbd card",
    setup: (page, api) => mockUsenet(page, api),
    open: async (page) => {
      await page.locator(`#download_client-${SAB_ID}`).getByRole("button", { name: "Edit" }).click();
      await expect(page.getByRole("region", { name: "SABnzbd" })).toBeVisible();
    },
  },
  { persona: "admin", path: "/activity/queue", label: "usenet", setup: (page, api) => mockUsenet(page, api) },
  { persona: "admin", path: "/activity/queue?show=finishing", label: "usenet", setup: (page, api) => mockUsenet(page, api) },
  { persona: "admin", path: "/settings/downloads", label: "usenet", setup: (page, api) => mockUsenet(page, api) },
  // Debrid (TorBox) switched on: the list badges and total, a season's chips and the
  // TorBox panel, and the Settings card.
  { persona: "admin", path: "/movies", label: "debrid on", setup: (page) => mockDebridOn(page, personas.admin) },
  { persona: "admin", path: "/series/1?season=1", label: "debrid on", setup: (page) => mockDebridOn(page, personas.admin) },
  { persona: "admin", path: "/movies/1", label: "debrid on", setup: (page) => mockDebridOn(page, personas.admin) },
  { persona: "admin", path: "/settings/connections#debrid", label: "debrid on", setup: (page) => mockDebridOn(page, personas.admin) },
  // Files served from TorBox (the cloud, in TorBox's blue): a season's cards, chips and the
  // header's split size, a film's file panel, and the lists' badges, columns and totals.
  { persona: "admin", path: "/series/1?season=1", label: "served from TorBox", setup: (page) => mockDebridServed(page, personas.admin) },
  { persona: "admin", path: "/movies/1", label: "served from TorBox", setup: (page) => mockDebridServed(page, personas.admin) },
  { persona: "admin", path: "/series", label: "served from TorBox", setup: (page) => mockDebridServed(page, personas.admin) },
  {
    persona: "admin",
    path: "/series",
    label: "served from TorBox, table",
    setup: (page) => mockDebridServed(page, personas.admin),
    open: async (page) => {
      // A phone has no table: its grid is the other shot.
      const table = page.getByRole("button", { name: "table", exact: true });
      if (!(await table.isVisible())) return;
      await table.click();
      await expect(page.getByTestId("torbox-cell").first()).toBeVisible();
    },
  },
  {
    persona: "admin",
    path: "/movies",
    label: "served from TorBox, table",
    setup: (page) => mockDebridServed(page, personas.admin),
    open: async (page) => {
      // A phone has no table: its grid is the other shot.
      const table = page.getByRole("button", { name: "table", exact: true });
      if (!(await table.isVisible())) return;
      await table.click();
      await expect(page.getByTestId("size-cell").first()).toBeVisible();
    },
  },
  // The command palette: groups, posters, the highlighted row and the matched letters.
  {
    persona: "admin",
    path: "/movies",
    label: "palette",
    open: async (page) => {
      // The shortcut works once the shell's palette host is up; press until it opens.
      const dialog = page.getByRole("dialog", { name: "Search" });
      await expect(async () => {
        if (!(await dialog.isVisible())) await page.keyboard.press("Control+K");
        await expect(dialog).toBeVisible({ timeout: 500 });
      }).toPass();
      await dialog.getByRole("combobox").fill("the");
      await expect(page.getByRole("dialog", { name: "Search" }).getByRole("group", { name: "Library" })).toBeVisible();
    },
  },
  {
    persona: "requester",
    path: "/discover",
    label: "palette",
    open: async (page) => {
      await page.getByRole("button", { name: "Search everything" }).click();
      await expect(page.getByRole("dialog", { name: "Search" }).getByRole("group", { name: "Pages and settings" })).toBeVisible();
    },
  },
];

// The open list of a native <select> is drawn by the browser outside the page, so axe
// never sees it. Its options take their colours from CSS (index.css gives every option
// the panel and ink), so check what each option computes to instead.
async function optionContrast(page: Page) {
  return page.evaluate(() => {
    const rgb = (s: string) => (s.match(/[\d.]+/g) ?? []).map(Number);
    const lum = ([r, g, b]: number[]) => {
      const ch = (v: number) => ((v /= 255) <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4);
      return 0.2126 * ch(r) + 0.7152 * ch(g) + 0.0722 * ch(b);
    };
    const out: string[] = [];
    for (const o of Array.from(document.querySelectorAll("select option, select optgroup"))) {
      const cs = getComputedStyle(o);
      const fg = rgb(cs.color);
      const bg = rgb(cs.backgroundColor);
      if (bg.length === 4 && bg[3] === 0) {
        out.push(`${o.textContent?.trim()} — transparent background`);
        continue;
      }
      const [hi, lo] = [lum(fg), lum(bg)].sort((a, b) => b - a);
      const ratio = (hi + 0.05) / (lo + 0.05);
      const need = (o as HTMLOptionElement).disabled ? 3 : 4.5;
      if (ratio < need) out.push(`${o.textContent?.trim()} — ${cs.color} on ${cs.backgroundColor} = ${ratio.toFixed(2)}`);
    }
    return out;
  });
}

// Hover-only overlays (a card's quick Request) sit on a poster image that axe can't
// read; it reports those as "incomplete", not as violations, so nothing is skipped here.
async function audit(page: Page) {
  const res = await new AxeBuilder({ page }).withRules(["color-contrast"]).analyze();
  return res.violations.flatMap((v) =>
    v.nodes.map((n) => {
      const d = (n.any[0]?.data ?? {}) as { fgColor?: string; bgColor?: string; contrastRatio?: number; expectedContrastRatio?: string; fontSize?: string; fontWeight?: string };
      return `${n.target.join(" ")} — ${d.fgColor} on ${d.bgColor} = ${d.contrastRatio} (needs ${d.expectedContrastRatio}, ${d.fontSize} ${d.fontWeight}) — ${n.html.slice(0, 140)}`;
    }),
  );
}

for (const theme of ["dark", "light"] as const) {
  for (const { persona, path, open, setup, label } of shots) {
    test.describe(`${theme} ${persona}`, () => {
      test.use({ persona });
      test(`${path}${label ? ` (${label})` : open ? " (dialog)" : ""}`, async ({ page, api }) => {
        await page.addInitScript((t) => localStorage.setItem("arrmada.theme", t), theme);
        if (setup) await setup(page, api);
        const extra = PAGE_EXTRA[path];
        if (extra) {
          await page.route((u) => u.pathname.startsWith("/api/"), (r) => {
            const key = `${r.request().method()} ${new URL(r.request().url()).pathname}`;
            return key in extra ? r.fulfill({ json: extra[key] }) : r.fallback();
          });
        }
        await page.goto(path);
        await expect(page.getByRole("heading").first()).toBeVisible();
        await api.quiet();
        if (open) {
          await open(page);
          await api.quiet();
        }
        // Entrance transitions would have axe measure a half-faded colour.
        await page.addStyleTag({ content: "*,*::before,*::after{transition:none!important;animation:none!important}" });
        expect.soft(await audit(page), "text below WCAG AA contrast").toEqual([]);
        expect.soft(await optionContrast(page), "select options below WCAG AA contrast").toEqual([]);
      });
    });
  }
}
