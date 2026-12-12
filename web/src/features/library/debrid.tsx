import type { ReactNode } from "react";
import {
  SERVED_HINT, cachedFiles, cachedLocalFiles, debridActive, debridApi, debridSize, fullyCached, onTorBox, partlyCached, servedFiles, sizeOnDisk, storedSize,
  type DebridLibrary, type DebridTitle,
} from "../../lib/debridApi";
import { CloudIcon } from "../../components/DebridPanel";
import { useMe } from "../../lib/me";
import { useQuery } from "../../lib/query";
import { POSTER_CHIP_BG } from "../../ui";
import type { LibraryConfig, LibraryItem } from "./types";

// The TorBox (debrid) indicator on the Movies and TV lists. Two kinds of file, never
// confused: served from TorBox (a link into the mount, no local file: a cloud, in TorBox's
// blue) and cached on TorBox (still on disk, and TorBox has it too: the "TB" badge, green).
// A poster gets a cloud badge and/or the TB badge; the table's TorBox column says
// "On TorBox 20 · Cached 40 /472"; its Size column is the size on disk with what plays from
// TorBox beside it (and sorts by the size on disk); the "On TorBox", "Fully cached on TorBox"
// and "Partly cached on TorBox" filters; and the totals above the list. Information only.
// While debrid is off none of it exists: the list isn't fetched and the config is returned
// untouched.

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

/** "All 3 files", "2 of 5 files": what a title's cached badge and cell say. Served files are
 * counted apart (servedTitleText), so this counts files cached but still on disk. */
export function cachedTitleText(t?: DebridTitle): string {
  const n = cachedLocalFiles(t);
  if (!t || n === 0) return "";
  if (n >= t.files) return t.files === 1 ? "Cached on TorBox, still on disk" : `All ${t.files} files cached on TorBox, still on disk`;
  return `${n} of ${t.files} files cached on TorBox, still on disk`;
}

/** "All 327 files play from TorBox; no local file", "20 of 472 files play from TorBox…". */
export function servedTitleText(t?: DebridTitle): string {
  const n = servedFiles(t);
  if (!t || n === 0) return "";
  if (n >= t.files) return t.files === 1 ? SERVED_HINT : `All ${t.files} files play from TorBox; no local file.`;
  return `${n} of ${t.files} files play from TorBox; no local file.`;
}

/** The poster's cloud: the title plays from TorBox, whole ("☁" alone) or in part ("☁ 20/472"). */
function ServedBadge({ t }: { t?: DebridTitle }) {
  const n = servedFiles(t);
  if (!t || n === 0) return null;
  const what = servedTitleText(t);
  return (
    <span data-testid="served-badge" role="img" aria-label={what} title={what} className="inline-flex items-center gap-0.5 rounded px-1 py-px font-mono text-xs font-bold leading-[1.4]" style={{ background: POSTER_CHIP_BG, color: POSTER_CLOUD }}>
      <CloudIcon size={12} />
      {n >= t.files ? "TB" : `${n}/${t.files}`}
    </span>
  );
}

/** The poster's "TB" badge: files cached on TorBox but still on disk. */
function TorBoxBadge({ t }: { t?: DebridTitle }) {
  const n = cachedLocalFiles(t);
  if (!t || n === 0) return null;
  const what = cachedTitleText(t);
  return (
    <span data-testid="cached-badge" role="img" aria-label={what} title={what} className="rounded px-1 py-px font-mono text-xs font-bold leading-[1.4]" style={{ background: POSTER_CHIP_BG, color: "#fff" }}>
      {n >= t.files ? "TB" : `TB ${n}/${t.files}`}
    </span>
  );
}

// TorBox's blue on the dark poster chip (it is dark in both themes): the dark theme's
// --cloud-text, 9.7:1 there.
const POSTER_CLOUD = "#8cbbe6";

/** The table's TorBox cell: "On TorBox 327/327", "Cached 9/472", "On TorBox 20 · Cached 40 /472". */
function TorBoxCell({ t }: { t?: DebridTitle }) {
  const served = servedFiles(t);
  const cached = cachedLocalFiles(t);
  if (!t || (served === 0 && cached === 0)) return <span className="text-xs text-ink-faint">—</span>;
  const words = [servedTitleText(t), cachedTitleText(t)].filter(Boolean).join(" ");
  const of = <span className="text-ink-dim">/{t.files}</span>;
  return (
    <span data-testid="torbox-cell" className="font-mono text-xs" title={words}>
      {served > 0 && (
        <span className="whitespace-nowrap font-semibold" style={{ color: "var(--cloud-text)" }}>
          <CloudIcon size={12} className="mr-1 inline-block align-[-2px]" />On TorBox {served}{cached === 0 && of}
        </span>
      )}
      {served > 0 && cached > 0 && <span className="text-ink-faint"> · </span>}
      {cached > 0 && (
        <span className="whitespace-nowrap" style={{ color: "var(--good-text)" }}>
          Cached {cached}{of}{t.exact_bytes && served === 0 ? ` · ${debridSize(t.exact_bytes)}` : ""}
        </span>
      )}
      <span className="sr-only">: {words}</span>
    </span>
  );
}

