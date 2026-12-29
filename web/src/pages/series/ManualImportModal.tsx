import { useEffect, useId, useMemo, useState } from "react";
import { Button, IconButton, Modal } from "../../ui";
import { importListNotice, type Series as SeriesT, type SeriesImportCandidate } from "../../lib/api";
import { seriesApi } from "../../lib/seriesApi";
import { fmtSize } from "./util";
import { parseEpisodes } from "../reviews/episodes";
import { ImportSourcePicker } from "../../components/ImportSourcePicker";
import { manualImportApi } from "../../lib/manualImportApi";

export function ManualImportModal({ series, onClose, onImported, onBackground }: { series: SeriesT; onClose: () => void; onImported: () => void; onBackground: (jobId?: number) => void }) {
  const [cands, setCands] = useState<SeriesImportCandidate[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const titleId = useId();
  const [importing, setImporting] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  // Where to look: null is the downloads folder; the picker can point anywhere inside the
  // downloads and library folders.
  const [source, setSource] = useState<string | null>(null);
  const list = () => manualImportApi.list<SeriesImportCandidate>("series", series.id, source);

  useEffect(() => {
    setCands(null);
    setError(null);
    setNotice(null);
    list().then((r) => { setCands(r.candidates); setNotice(importListNotice(r)); }).catch((e: Error) => { setCands([]); setError(e.message); });
  }, [series.id, source]); // eslint-disable-line react-hooks/exhaustive-deps

  // Whole-folder imports. A season pack is dozens of files and clicking each one is not a
  // realistic way to import it — and importing the folder runs the full pipeline (quality
  // inherited from the release name, the upgrade gate) rather than the single-file path.
  const folders = useMemo(() => {
    const byDir = new Map<string, number>();
    for (const c of cands ?? []) {
      const cut = c.path.lastIndexOf("/");
      if (cut <= 0) continue;
      const dir = c.path.slice(0, cut);
      byDir.set(dir, (byDir.get(dir) ?? 0) + 1);
    }
    return [...byDir.entries()]
      .filter(([, n]) => n > 1) // a lone file is already one click away below
      .map(([path, count]) => ({ path, count, name: path.slice(path.lastIndexOf("/") + 1) }))
      .sort((a, b) => b.count - a.count);
  }, [cands]);

  const [background, setBackground] = useState(false);

  const doImport = async (path: string, as?: { season: number; episodes: number[]; quality?: string }) => {
    setImporting(path);
    setError(null);
    try {
      const res = await seriesApi.seriesManualImport(series.id, path, as);
      // A whole folder runs detached — a season pack can take many minutes, so the
      // request returns immediately and the work continues. Say so, or the user sits on
      // a spinner wondering whether navigating away cancels it.
      if (res.background) {
        setBackground(true);
        onBackground(res.job_id);
        return;
      }
      onImported();
      // refresh the list so the imported file drops off
      const r = await list();
      setCands(r.candidates);
      setNotice(importListNotice(r));
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setImporting(null);
    }
  };

  return (
    <Modal onClose={onClose} labelledBy={titleId} size="lg">
      <div className="mb-1 flex items-center justify-between">
        <h2 id={titleId} className="m-0 text-lg font-bold">Manual import</h2>
        <IconButton label="Close" onClick={onClose} className="text-ink-faint hover:text-[var(--ink)]">✕</IconButton>
      </div>
      <p className="mb-3 text-sm text-ink-dim">Pick episode files already on disk to import as <b>{series.title}</b>. Each file’s season and episode are read from its name; change them if they’re wrong or missing. Files are renamed to the library scheme.</p>
      <ImportSourcePicker kind="series" id={series.id} path={source} onPick={setSource} disabled={importing !== null} />
      {error && <div className="mb-2 text-sm" style={{ color: "var(--reject-text)" }}>{error}</div>}
      {background && (
        <div className="mb-3 rounded-lg p-3 text-sm" style={{ border: "1px solid var(--accent-line)", background: "var(--accent-soft)", color: "var(--accent-text)" }}>
          Importing in the background — this can take several minutes for a large pack.
          You can close this and keep using the page; the episode list updates as it goes, and a note appears when it's done.
        </div>
      )}
      {folders.length > 0 && (
        <div className="mb-3">
          <div className="mb-1.5 text-xs font-semibold text-ink-dim">Whole downloads</div>
          {folders.map((f) => (
            <button
              key={f.path}
              onClick={() => doImport(f.path)}
              disabled={importing !== null}
              className="mb-1.5 flex w-full items-center gap-3 rounded-lg p-2.5 text-left disabled:opacity-50"
              style={{ border: "1px solid var(--line)", background: "var(--panel-2)" }}
            >
              <div className="min-w-0 flex-1">
                <div className="truncate text-base font-medium" title={f.path}>{f.name}</div>
                <div className="mt-0.5 font-mono text-xs text-ink-faint">
                  {f.count} video files — imported together, keeping whichever copy of each episode is better
                </div>
              </div>
              <span className="flex-none text-sm font-semibold" style={{ color: "var(--accent-text)" }}>
                {importing === f.path ? "Importing…" : "Import all"}
              </span>
            </button>
          ))}
        </div>
      )}
      {notice && <div className="mb-2 text-sm text-ink-faint">{notice}</div>}
      <div className="thin-scroll max-h-[52vh] overflow-y-auto">
        {cands === null ? (
          <div className="p-6 text-center text-base text-ink-dim">Scanning…</div>
        ) : cands.length === 0 ? (
          <div className="p-6 text-center text-base text-ink-dim">{error ? "" : `No importable video files found in ${source ? "this folder" : "the downloads folder"}.`}</div>
        ) : (
          cands.map((c) => <CandidateRow key={c.path} c={c} busy={importing === c.path} disabled={importing !== null} onImport={(as) => doImport(c.path, as)} />)
        )}
      </div>
    </Modal>
  );
}

const QUALITIES = ["2160p Remux", "2160p BluRay", "2160p WEB-DL", "1080p Remux", "1080p BluRay", "1080p WEB-DL", "1080p HDTV", "720p BluRay", "720p WEB-DL", "720p HDTV", "DVD"];

// CandidateRow is one file: what its name says it is, which the person can correct. Left
// alone it imports as its name reads (a double episode, an absolute number), as before.
function CandidateRow({ c, busy, disabled, onImport }: {
  c: SeriesImportCandidate; busy: boolean; disabled: boolean;
  onImport: (as?: { season: number; episodes: number[]; quality?: string }) => void;
}) {
  // Season 0 also means "none read": it's a special only when the name says S00.
  const detected = c.episode > 0 && (c.season > 0 || /s0+[ ._-]?e\d/i.test(c.filename));
  const was = { season: detected ? String(c.season) : "", episodes: c.episode > 0 ? String(c.episode) : "" };
  const [season, setSeason] = useState(was.season);
  const [episodes, setEpisodes] = useState(was.episodes);
  const [quality, setQuality] = useState("");
  const changed = season.trim() !== was.season || episodes.trim() !== was.episodes || quality !== "";
  const eps = parseEpisodes(episodes);
  const ready = /^\d+$/.test(season.trim()) && !!eps && eps.length > 0;
  const box = { background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" };
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-2 rounded-lg p-2.5" style={{ borderTop: "1px solid var(--line-soft)" }}>
      <div className="min-w-[200px] flex-1">
        <div className="truncate text-base font-medium" title={c.filename}>{c.filename}</div>
        <div className="mt-0.5 flex items-center gap-3 font-mono text-xs text-ink-faint">
          {!detected && <span style={{ color: "var(--avoid-text)" }}>No season and episode in its name</span>}
          {c.quality && <span>{c.quality}</span>}
          <span>{fmtSize(c.size_bytes)}</span>
        </div>
      </div>
      <div className="flex flex-wrap items-center gap-2 text-xs text-ink-dim">
        <label className="flex items-center gap-1">Season
          <input inputMode="numeric" aria-label={`Season for ${c.filename}`} value={season} onChange={(e) => setSeason(e.target.value)} className="w-12 rounded px-1.5 py-1 text-sm" style={box} />
        </label>
        <label className="flex items-center gap-1">Episode
          <input aria-label={`Episode for ${c.filename}`} title="One number, or several: 3,4 or 3-4" value={episodes} onChange={(e) => setEpisodes(e.target.value)} className="w-16 rounded px-1.5 py-1 text-sm" style={box} />
        </label>
        <select aria-label={`Quality for ${c.filename}`} value={quality} onChange={(e) => setQuality(e.target.value)} className="rounded px-1.5 py-1 text-sm" style={box}>
          <option value="">Quality as named</option>
          {QUALITIES.map((q) => <option key={q} value={q}>{q}</option>)}
        </select>
        <Button size="sm" busy={busy} busyLabel="Importing…" disabled={disabled || !ready}
          onClick={() => onImport(changed && eps ? { season: Number(season), episodes: eps, quality: quality || undefined } : undefined)}>Import</Button>
      </div>
    </div>
  );
}
