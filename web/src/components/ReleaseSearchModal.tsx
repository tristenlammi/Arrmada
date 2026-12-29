import { Suspense, lazy, useEffect, useId, useMemo, useState, type ReactNode } from "react";
import { releaseErrorMessage, type RankedRelease, type ReleaseList } from "../lib/api";
import { formatReleaseAge } from "../lib/format";
import { Button, IconButton, Modal, StatusChip } from "../ui";
import { IndexerIssues, emptyReleasesMessage } from "./IndexerIssues";
import { ReleaseExplain } from "./ReleaseExplain";
import { ReleaseFilter, matchesWords } from "./ReleaseFilter";
import { UsenetChip } from "./UsenetChip";
import { isUsenetRelease, noClientFor } from "../lib/network";
import { isAdmin, useMe } from "../lib/me";
import { debridActive } from "../lib/debridApi";
import type { PickerKind } from "../lib/torboxPicker";

// TorBox's section (docs/debrid.md, "Choosing a TorBox release yourself"): loaded only for
// an admin while TorBox is on or paused, so everyone else's modal is exactly as it was.
const TorBoxSection = lazy(() => import("./TorBoxPicker"));

// --- release metadata parsing (resolution + notable features live in summary/title) ---
type SortKey = "best" | "size" | "bitrate" | "seeders" | "smallest" | "newest";
const SORTS: { key: SortKey; label: string }[] = [
  { key: "best", label: "Best match" },
  { key: "bitrate", label: "Highest bitrate" },
  { key: "size", label: "Largest" },
  { key: "smallest", label: "Smallest" },
  { key: "seeders", label: "Most seeders" },
  { key: "newest", label: "Newest" },
];
// published is a release's posting time for sorting; an undated one sorts last.
function published(r: RankedRelease): number {
  const t = r.published_at ? Date.parse(r.published_at) : NaN;
  return Number.isFinite(t) ? t : -Infinity;
}
const RES_ORDER = ["4K", "1080p", "720p", "SD"];
function resOf(rel: RankedRelease): string {
  const s = `${rel.summary} ${rel.title}`;
  if (/2160p|\b4k\b|\buhd\b/i.test(s)) return "4K";
  if (/1080p/i.test(s)) return "1080p";
  if (/720p/i.test(s)) return "720p";
  return "SD";
}
const FEATURES: { key: string; label: string; re: RegExp }[] = [
  { key: "dv", label: "Dolby Vision", re: /dolby ?vision|\bdo?vi\b|\bdv\b/i },
  { key: "hdr", label: "HDR", re: /\bhdr\b|hdr10/i },
  { key: "atmos", label: "Atmos", re: /atmos/i },
  { key: "truehd", label: "TrueHD", re: /true ?hd/i },
  { key: "dts", label: "DTS", re: /\bdts(-? ?(hd|x|es|ma))?\b/i },
  { key: "hevc", label: "x265 / HEVC", re: /x265|hevc|h\.? ?265/i },
  { key: "av1", label: "AV1", re: /\bav1\b/i },
];
// A release has one video codec, so picking both means either will do.
const CODEC_KEYS = ["hevc", "av1"];
function hasFeats(have: Set<string>, want: Set<string>): boolean {
  const codecs = CODEC_KEYS.filter((k) => want.has(k));
  return (codecs.length === 0 || codecs.some((k) => have.has(k))) &&
    [...want].every((k) => CODEC_KEYS.includes(k) || have.has(k));
}
function featsOf(rel: RankedRelease): Set<string> {
  const s = `${rel.summary} ${rel.title}`;
  return new Set(FEATURES.filter((f) => f.re.test(s)).map((f) => f.key));
}
function sortBitrate(r: RankedRelease): number {
  return r.bitrate_mbps ?? r.size_gb; // bitrate ∝ size for one title; fall back to size when absent
}

