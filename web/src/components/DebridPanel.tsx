import { useState } from "react";
import { cacheLabel, debridActive, debridApi, debridSize, equivSearchLine, type CacheState, type DebridFile, type DebridTitleFiles } from "../lib/debridApi";
import { useMe } from "../lib/me";
import { setQueryData, useQuery } from "../lib/query";
import { Button, StatusChip } from "../ui";

// TorBox's cache indicator on a film's or show's page: which of its files TorBox has
// cached exactly (or a similar release), which are served from TorBox, and a Check
// TorBox button that asks now. Keep local stops new downloads for the title coming from
// TorBox. Nothing here downloads, links or deletes: Delete (Locally) and Bring back locally
// sit next to each file's own Delete (TorBoxActions.tsx). While debrid is off none of it
// renders and nothing is fetched.

type Kind = "movie" | "series";

/** The query key of a title's TorBox panel (TorBoxActions updates it too). */
export const debridTitleKey = (kind: Kind, id: number) => `debrid.${kind}.${id}`;
const key = debridTitleKey;

/** One title's file states, or null while debrid is off (or before it has loaded). */
export function useDebridTitle(kind: Kind, id: number): DebridTitleFiles | null {
  const { debrid } = useMe();
  const on = debridActive(debrid);
  const q = useQuery(key(kind, id), () => (kind === "movie" ? debridApi.movie(id) : debridApi.show(id)), { enabled: on && id > 0, staleMs: 60_000 });
  return on && q.data ? q.data : null;
}

/** The small "TorBox" chip on an episode (or any file) TorBox has cached: the same file, or
 * another release of it. */
export function CacheChip({ state, file }: { state?: CacheState; file?: DebridFile }) {
  const st = file?.state ?? state;
  if (st === "exact") return <StatusChip tone="good" size="xs" title={cacheLabel({ state: "exact" })}>TorBox</StatusChip>;
  if (st === "equivalent") return <StatusChip tone="accent" size="xs" title={cacheLabel({ state: "equivalent", other: file?.other })}>TorBox (other)</StatusChip>;
  return null;
}

/** A season's "TorBox 8/10" summary in its header. */
export function SeasonCacheChip({ files, season }: { files: DebridFile[] | undefined; season: number }) {
  if (!files) return null;
  const mine = files.filter((f) => f.season === season);
  const exact = mine.filter((f) => f.state === "exact").length;
  const other = mine.filter((f) => f.state === "equivalent").length;
  if (mine.length === 0 || exact + other === 0) return null;
  const title = [
    exact > 0 ? `${exact} on TorBox (same file)` : "",
    other > 0 ? `${other} on TorBox (other release)` : "",
  ].filter(Boolean).join(", ") + ` of ${mine.length} episode files`;
  return <StatusChip tone="good" title={title}>TorBox {exact + other}/{mine.length}</StatusChip>;
}

function checkedLine(files: DebridFile[]): string {
  const at = Math.max(0, ...files.map((f) => f.checked_at ?? 0));
  return at ? `Checked ${new Date(at * 1000).toLocaleString()}` : "Not checked yet";
}

