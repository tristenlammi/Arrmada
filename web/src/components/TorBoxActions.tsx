import { useState } from "react";
import {
  DELETE_LOCALLY_BODY, debridActive, debridApi, debridSize, offloadSummaryLine, otherReleaseName,
  type DebridFile, type LocalDeleteSummary, type OffloadScope,
} from "../lib/debridApi";
import { isAdmin, useMe } from "../lib/me";
import { setQueryData } from "../lib/query";
import { jobFailed, jobToast, useJob } from "../lib/useJob";
import { Button, StatusChip, useConfirm, useToast } from "../ui";
import { debridTitleKey, useDebridTitle } from "./DebridPanel";

// Delete (Locally) and Bring back locally (docs/roadmap/DEBRID.md, Phase 4): admin only,
// and hidden while TorBox is off. Delete (Locally) is offered only while it's on (not
// paused), only for files TorBox has cached (the same file, or another release the
// profile accepts), and always asks first; for another release the question names it and
// says the file is replaced by it. It runs as a job; the per-file outcome shows under the
// buttons. Bring back locally marks files served from TorBox to download again; their
// links stay until the download imports.

type Kind = "movie" | "series";

const DELETE_GIVE_UP_MS = 4 * 60 * 60 * 1000; // a whole show runs file by file

/** The actions for one title, shared by its buttons and menus. */
export function useTorBoxActions(kind: Kind, id: number, onChanged?: () => void) {
  const { debrid, user } = useMe();
  const admin = isAdmin(user);
  const confirm = useConfirm();
  const toast = useToast();
  const [jobId, setJobId] = useState<number | null>(null);
  const [results, setResults] = useState<LocalDeleteSummary | null>(null);
  const [bringing, setBringing] = useState(false);

  const refresh = async () => {
    try {
      setQueryData(debridTitleKey(kind, id), kind === "movie" ? await debridApi.movie(id) : await debridApi.show(id));
    } catch {
      /* the panel refetches on its own */
    }
  };
  const job = useJob(jobId, {
    giveUpMs: DELETE_GIVE_UP_MS,
    onDone: (j) => {
      setJobId(null);
      void refresh();
      onChanged?.();
      if (jobFailed(j)) {
        toast(jobToast(j), { tone: "error" });
        return;
      }
      const sum = j.result as LocalDeleteSummary | undefined;
      if (sum && Array.isArray(sum.results)) {
        setResults(sum);
        const one = sum.results.length === 1 ? sum.results[0] : null;
        const line = one && !one.done ? `${one.label} stayed local: ${one.reason}` : offloadSummaryLine(sum);
        toast(line, { tone: sum.stayed > 0 ? "info" : "good" });
      }
    },
  });

  const deleteLocally = async (scope: OffloadScope, what: string, bytes: number, files: DebridFile[] = []) => {
    const others = files.filter((f) => f.state === "equivalent" && f.other);
    const ok = await confirm({
      title: `Delete ${what} locally?`,
      body: (
        <>
          <p className="m-0">{DELETE_LOCALLY_BODY}</p>
          {others.length > 0 && <OtherReleases files={others} all={others.length === files.length} />}
          {bytes > 0 && <p className="m-0 mt-2 font-semibold">Frees {debridSize(bytes)}.</p>}
          <p className="m-0 mt-2 text-sm text-ink-dim">Each file is checked against TorBox first. A file that doesn't match stays on disk.</p>
        </>
      ),
      confirmLabel: "Delete (Locally)",
      tone: "danger",
    });
    if (!ok) return;
    setResults(null);
    try {
      const r = await debridApi.deleteLocal(kind, id, scope);
      if (r.job_id) setJobId(r.job_id);
      else toast("Deleting locally…");
    } catch (e) {
      toast(e instanceof Error ? e.message : String(e), { tone: "error" });
    }
  };

  const bringBack = async (scope: OffloadScope, what: string) => {
    setBringing(true);
    try {
      const r = await debridApi.bringBack(kind, id, scope);
      setQueryData(debridTitleKey(kind, id), r.files);
      toast(r.marked > 0
        ? `Bringing back ${what}: searching for a local copy. It keeps playing from TorBox until it's downloaded.`
        : "Nothing to bring back.", { tone: r.marked > 0 ? "good" : "info" });
      onChanged?.();
    } catch (e) {
      toast(e instanceof Error ? e.message : String(e), { tone: "error" });
    } finally {
      setBringing(false);
    }
  };

  return {
    canDelete: admin && debrid === "on",
    canBringBack: admin && debridActive(debrid),
    running: job.running || jobId !== null,
    bringing,
    results,
    clearResults: () => setResults(null),
    deleteLocally,
    bringBack,
  };
}

/** Can this file be deleted locally: TorBox has it (or another release of it), and it's still on disk. */
export function offloadable(f?: DebridFile): boolean {
  return !!f && (f.state === "exact" || f.state === "equivalent") && !f.served;
}

function fileLabel(f: DebridFile): string {
  if (f.season !== undefined && f.episode !== undefined) return `S${String(f.season).padStart(2, "0")}E${String(f.episode).padStart(2, "0")}`;
  return f.label || "Main file";
}

/** The confirm's plain words for files replaced by a different release. */
function OtherReleases({ files, all }: { files: DebridFile[]; all: boolean }) {
  const one = files.length === 1;
  return (
    <div data-testid="delete-locally-other" className="m-0 mt-2 rounded-lg p-2 text-sm" style={{ border: "1px solid var(--line)", background: "var(--panel-2)" }}>
      <p className="m-0 font-semibold">
        {one && all
          ? "TorBox doesn't have this exact file. It's replaced by a different release:"
          : `${files.length} of these files ${one ? "isn't" : "aren't"} on TorBox exactly. ${one ? "It's" : "They're"} replaced by a different release:`}
      </p>
      <ul className="m-0 mt-1 list-none p-0">
        {files.map((f, i) => (
          <li key={i} className="break-all">
            {!(one && all) && <span className="font-mono text-xs">{fileLabel(f)}: </span>}
            {otherReleaseName(f.other!)}
          </li>
        ))}
      </ul>
      <p className="m-0 mt-1 text-xs text-ink-dim">It gets that release&apos;s name in your library. It must be at least as good as your file under the quality profile, or the file stays.</p>
    </div>
  );
}

