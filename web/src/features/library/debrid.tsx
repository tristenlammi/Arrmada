import type { ReactNode } from "react";
import { cachedFiles, debridActive, debridApi, debridSize, fullyCached, partlyCached, titleCacheLabel, type DebridLibrary, type DebridTitle } from "../../lib/debridApi";
import { useMe } from "../../lib/me";
import { useQuery } from "../../lib/query";
import { POSTER_CHIP_BG } from "../../ui";
import type { LibraryConfig, LibraryItem } from "./types";

// The TorBox (debrid) cache indicator on the Movies and TV lists: a badge on each title
// with files on TorBox (cached exactly, or another release of them), the "Fully cached on
// TorBox" and "Partly cached on TorBox" filters, a table column, and the "could be served
// from TorBox" total. Information only. While debrid is off none of it exists: the list
// isn't fetched and the config is returned untouched.

/** The list's indicator, or null while debrid is off (or before it has loaded). */
export function useDebridLibrary(kind: "movies" | "series"): DebridLibrary | null {
  const { debrid } = useMe();
  const on = debridActive(debrid);
  const q = useQuery(`debrid.${kind}`, kind === "movies" ? debridApi.movies : debridApi.series, { enabled: on, staleMs: 60_000 });
  return on && q.data ? q.data : null;
}

function titleOf<T extends LibraryItem>(lib: DebridLibrary, item: T): DebridTitle | undefined {
  return lib.titles[String(item.id)];
}

/** "All 3 files", "2 of 5 files": what a title's badge and cell say. */
export function cachedTitleText(t?: DebridTitle): string {
  const n = cachedFiles(t);
  if (!t || n === 0) return "";
  if (n >= t.files) return t.files === 1 ? "Cached on TorBox" : `All ${t.files} files cached on TorBox`;
  return `${n} of ${t.files} files cached on TorBox`;
}

function TorBoxBadge({ t }: { t?: DebridTitle }) {
  const kind = titleCacheLabel(t);
  if (!kind) return null;
  const what = cachedTitleText(t);
  return (
    <span role="img" aria-label={what} title={what} className="rounded px-1 py-px font-mono text-xs font-bold leading-[1.4]" style={{ background: POSTER_CHIP_BG, color: "#fff" }}>
      {kind === "all" ? "TB" : `TB ${cachedFiles(t)}/${t?.files}`}
    </span>
  );
}

/** config with the indicator added, or config itself when lib is null (debrid off). */
export function withDebrid<T extends LibraryItem>(config: LibraryConfig<T>, lib: DebridLibrary | null): LibraryConfig<T> {
  if (!lib) return config;
  const badges = config.card.badges;
  return {
    ...config,
    filters: [
      ...config.filters,
      {
        key: "torbox", label: "Fully cached on TorBox", match: (item) => fullyCached(titleOf(lib, item)),
        title: "Every file of it is on TorBox: cached exactly (the same torrent it was imported from), another release of it cached, or served from TorBox already",
      },
      {
        key: "torbox-partly", label: "Partly cached on TorBox", match: (item) => partlyCached(titleOf(lib, item)),
        title: "Some of its files are on TorBox (cached exactly or another release), but not all of them",
      },
    ],
    columns: [
      ...config.columns,
      {
        key: "torbox", label: "TorBox", title: "Files on TorBox (cached exactly or another release), and the size cached exactly",
        sort: (item) => titleOf(lib, item)?.exact_bytes || undefined, descFirst: true,
        cell: (item) => {
          const t = titleOf(lib, item);
          const n = cachedFiles(t);
          return t && n > 0
            ? <span className="font-mono text-xs" style={{ color: "var(--good-text)" }} title={cachedTitleText(t)}>{n}/{t.files}{t.exact_bytes ? ` · ${debridSize(t.exact_bytes)}` : ""}</span>
            : <span className="text-xs text-ink-faint">—</span>;
        },
      },
    ],
    tableMinWidth: config.tableMinWidth + 120,
    card: {
      ...config.card,
      badges: (item) => (
        <>
          {badges?.(item)}
          <TorBoxBadge t={titleOf(lib, item)} />
        </>
      ),
    },
  };
}

/** The "could be served from TorBox" line above the list. */
export function DebridTotal({ lib, noun }: { lib: DebridLibrary | null; noun: { one: string; many: string } }): ReactNode {
  if (!lib) return null;
  const all = Object.values(lib.titles);
  const n = all.filter((t) => t.exact > 0).length;
  const full = all.filter((t) => fullyCached(t)).length;
  const part = all.filter((t) => partlyCached(t)).length;
  return (
    <div data-testid="debrid-total" className="mb-3 text-sm text-ink-dim">
      Could be served from TorBox: <b className="font-semibold text-ink">{debridSize(lib.exact_bytes)}</b>
      {" "}({n} {n === 1 ? noun.one : noun.many} with files cached exactly)
      {(full > 0 || part > 0) && <span data-testid="debrid-total-split"> · {full} fully cached, {part} partly</span>}
      {!lib.last_sweep && <span className="text-ink-faint"> · the first library check hasn&apos;t finished yet</span>}
    </div>
  );
}