export function DebridPanel({ kind, id }: { kind: Kind; id: number }) {
  const data = useDebridTitle(kind, id);
  const [busy, setBusy] = useState(false);
  const [keepBusy, setKeepBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  if (!data) return null;

  const check = async () => {
    setBusy(true);
    setError(null);
    try {
      setQueryData(key(kind, id), kind === "movie" ? await debridApi.checkMovie(id) : await debridApi.checkShow(id));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const keepLocal = async (keep: boolean) => {
    setKeepBusy(true);
    setError(null);
    try {
      setQueryData(key(kind, id), await debridApi.keepLocal(kind, id, keep));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setKeepBusy(false);
    }
  };

  const files = data.files;
  const exact = files.filter((f) => f.state === "exact");
  const similar = files.filter((f) => f.state === "equivalent").length;
  const served = files.filter((f) => f.served).length;
  const coming = files.filter((f) => f.bringing_back).length;
  const bytes = exact.reduce((n, f) => n + (f.size_bytes ?? 0), 0);
  const summary = files.length === 0
    ? "No files to check."
    : exact.length === 0
      ? (similar > 0 ? "TorBox has none of these files, but has another release." : "TorBox has none of these files cached exactly.")
      : `${exact.length} of ${files.length} file${files.length === 1 ? "" : "s"} cached on TorBox exactly (${debridSize(bytes)}).`;

  return (
    <section data-testid="debrid-panel" aria-label="TorBox" className="mt-6 rounded-xl p-4" style={{ border: "1px solid var(--line)", background: "var(--panel)" }}>
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="m-0 text-md font-bold">TorBox</h2>
        <span className="text-sm text-ink-dim">{summary}</span>
        <div className="ml-auto">
          <Button size="sm" onClick={() => void check()} busy={busy} busyLabel="Checking…" disabled={files.length === 0}
            title="Ask TorBox now whether it has the torrents these files came from, and look for a similar cached release (this searches your indexers)">
            Check TorBox
          </Button>
        </div>
      </div>
      {kind === "movie" && (files.length > 1 || similar > 0) && (
        <ul className="m-0 mt-2 flex list-none flex-col gap-1 p-0 text-sm">
          {files.map((f) => (
            <li key={f.version_id ?? 0} className="flex items-center gap-2">
              <span className="text-ink-dim">{f.label || "Main file"}</span>
              <span data-testid="debrid-file-state" style={{ color: f.state === "exact" ? "var(--good-text)" : f.state === "equivalent" ? "var(--accent-text)" : "var(--ink-faint)" }}>{cacheLabel(f)}</span>
              {f.served && <span className="text-xs text-ink-faint">From TorBox</span>}
            </li>
          ))}
        </ul>
      )}
      {(served > 0 || similar > 0 || coming > 0) && (
        <p className="m-0 mt-1 text-sm text-ink-dim">
          {served > 0 && <span data-testid="debrid-served">From TorBox: {served} file{served === 1 ? "" : "s"}. </span>}
          {similar > 0 && <span data-testid="debrid-similar">{similar} file{similar === 1 ? " has" : "s have"} another release cached on TorBox. </span>}
          {coming > 0 && <span data-testid="debrid-coming-back">Coming back locally: {coming} file{coming === 1 ? "" : "s"}.</span>}
        </p>
      )}
      {files.length > 0 && (
        <p className="m-0 mt-1 text-xs text-ink-faint">
          {checkedLine(files)}.{" "}
          {data.keep_local
            ? "Checking asks TorBox for the same files only: other releases aren't searched for while it's set to Keep local. It changes nothing."
            : "Checking also searches your indexers for another release your profile accepts. It changes nothing."}
        </p>
      )}
      {data.equivalents_search && (
        <p data-testid="debrid-equiv-search" className="m-0 mt-1 text-sm text-ink-dim">{equivSearchLine(data.equivalents_search, kind)}</p>
      )}
      <label className="mt-2 flex items-center gap-2 text-sm">
        <input type="checkbox" checked={!!data.keep_local} disabled={keepBusy} onChange={(e) => void keepLocal(e.target.checked)} data-testid="debrid-keep-local" />
        Keep local
        <span className="text-xs text-ink-faint">New downloads for this {kind === "movie" ? "film" : "show"} never come from TorBox, and it isn&apos;t searched for other releases.</span>
      </label>
      {data.equivalents_note && <p data-testid="debrid-equiv-note" className="m-0 mt-1 text-xs text-ink-faint">{data.equivalents_note}</p>}
      {error && <p role="alert" className="m-0 mt-2 text-sm" style={{ color: "var(--reject-text)" }}>{error}</p>}
    </section>
  );
}
