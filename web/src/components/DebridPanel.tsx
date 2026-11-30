import { useState } from "react";
import { CACHE_STATE_LABEL, debridActive, debridApi, debridSize, type CacheState, type DebridFile, type DebridTitleFiles } from "../lib/debridApi";
import { useMe } from "../lib/me";
import { setQueryData, useQuery } from "../lib/query";
import { Button, StatusChip } from "../ui";

// TorBox's cache indicator on a film's or show's page: which of its files TorBox has
// cached exactly, and a Check TorBox button that asks now. Information only: nothing here
// downloads, links or deletes. While debrid is off none of it renders and nothing is
// fetched.

type Kind = "movie" | "series";

const key = (kind: Kind, id: number) => `debrid.${kind}.${id}`;

/** One title's file states, or null while debrid is off (or before it has loaded). */
export function useDebridTitle(kind: Kind, id: number): DebridTitleFiles | null {
  const { debrid } = useMe();
  const on = debridActive(debrid);
  const q = useQuery(key(kind, id), () => (kind === "movie" ? debridApi.movie(id) : debridApi.show(id)), { enabled: on && id > 0, staleMs: 60_000 });
  return on && q.data ? q.data : null;
}

/** The small "TorBox" chip on an episode (or any file) TorBox has cached exactly. */
export function CacheChip({ state }: { state?: CacheState }) {
  if (state !== "exact") return null;
  return <StatusChip tone="good" size="xs" title="TorBox has this exact file cached">TorBox</StatusChip>;
}

/** A season's "TorBox 8/10" summary in its header. */
export function SeasonCacheChip({ files, season }: { files: DebridFile[] | undefined; season: number }) {
  if (!files) return null;
  const mine = files.filter((f) => f.season === season);
  const exact = mine.filter((f) => f.state === "exact").length;
  if (mine.length === 0 || exact === 0) return null;
  return <StatusChip tone="good" title={`${exact} of ${mine.length} episode files are cached on TorBox exactly`}>TorBox {exact}/{mine.length}</StatusChip>;
}

function checkedLine(files: DebridFile[]): string {
  const at = Math.max(0, ...files.map((f) => f.checked_at ?? 0));
  return at ? `Checked ${new Date(at * 1000).toLocaleString()}` : "Not checked yet";
}

export function DebridPanel({ kind, id }: { kind: Kind; id: number }) {
  const data = useDebridTitle(kind, id);
  const [busy, setBusy] = useState(false);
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

  const files = data.files;
  const exact = files.filter((f) => f.state === "exact");
  const bytes = exact.reduce((n, f) => n + (f.size_bytes ?? 0), 0);
  const summary = files.length === 0
    ? "No files to check."
    : exact.length === 0
      ? "TorBox has none of these files cached exactly."
      : `${exact.length} of ${files.length} file${files.length === 1 ? "" : "s"} cached on TorBox exactly (${debridSize(bytes)}).`;

  return (
    <section data-testid="debrid-panel" aria-label="TorBox" className="mt-6 rounded-xl p-4" style={{ border: "1px solid var(--line)", background: "var(--panel)" }}>
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="m-0 text-md font-bold">TorBox</h2>
        <span className="text-sm text-ink-dim">{summary}</span>
        <div className="ml-auto">
          <Button size="sm" onClick={() => void check()} busy={busy} busyLabel="Checking…" disabled={files.length === 0}
            title="Ask TorBox now whether it has the torrents these files came from">
            Check TorBox
          </Button>
        </div>
      </div>
      {kind === "movie" && files.length > 1 && (
        <ul className="m-0 mt-2 flex list-none flex-col gap-1 p-0 text-sm">
          {files.map((f) => (
            <li key={f.version_id ?? 0} className="flex items-center gap-2">
              <span className="text-ink-dim">{f.label || "Main file"}</span>
              <span style={{ color: f.state === "exact" ? "var(--good-text)" : "var(--ink-faint)" }}>{CACHE_STATE_LABEL[f.state]}</span>
            </li>
          ))}
        </ul>
      )}
      {files.length > 0 && <p className="m-0 mt-1 text-xs text-ink-faint">{checkedLine(files)}. Files with no recorded torrent can't be checked. Information only; nothing is changed.</p>}
      {error && <p role="alert" className="m-0 mt-2 text-sm" style={{ color: "var(--reject-text)" }}>{error}</p>}
    </section>
  );
}