// ReleaseSearchModal is the shared "search indexers" experience for both movies and
// series. The caller supplies how to fetch releases (scoped however it likes) and how
// to grab one; an optional onBlock enables the blocklist-and-retry action (movies).
export function ReleaseSearchModal({
  title,
  subtitle,
  tabs,
  tab,
  onTab,
  fetchReleases,
  onGrab,
  onBlock,
  onClose,
  audio,
  header,
  rowExtra,
  emptyMessage,
  torbox,
  typedSearch,
}: {
  // typedSearch: offer a search by the person's own words; fetchReleases then gets them.
  typedSearch?: boolean;
  // torbox: the title this search is for, a film's track, a season or a whole show; with
  // it, an admin sees the TorBox section (the releases TorBox has cached) while TorBox is
  // on (paused: read only). onPicked runs when a pick from it finishes.
  torbox?: { kind: PickerKind; id: number; onPicked?: () => void };
  // header renders above the results once a search has answered; rowExtra under each
  // release; emptyMessage replaces the "nothing found" line — "Find a smaller release" uses
  // them to show the file being replaced and why each release qualifies.
  header?: (list: ReleaseList) => ReactNode;
  rowExtra?: (rel: RankedRelease) => ReactNode;
  emptyMessage?: (list: ReleaseList) => string;
  title: string;
  subtitle?: string;
  // audio: a music album's search. There are no resolutions, video features or bitrates
  // to filter or sort by, and an album's size reads better in MB.
  audio?: boolean;
  // Optional scopes rendered as tabs (a show's seasons); switching one re-runs the
  // search, and the caller's fetchReleases reads the active tab.
  tabs?: { key: string; label: string }[];
  tab?: string;
  onTab?: (key: string) => void;
  fetchReleases: (query?: string) => Promise<ReleaseList>;
  onGrab: (rel: RankedRelease) => Promise<void>;
  onBlock?: (rel: RankedRelease) => Promise<void>;
  onClose: () => void;
}) {
  const [list, setList] = useState<ReleaseList | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [grabbed, setGrabbed] = useState<Set<string>>(new Set());
  const [sort, setSort] = useState<SortKey>("best");
  const [resFilter, setResFilter] = useState<Set<string>>(new Set());
  const [featFilter, setFeatFilter] = useState<Set<string>>(new Set());
  const [words, setWords] = useState("");
  const [typed, setTyped] = useState<string | null>(null); // the search box's text; null while it's closed
  const [asked, setAsked] = useState(""); // what the list on show was searched by, "" for the title's own
  const [showOthers, setShowOthers] = useState(false);
  const titleId = useId();
  const { debrid, user } = useMe();
  const showTorBox = !!torbox && isAdmin(user) && debridActive(debrid);

  // Decorate releases with parsed resolution + feature tags once, keeping ranked order as the index.
  const decorated = useMemo(
    () => (list?.releases ?? []).map((rel, i) => ({ rel, i, res: resOf(rel), feats: featsOf(rel) })),
    [list],
  );
  const resAvailable = useMemo(() => (audio ? [] : RES_ORDER.filter((r) => decorated.some((d) => d.res === r))), [decorated, audio]);
  const featAvailable = useMemo(() => (audio ? [] : FEATURES.filter((f) => decorated.some((d) => d.feats.has(f.key)))), [decorated, audio]);
  const view = useMemo(() => {
    const rows = decorated.filter(
      (d) =>
        (resFilter.size === 0 || resFilter.has(d.res)) &&
        hasFeats(d.feats, featFilter) &&
        matchesWords(d.rel, words),
    );
    const cmp: Record<SortKey, (a: typeof rows[number], b: typeof rows[number]) => number> = {
      best: (a, b) => a.i - b.i,
      size: (a, b) => b.rel.size_gb - a.rel.size_gb,
      smallest: (a, b) => a.rel.size_gb - b.rel.size_gb,
      bitrate: (a, b) => sortBitrate(b.rel) - sortBitrate(a.rel),
      seeders: (a, b) => b.rel.seeders - a.rel.seeders,
      newest: (a, b) => (published(b.rel) === published(a.rel) ? a.i - b.i : published(b.rel) > published(a.rel) ? 1 : -1),
    };
    return [...rows].sort(cmp[sort]);
  }, [decorated, resFilter, featFilter, sort, words]);
  // Under the same filters, so a group's name also finds its release here.
  const others = useMemo(
    () => (list?.others ?? []).filter((rel) => (resFilter.size === 0 || resFilter.has(resOf(rel))) && hasFeats(featsOf(rel), featFilter) && matchesWords(rel, words)),
    [list, resFilter, featFilter, words],
  );
  const filtering = resFilter.size > 0 || featFilter.size > 0 || words.trim() !== "";
  const toggle = (set: React.Dispatch<React.SetStateAction<Set<string>>>, key: string) =>
    set((cur) => { const n = new Set(cur); n.has(key) ? n.delete(key) : n.add(key); return n; });

  const run = async (query = asked) => {
    setLoading(true);
    setError(null);
    setAsked(query);
    try {
      setList(await fetchReleases(query || undefined));
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  };
  useEffect(() => {
    run();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tab]);

  const grab = async (rel: RankedRelease) => {
    setBusy(rel.title);
    setError(null);
    try {
      await onGrab(rel);
      setGrabbed((s) => new Set(s).add(rel.title));
    } catch (e) {
      setError(releaseErrorMessage(e));
    } finally {
      setBusy(null);
    }
  };

  const block = onBlock
    ? async (rel: RankedRelease) => {
        setBusy(rel.title);
        try {
          await onBlock(rel);
          await run();
        } catch (e) {
          setError(releaseErrorMessage(e));
        } finally {
          setBusy(null);
        }
      }
    : undefined;

  return (
    <Modal onClose={onClose} labelledBy={titleId} size="xl">
        <div className="mb-3 flex items-start justify-between gap-3">
          <div className="min-w-0">
            <h2 id={titleId} className="m-0 truncate text-lg font-bold">{title}</h2>
            {subtitle && <p className="m-0 mt-0.5 text-sm text-ink-dim">{subtitle}</p>}
          </div>
          <div className="flex flex-none items-center gap-2">
            <Button size="sm" onClick={() => run()} busy={loading} busyLabel="Searching…">Search again</Button>
            <IconButton label="Close" onClick={onClose} className="h-7 w-7 rounded-md text-ink-faint hover:text-[var(--ink)]">✕</IconButton>
          </div>
        </div>
        {tabs && tabs.length > 1 && (
          <div className="mb-3 flex flex-wrap gap-1 border-b pb-2" style={{ borderColor: "var(--line)" }}>
            {tabs.map((t) => {
              const active = t.key === tab;
              return (
                <button key={t.key} onClick={() => onTab?.(t.key)} disabled={loading && !active} className="rounded-md px-2.5 py-1 text-sm font-semibold transition-colors" style={{ background: active ? "var(--accent-soft)" : "transparent", color: active ? "var(--accent-text)" : "var(--ink-dim)", border: `1px solid ${active ? "var(--accent-line)" : "transparent"}` }}>
                  {t.label}
                </button>
              );
            })}
          </div>
        )}
        {typedSearch && (typed === null ? (
          <button onClick={() => setTyped("")} className="mb-3 min-h-[32px] text-sm font-semibold" style={{ color: "var(--accent-text)" }}>Search with your own words</button>
        ) : (
          <form
            className="mb-3 flex flex-wrap items-center gap-2"
            onSubmit={(e) => { e.preventDefault(); if (typed.trim() && !loading) void run(typed.trim()); }}
          >
            <input
              value={typed} onChange={(e) => setTyped(e.target.value)} maxLength={200}
              aria-label="Search the indexers for" placeholder="Exactly what to ask the indexers for"
              className="min-w-0 flex-1 rounded-lg px-3 py-1.5 text-base" style={{ background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" }}
            />
            <Button size="sm" type="submit" disabled={loading || !typed.trim()}>Search</Button>
            <Button size="sm" variant="ghost" type="button" disabled={loading} onClick={() => { setTyped(null); if (asked) void run(""); }}>{asked ? "Back to the usual search" : "Cancel"}</Button>
          </form>
        ))}
        {error && <div className="mb-3 rounded-lg p-2.5 text-sm" style={{ border: "1px solid var(--reject)", color: "var(--reject-text)" }}>{error}</div>}
        {!loading && <IndexerIssues list={list} />}
        {!loading && list && header?.(list)}
        {!loading && list && showTorBox && list.releases.length > 0 && (
          <Suspense fallback={null}>
            <TorBoxSection kind={torbox!.kind} id={torbox!.id} releases={list.releases} onPicked={torbox!.onPicked} />
          </Suspense>
        )}
        {!loading && list && list.releases.length + (list.others?.length ?? 0) > 0 && (
          <div className="mb-3"><ReleaseFilter value={words} onChange={setWords} /></div>
        )}
        {!loading && list && list.releases.length > 0 && (
          <div className="mb-3 flex flex-wrap items-center gap-x-4 gap-y-2 border-b pb-3" style={{ borderColor: "var(--line)" }}>
            {resAvailable.length > 1 && (
              <FilterGroup label="Resolution">
                {resAvailable.map((r) => (
                  <Chip key={r} active={resFilter.has(r)} onClick={() => toggle(setResFilter, r)}>{r}</Chip>
                ))}
              </FilterGroup>
            )}
            {featAvailable.length > 0 && (
              <FilterGroup label="Must have">
                {featAvailable.map((f) => (
                  <Chip key={f.key} active={featFilter.has(f.key)} onClick={() => toggle(setFeatFilter, f.key)}>{f.label}</Chip>
                ))}
              </FilterGroup>
            )}
            <label className="ml-auto flex items-center gap-1.5 text-xs text-ink-faint">
              Sort
              <select value={sort} onChange={(e) => setSort(e.target.value as SortKey)} className="rounded-lg px-2 py-1 text-xs font-medium" style={{ background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" }}>
                {SORTS.filter((s) => !audio || s.key !== "bitrate").map((s) => <option key={s.key} value={s.key}>{s.label}</option>)}
              </select>
            </label>
          </div>
        )}
        <div className="thin-scroll max-h-[58vh] overflow-y-auto">
          {loading ? (
            <div className="p-8 text-center text-base text-ink-dim">Searching your indexers…</div>
          ) : !list || list.releases.length === 0 ? (
            <div className="p-8 text-center text-base text-ink-dim">{list && emptyMessage ? emptyMessage(list) : emptyReleasesMessage(list)}</div>
          ) : view.length === 0 ? (
            <div className="p-8 text-center text-base text-ink-dim">
              No releases match these filters.
              <button onClick={() => { setResFilter(new Set()); setFeatFilter(new Set()); setWords(""); }} className="ml-1.5 font-semibold" style={{ color: "var(--accent-text)" }}>Clear filters</button>
            </div>
          ) : (
            <div className="flex flex-col gap-2">
              {view.map(({ rel }) => (
                <ReleaseRow
                  key={rel.title}
                  rel={rel}
                  why={rel.recommended ? list.why : undefined}
                  chosenOver={rel.recommended ? list.chosen_over : undefined}
                  busy={busy === rel.title}
                  grabbed={grabbed.has(rel.title)}
                  disabled={busy !== null}
                  onGrab={() => grab(rel)}
                  onBlock={block ? () => block(rel) : undefined}
                  audio={audio}
                  extra={rowExtra?.(rel)}
                />
              ))}
            </div>
          )}
          {!loading && others.length > 0 && (
            <div className="mt-3">
              <button onClick={() => setShowOthers((v) => !v)} aria-expanded={showOthers} className="min-h-[36px] text-left text-sm font-semibold" style={{ color: "var(--accent-text)" }}>
                {showOthers ? "Hide" : "Show"} {others.length} {filtering ? "matching " : ""}{others.length === 1 ? "release" : "releases"} not recognised as this title
              </button>
              {showOthers && (
                <>
                  <p className="mb-2 mt-1 text-sm text-ink-dim">
                    Your indexers returned these, but they look like another title or episode. If you grab one Arrmada can’t match, it waits in Needs you for you to say what it is.
                  </p>
                  <div className="flex flex-col gap-2">
                    {others.map((rel) => (
                      <ReleaseRow key={rel.title} rel={rel} busy={busy === rel.title} grabbed={grabbed.has(rel.title)} disabled={busy !== null} onGrab={() => grab(rel)} audio={audio} />
                    ))}
                  </div>
                </>
              )}
            </div>
          )}
        </div>
    </Modal>
  );
}

function FilterGroup({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex items-center gap-1.5">
      <span className="font-mono text-2xs font-bold uppercase tracking-[0.09em] text-ink-faint">{label}</span>
      <div className="flex flex-wrap gap-1">{children}</div>
    </div>
  );
}

function Chip({ active, onClick, children }: { active: boolean; onClick: () => void; children: React.ReactNode }) {
  return (
    <button
      onClick={onClick}
      className="rounded-full px-2.5 py-1 text-xs font-semibold transition-colors"
      style={{
        border: `1px solid ${active ? "var(--accent)" : "var(--line)"}`,
        background: active ? "var(--accent-soft)" : "var(--panel-2)",
        color: active ? "var(--accent-text)" : "var(--ink-dim)",
      }}
    >
      {children}
    </button>
  );
}

function ReleaseRow({ rel, why, chosenOver, busy, grabbed, disabled, onGrab, onBlock, audio, extra }: { rel: RankedRelease; why?: string[]; chosenOver?: string; busy: boolean; grabbed: boolean; disabled: boolean; onGrab: () => void; onBlock?: () => void; audio?: boolean; extra?: ReactNode }) {
  const blocked = rel.blocklisted;
  // Usenet has no seeders to count. A release on a network with no download client set up
  // for it can't be grabbed at all; its reject reason says so.
  const usenet = isUsenetRelease(rel);
  const noClient = noClientFor(rel);
  const age = formatReleaseAge(rel.published_at);
  const highlight = rel.recommended && !blocked;
  return (
    <div className="rounded-xl p-3.5" style={{ border: highlight ? "1px solid var(--accent)" : "1px solid var(--line)", background: highlight ? "var(--accent-soft)" : "var(--panel)", opacity: blocked ? 0.55 : 1 }}>
      <div className="flex items-start gap-3">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            {highlight && <StatusChip tone="accent" size="md">Recommended</StatusChip>}
            {blocked && <StatusChip tone="reject" size="md">Blocklisted</StatusChip>}
            {usenet && <UsenetChip />}
            <span className="text-md font-semibold">{rel.summary}</span>
            {/* An anime arc is numbered in its own universe: "S04E06" is the arc's
                fourth cour, not the show's fourth season. Without saying what it
                resolved to, a correct match reads as completely the wrong season. */}
            {rel.resolves && (
              <span
                className="rounded px-1.5 py-0.5 font-mono text-xs font-bold"
                style={{ background: "var(--good-soft, rgba(127,176,105,.16))", color: "var(--good-text)" }}
                title="Which episode of your library this release actually maps to"
              >
                → {rel.resolves}
              </span>
            )}
          </div>
          <div className="mt-1 break-all font-mono text-xs text-ink-faint" title={rel.title}>{rel.title}</div>
          <div className="mt-1.5 flex flex-wrap items-center gap-3 font-mono text-xs text-ink-dim">
            <span>{audio && rel.size_gb < 1 ? `${Math.round(rel.size_gb * 1024)} MB` : `${rel.size_gb.toFixed(1)} GB`}</span>
            {rel.bitrate_mbps ? <span title="Average bitrate (size ÷ runtime)" style={{ color: "var(--accent-text)" }}>{rel.bitrate_mbps.toFixed(1)} Mb/s</span> : null}
            {!usenet && <span title="Seeders / peers, as the indexer reports them">{rel.seeders}/{rel.peers ?? 0} seeders/peers</span>}
            {age && <span title={rel.published_at ? `Posted ${new Date(rel.published_at).toLocaleString()}` : undefined}>{age} old</span>}
            <span>{rel.indexer}</span>
            {rel.audio_langs?.length ? (
              <span data-testid="release-langs" title={`Audio languages the name carries${rel.audio_langs_note ? ` — ${rel.audio_langs_note}` : ""}`}>
                audio {rel.audio_langs.map((c) => c.toUpperCase()).join("·")}{rel.audio_langs_note ? "*" : ""}
              </span>
            ) : null}
            {rel.info_url && <a href={rel.info_url} target="_blank" rel="noreferrer" className="font-semibold hover:underline" style={{ color: "var(--accent-text)" }}>view ↗</a>}
          </div>
          {!rel.eligible && rel.reject_reason && <div className="mt-1.5 text-xs" style={{ color: "var(--avoid-text)" }}>{rel.reject_reason}</div>}
          {rel.eligible && (
            <ReleaseExplain className="mt-1.5" matched={rel.matched} avoided={rel.avoided} waived={rel.bonus_waived} lostOn={rel.recommended ? undefined : rel.lost_on} />
          )}
          {why && why.length > 0 && (
            <ul className="mt-2 list-none space-y-0.5 p-0 text-sm" style={{ color: "var(--accent-text)" }}>
              {why.map((w, i) => <li key={i}>✓ {w}</li>)}
            </ul>
          )}
          {chosenOver && <div className="mt-1 text-xs text-ink-dim">{chosenOver}</div>}
          {extra}
        </div>
        <div className="flex flex-none flex-col items-end gap-1.5">
          <Button variant={grabbed ? "secondary" : "primary"} onClick={onGrab} disabled={disabled || grabbed || blocked || noClient || !rel.token} className="px-3.5 text-sm" style={{ opacity: blocked || noClient ? 0.5 : 1, color: grabbed ? "var(--ink-dim)" : undefined }}>
            {grabbed ? "Grabbed ✓" : busy ? "…" : "Grab"}
          </Button>
          {onBlock && !blocked && !grabbed && !noClient && rel.token && (
            <button onClick={onBlock} disabled={disabled} title="Blocklist and search for an alternate" className="rounded-lg px-2.5 py-1 text-xs font-semibold" style={{ border: "1px solid var(--line)", color: "var(--ink-faint)" }}>⊘ Block</button>
          )}
        </div>
      </div>
    </div>
  );
}
