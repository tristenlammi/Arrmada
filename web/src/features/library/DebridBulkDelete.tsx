import { useState } from "react";
import {
  DELETE_LOCALLY_BODY, bulkOffloadPlan, debridApi, debridSize,
  type BulkLocalDeleteSummary, type BulkOffloadPlan, type DebridLibrary,
} from "../../lib/debridApi";
import { isAdmin, useMe } from "../../lib/me";
import { invalidate } from "../../lib/query";
import { jobFailed, jobToast, useJob } from "../../lib/useJob";
import { Button, Modal, useToast } from "../../ui";
import type { LibrarySelection } from "./types";

// Bulk Delete (Locally) in the Movies and TV lists' bulk bar (docs/debrid.md): admin only,
// and only while TorBox is On (as the per-title button). It runs each selected title's own
// Delete (Locally) as one job: only files TorBox has cached exactly or has another release
// of go; the rest stay on disk. The confirm says up front what goes and what stays, from the
// list's own counts; the result lists every title.

type Kind = "movie" | "series";

const GIVE_UP_MS = 24 * 60 * 60 * 1000; // a big selection runs title by title, file by file

const plural = (n: number, one: string, many = one + "s") => `${n.toLocaleString()} ${n === 1 ? one : many}`;

/** The confirm's lines: what goes to TorBox, what stays, what's skipped. */
export function bulkPlanLines(p: BulkOffloadPlan, noun: { one: string; many: string }): string[] {
  const out: string[] = [];
  out.push(`${plural(p.files, "file")} of ${plural(p.titles, noun.one, noun.many)} go to TorBox, freeing ${debridSize(p.bytes)}.`);
  if (p.partly > 0) out.push(`${plural(p.partly, noun.one, noun.many)} ${p.partly === 1 ? "is" : "are"} only partly cached: ${p.partly === 1 ? "its" : "their"} other files stay on disk.`);
  if (p.skipped > 0) out.push(`${plural(p.skipped, noun.one, noun.many)} ${p.skipped === 1 ? "has" : "have"} nothing cached on TorBox and ${p.skipped === 1 ? "is" : "are"} skipped.`);
  return out;
}

/** "3 files deleted locally (12 GB freed) · 1 stayed local · 2 skipped." */
export function bulkResultLine(s: BulkLocalDeleteSummary): string {
  const parts = [`${plural(s.moved, "file")} deleted locally (${debridSize(s.freed_bytes)} freed)`];
  if (s.stayed > 0) parts.push(`${s.stayed} stayed local`);
  if (s.skipped > 0) parts.push(`${plural(s.skipped, "title")} skipped`);
  return parts.join(" · ") + (s.stopped ? `. Stopped: ${s.stopped}.` : ".");
}