/** The table's Size cell with TorBox on: on disk, and under it what plays from TorBox. */
function SizeCell({ size, t }: { size: number; t?: DebridTitle }) {
  const served = t?.served_bytes ?? 0;
  if (served <= 0) return <>{size > 0 ? storedSize(size) : "—"}</>;
  return (
    <span data-testid="size-cell" className="whitespace-nowrap" title={`${storedSize(sizeOnDisk(size, t))} on disk; ${storedSize(served)} plays from TorBox (no local file)`}>
      {storedSize(sizeOnDisk(size, t))}
      <span className="sr-only"> on disk,</span>
      <span className="block text-2xs" style={{ color: "var(--cloud-text)" }}>
        <CloudIcon size={10} className="mr-0.5 inline-block align-[-1px]" />{storedSize(served)} on TorBox
      </span>
    </span>
  );
}

const SIZE_TITLE = "Size on disk; what plays from TorBox is shown beside it. Sorting goes by the size on disk.";

/** config with the indicator added, or config itself when lib is null (debrid off). */
export function withDebrid<T extends LibraryItem>(config: LibraryConfig<T>, lib: DebridLibrary | null): LibraryConfig<T> {
  if (!lib) return config;
  const badges = config.card.badges;
  const sizeOf = (sort: ((item: T) => unknown) | undefined, item: T) => {
    const v = sort?.(item);
    return typeof v === "number" ? v : 0;
  };
  return {
    ...config,
    filters: [
      ...config.filters,
      {
        key: "torbox-served", label: "On TorBox", match: (item) => onTorBox(titleOf(lib, item)),
        title: "Plays from TorBox: at least one of its files is served from TorBox, with no local file",
      },
      {
        key: "torbox", label: "Fully cached on TorBox", match: (item) => fullyCached(titleOf(lib, item)),
        title: "Every file of it is on TorBox in some form: served from TorBox already, or still on disk and cached on TorBox (the same torrent it was imported from, or another release)",
      },
      {
        key: "torbox-partly", label: "Partly cached on TorBox", match: (item) => partlyCached(titleOf(lib, item)),
        title: "Some of its files are on TorBox in some form (served from TorBox, or cached exactly or as another release), but not all of them",
      },
    ],
    columns: [
      ...config.columns.map((c) => {
        if (c.key !== "size") return c;
        // The size on disk: Size less what plays from TorBox, so "biggest first" is still
        // the biggest local titles.
        const disk = (item: T) => sizeOnDisk(sizeOf(c.sort, item), titleOf(lib, item)) || undefined;
        return { ...c, title: SIZE_TITLE, sort: disk, cell: (item: T) => <SizeCell size={sizeOf(c.sort, item)} t={titleOf(lib, item)} /> };
      }),
      {
        key: "torbox", label: "TorBox",
        title: "On TorBox: files served from TorBox (no local file). Cached: files still on disk that TorBox has too (exactly or another release), with the size cached exactly",
        sort: (item) => { const t = titleOf(lib, item); return t && cachedFiles(t) > 0 ? servedFiles(t) * 1e15 + (t.exact_bytes || 0) : undefined; }, descFirst: true,
        cell: (item) => <TorBoxCell t={titleOf(lib, item)} />,
      },
    ],
    sorts: config.sorts.map((so) => {
      if (so.key !== "size" || !so.value) return so;
      const value = so.value;
      return { ...so, label: "Size on disk", value: (item: T) => sizeOnDisk(sizeOf(value, item), titleOf(lib, item)) || undefined };
    }),
    tableMinWidth: config.tableMinWidth + 160,
    card: {
      ...config.card,
      badges: (item) => (
        <>
          {badges?.(item)}
          <ServedBadge t={titleOf(lib, item)} />
          <TorBoxBadge t={titleOf(lib, item)} />
        </>
      ),
    },
  };
}

/** The totals above the list: what could be served from TorBox, and what is. */
export function DebridTotal({ lib, noun }: { lib: DebridLibrary | null; noun: { one: string; many: string } }): ReactNode {
  if (!lib) return null;
  const all = Object.values(lib.titles);
  const n = all.filter((t) => t.exact > 0).length;
  const full = all.filter((t) => fullyCached(t)).length;
  const part = all.filter((t) => partlyCached(t)).length;
  const served = all.filter((t) => onTorBox(t));
  const servedBytes = lib.served_bytes ?? served.reduce((b, t) => b + (t.served_bytes ?? 0), 0);
  return (
    <div className="mb-3 text-sm text-ink-dim">
      <div data-testid="debrid-total">
        Could be served from TorBox: <b className="font-semibold text-ink">{debridSize(lib.exact_bytes)}</b>
        {" "}({n} {n === 1 ? noun.one : noun.many} with files cached exactly)
        {(full > 0 || part > 0) && <span data-testid="debrid-total-split"> · {full} fully cached, {part} partly</span>}
        {!lib.last_sweep && <span className="text-ink-faint"> · the first library check hasn&apos;t finished yet</span>}
      </div>
      {served.length > 0 && (
        <div data-testid="debrid-served-total" className="mt-0.5 flex items-center gap-1">
          <span style={{ color: "var(--cloud-text)" }}><CloudIcon size={13} /></span>
          <span>
            Served from TorBox: <b className="font-semibold text-ink">{served.length} {served.length === 1 ? noun.one : noun.many}, {storedSize(servedBytes)}</b>
            <span className="text-ink-faint"> (no local file)</span>
          </span>
        </div>
      )}
    </div>
  );
}