/** Can this file be brought back: served from TorBox and not already coming back. */
export function bringable(f?: DebridFile): boolean {
  return !!f && !!f.served && !f.bringing_back;
}

/** The per-file outcome of a Delete (Locally). */
export function OffloadResults({ summary, onClose }: { summary: LocalDeleteSummary; onClose?: () => void }) {
  return (
    <div data-testid="offload-results" className="mt-2 rounded-lg p-2.5 text-sm" style={{ border: "1px solid var(--line)", background: "var(--panel-2)" }}>
      <div className="flex items-center gap-2">
        <span className="font-semibold">{offloadSummaryLine(summary)}</span>
        {onClose && <button className="ml-auto text-xs text-ink-faint" onClick={onClose}>Dismiss</button>}
      </div>
      {summary.results.length > 0 && (
        <ul className="m-0 mt-1 list-none p-0">
          {summary.results.map((r, i) => (
            <li key={i} className="flex flex-wrap items-center gap-2">
              <span className="font-mono text-xs">{r.label}</span>
              {r.done
                ? <span style={{ color: "var(--good-text)" }}>Deleted locally{r.release ? ` (now ${r.release})` : ""}{r.note ? `. ${r.note}` : r.bytes ? ` · ${debridSize(r.bytes)}` : ""}</span>
                : <span className="text-ink-dim">Stayed local: {r.reason}</span>}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

/** A film track's buttons, next to its Delete file. versionId 0 is the main file. With
 * className they come in a div of that class, rendered only when there's something in it
 * (so with TorBox off the page is exactly as it was). */
export function TorBoxTrackButtons({ movieId, versionId, onChanged, className }: { movieId: number; versionId: number; onChanged?: () => void; className?: string }) {
  const data = useDebridTitle("movie", movieId);
  const a = useTorBoxActions("movie", movieId, onChanged);
  const f = data?.files.find((x) => (x.version_id ?? 0) === versionId);
  if (!data || !f) return null;
  if (!((a.canDelete && offloadable(f)) || (a.canBringBack && bringable(f)) || f.bringing_back || a.results)) return null;
  const small = "rounded-lg px-2.5 py-1 text-xs font-semibold disabled:opacity-50";
  const body = (
    <>
      {a.canDelete && offloadable(f) && (
        <button data-testid="delete-locally" className={small} disabled={a.running}
          style={{ border: "1px solid var(--reject)", color: "var(--reject-text)" }}
          title={f.state === "equivalent" ? "Delete this file from disk; another release of it plays from TorBox" : "Delete this file from disk; it keeps playing from TorBox"}
          onClick={() => void a.deleteLocally({ versionIds: [versionId] }, "this file", f.size_bytes ?? 0, [f])}>
          {a.running ? "Deleting locally…" : "Delete (Locally)"}
        </button>
      )}
      {a.canBringBack && bringable(f) && (
        <button data-testid="bring-back" className={small} disabled={a.bringing}
          style={{ border: "1px solid var(--line)", color: "var(--ink)" }}
          title="Download this file again; it keeps playing from TorBox until then"
          onClick={() => void a.bringBack({ versionIds: [versionId] }, "this file")}>
          Bring back locally
        </button>
      )}
      {f.bringing_back && <StatusChip tone="accent" size="xs" title="Searching for a local copy; it plays from TorBox until it's downloaded">Coming back locally</StatusChip>}
      {a.results && <div className="basis-full"><OffloadResults summary={a.results} onClose={a.clearResults} /></div>}
    </>
  );
  return className ? <div className={className}>{body}</div> : body;
}

/** A season's buttons, next to its Delete files. */
export function TorBoxSeasonButtons({ seriesId, season, onChanged }: { seriesId: number; season: number; onChanged?: () => void }) {
  const data = useDebridTitle("series", seriesId);
  const a = useTorBoxActions("series", seriesId, onChanged);
  if (!data) return null;
  const mine = data.files.filter((f) => f.season === season);
  const can = mine.filter(offloadable);
  const served = mine.filter(bringable);
  const bytes = can.reduce((n, f) => n + (f.size_bytes ?? 0), 0);
  const name = season === 0 ? "Specials" : `Season ${season}`;
  return (
    <>
      {a.canDelete && can.length > 0 && (
        <Button size="sm" variant="ghost" data-testid="season-delete-locally" disabled={a.running}
          title={`Delete ${name}'s files TorBox has cached from disk; they play from TorBox`}
          style={{ color: "var(--reject-text)" }}
          onClick={() => void a.deleteLocally({ season }, `${can.length} file${can.length === 1 ? "" : "s"} of ${name}`, bytes, can)}>
          {a.running ? "Deleting locally…" : "Delete (Locally)…"}
        </Button>
      )}
      {a.canBringBack && served.length > 0 && (
        <Button size="sm" variant="ghost" data-testid="season-bring-back" disabled={a.bringing}
          title={`Download ${name}'s TorBox files again; they keep playing from TorBox until then`}
          onClick={() => void a.bringBack({ season }, name)}>
          Bring back locally
        </Button>
      )}
      {a.results && <div className="basis-full"><OffloadResults summary={a.results} onClose={a.clearResults} /></div>}
    </>
  );
}