export function DebridBulkDelete<T extends { id: number }>({ kind, sel, lib, onDone }: {
  kind: Kind;
  sel: LibrarySelection<T>;
  lib: DebridLibrary | null;
  onDone?: () => void;
}) {
  const { debrid, user } = useMe();
  const toast = useToast();
  const [asking, setAsking] = useState<{ ids: number[]; plan: BulkOffloadPlan } | null>(null);
  const [jobId, setJobId] = useState<number | null>(null);
  const [starting, setStarting] = useState(false);
  const [result, setResult] = useState<BulkLocalDeleteSummary | null>(null);
  const noun = kind === "movie" ? { one: "film", many: "films" } : { one: "show", many: "shows" };
  const job = useJob(jobId, {
    giveUpMs: GIVE_UP_MS,
    onDone: (j) => {
      setJobId(null);
      invalidate(kind === "movie" ? "debrid.movies" : "debrid.series");
      onDone?.();
      if (jobFailed(j)) {
        toast(jobToast(j), { tone: "error" });
        return;
      }
      const s = j.result as BulkLocalDeleteSummary | undefined;
      if (s && Array.isArray(s.titles)) {
        setResult(s);
        sel.clear();
      }
    },
  });
  // Same rule as the per-title button: admins, TorBox On (not Paused).
  if (!lib || !isAdmin(user) || debrid !== "on") return null;
  const running = jobId !== null || job.running;
  const ids = [...sel.ids];

  const start = async () => {
    if (!asking) return;
    setStarting(true);
    try {
      const r = await debridApi.deleteLocalBulk(kind, asking.ids);
      setAsking(null);
      if (r.job_id) setJobId(r.job_id);
      else toast("Deleting locally…");
    } catch (e) {
      toast(e instanceof Error ? e.message : String(e), { tone: "error" });
    } finally {
      setStarting(false);
    }
  };

  return (
    <>
      <Button size="sm" variant="danger" data-testid="bulk-delete-locally" disabled={ids.length === 0 || running}
        title="Delete the selected titles' files TorBox has cached from disk; they play from TorBox. Files TorBox doesn't have stay."
        onClick={() => setAsking({ ids, plan: bulkOffloadPlan(lib, ids) })}>
        {running ? `Deleting locally… ${job.message}`.trim() : "Delete (Locally)…"}
      </Button>
      {asking && (
        <Modal
          onClose={() => setAsking(null)}
          size="md"
          title={`Delete ${plural(asking.ids.length, noun.one, noun.many)} locally?`}
          dismissible={!starting}
          footer={
            <>
              <Button variant="ghost" onClick={() => setAsking(null)} disabled={starting}>Cancel</Button>
              <Button variant="danger" data-testid="bulk-delete-locally-confirm" onClick={() => void start()} busy={starting} busyLabel="Starting…"
                disabled={asking.plan.titles === 0}>
                Delete (Locally)
              </Button>
            </>
          }
        >
          <div data-testid="bulk-delete-locally-plan" className="flex flex-col gap-2 text-sm">
            <p className="m-0">{DELETE_LOCALLY_BODY}</p>
            <ul className="m-0 list-disc pl-5">
              {bulkPlanLines(asking.plan, noun).map((l) => <li key={l}>{l}</li>)}
            </ul>
            <p className="m-0 text-ink-dim">
              Each file is checked against TorBox first; one that doesn&apos;t match stays on disk. A file replaced by another release must be
              at least as good under the quality profile, and needs the recycle bin on.
            </p>
          </div>
        </Modal>
      )}
      {result && (
        <Modal onClose={() => setResult(null)} size="md" title="Delete (Locally) finished"
          footer={<Button variant="primary" onClick={() => setResult(null)}>Done</Button>}>
          <div data-testid="bulk-delete-locally-results" className="flex flex-col gap-2 text-sm">
            <p className="m-0 font-semibold">{bulkResultLine(result)}</p>
            <ul className="thin-scroll m-0 max-h-[50vh] list-none overflow-y-auto p-0">
              {result.titles.map((t) => (
                <li key={t.id} className="py-1.5" style={{ borderBottom: "1px solid var(--line-soft)" }}>
                  <span className="font-semibold">{t.title}</span>{" "}
                  <span className="text-ink-dim">{titleOutcome(t)}</span>
                </li>
              ))}
            </ul>
          </div>
        </Modal>
      )}
    </>
  );
}

function titleOutcome(t: BulkLocalDeleteSummary["titles"][number]): string {
  if (!t.summary) return `skipped: ${t.skipped ?? "nothing to do"}`;
  const s = t.summary;
  const parts: string[] = [];
  if (s.moved > 0) parts.push(`${plural(s.moved, "file")} deleted locally (${debridSize(s.freed_bytes)})`);
  if (s.stayed > 0) {
    const why = s.results.find((r) => !r.done)?.reason;
    parts.push(`${s.stayed} stayed local${why ? ` (${why})` : ""}`);
  }
  if ((t.kept ?? 0) > 0) parts.push(`${plural(t.kept ?? 0, "file")} not on TorBox kept`);
  return parts.join(" · ") || "nothing to do";
}
