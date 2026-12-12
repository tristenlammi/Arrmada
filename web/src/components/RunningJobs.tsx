import { useCallback, useEffect, useId, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { isStaff, useMe } from "../lib/me";
import { useLiveConnected, useLiveEvent, useOnReconnect, type LiveEvent } from "../lib/live";
import { usePoll } from "../lib/usePoll";
import { LINKS } from "../lib/links";
import {
  applyJobEvent, applyTaskFinished, applyTaskStarted, elapsed, fetchRunning, headline, isActive, isFailure,
  MAX_ROWS, mergeList, pct, prune, summarize, visible,
  type JobEvent, type RunItem, type RunningTask, type RunState,
} from "../lib/runningJobs";

// RunningJobs: the sidebar's line for the background work going on right now, just above
// you at its foot — a TorBox pick swapping a show file by file, a Delete (Locally), a
// scan, a search, a scheduled task — and what finished in the last minute (✓ or ✗).
// Collapsed it's one line ("2 running" and a combined bar); opened, a row per job with
// its title, progress, message and time so far, each opening its title's page.
//
// Staff only (the jobs API is manager+). It follows the live socket (lib/runningJobs.ts
// says how) and polls only as a fallback: every 30 s while something runs and the socket
// is down. Nothing at all shows when nothing is running or just finished.

const FALLBACK_POLL_MS = 30_000;
const REFETCH_DEBOUNCE_MS = 500;
const TOPICS = ["job.updated", "task.started", "task.finished"] as const;

export function RunningJobs({ onNavigate }: { onNavigate?: () => void }) {
  const { user } = useMe();
  if (!isStaff(user)) return null;
  return <RunningJobsPanel onNavigate={onNavigate} />;
}

function RunningJobsPanel({ onNavigate }: { onNavigate?: () => void }) {
  const [state, setState] = useState<RunState>({});
  const [now, setNow] = useState(() => Date.now());
  const [open, setOpen] = useState(false);
  const listId = useId();
  const connected = useLiveConnected();
  const stateRef = useRef(state);
  useEffect(() => { stateRef.current = state; });

  const load = useCallback(
    () => fetchRunning().then((list) => setState((s) => mergeList(s, list, Date.now()))).catch(() => {}),
    [],
  );
  // A job heard of on the socket before the list named it: read the list again, once for
  // a burst, for its title.
  const refetch = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const queueRefetch = useCallback(() => {
    if (refetch.current !== undefined) return;
    refetch.current = setTimeout(() => { refetch.current = undefined; void load(); }, REFETCH_DEBOUNCE_MS);
  }, [load]);
  useEffect(() => () => clearTimeout(refetch.current), []);

  useEffect(() => { void load(); }, [load]);
  useOnReconnect(() => { void load(); });
  useLiveEvent(TOPICS, (ev: LiveEvent) => {
    const t = Date.now();
    setNow(t);
    if (ev.topic === "job.updated") {
      const data = ev.data as JobEvent;
      setState((s) => applyJobEvent(s, data, t).state);
      // (Read from the last render: a burst's duplicate read is folded into one anyway.)
      if (applyJobEvent(stateRef.current, data, t).unnamed) queueRefetch();
    } else if (ev.topic === "task.started") {
      setState((s) => applyTaskStarted(s, ev.data as RunningTask, t));
    } else if (ev.topic === "task.finished") {
      setState((s) => applyTaskFinished(s, ev.data as { name: string; ok?: boolean }, t));
    }
  });

  const all = Object.values(state);
  const anyActive = all.some((it) => isActive(it.status));
  // The fallback poll: only while something runs and the socket is down.
  usePoll(load, anyActive && !connected ? FALLBACK_POLL_MS : null, { immediate: false });

  // A clock for the time so far, the finished rows' minute and a task's first seconds;
  // it only ticks while there's something to show.
  useEffect(() => {
    if (all.length === 0) return;
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [all.length]);
  useEffect(() => {
    setState((s) => prune(s, now));
  }, [now]);

  const items = visible(state, now);
  const sum = summarize(items);
  const line = headline(sum);
  const active = sum.running + sum.queued > 0;
  const shown = items.slice(0, MAX_ROWS);
  const more = items.length - shown.length;

  return (
    <>
      {/* Says the count when it changes (not every tick of a bar); always there, so the
          first job is announced too. */}
      <span role="status" aria-live="polite" className="sr-only">{items.length > 0 ? `Background jobs: ${line}` : ""}</span>
      {items.length > 0 && (
        <div className="flex-none px-2.5 pb-2" data-testid="running-jobs">
          <div className="rounded-[9px]" style={{ background: "var(--panel-2)", border: "1px solid var(--line)" }}>
            <button
              type="button"
              onClick={() => setOpen((o) => !o)}
              aria-expanded={open}
              aria-controls={open ? listId : undefined}
              className="flex w-full items-center gap-2 rounded-[9px] px-2.5 py-2 text-left text-sm"
              style={{ color: "var(--ink-dim)" }}
            >
              <StateIcon items={items} active={active} failed={sum.failed > 0} />
              <span className="min-w-0 flex-1">
                <span className="block truncate font-semibold" style={{ color: "var(--ink)" }}><span className="sr-only">Background jobs: </span>{line}</span>
                {sum.progress !== null && (
                  <span className="mt-1 block h-1 overflow-hidden rounded-full" style={{ background: "var(--line)" }} aria-hidden>
                    <span className="block h-full rounded-full" style={{ width: `${pct(sum.progress)}%`, background: "var(--accent)" }} />
                  </span>
                )}
              </span>
              <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round" aria-hidden
                className="flex-none transition-transform" style={{ transform: open ? "rotate(180deg)" : undefined }}>
                <path d="M6 15l6-6 6 6" />
              </svg>
            </button>
            {open && (
              <ul id={listId} className="m-0 flex max-h-[40vh] list-none flex-col overflow-y-auto p-0 pb-1" style={{ borderTop: "1px solid var(--line-soft)" }} aria-label="Background jobs">
                {shown.map((it) => <Row key={it.key} it={it} now={now} onNavigate={onNavigate} />)}
                {more > 0 && (
                  <li className="px-2.5 pb-1 pt-1.5 text-xs">
                    <Link to={LINKS.tasks} onClick={onNavigate} style={{ color: "var(--accent-text)" }}>and {more} more on System → Status</Link>
                  </li>
                )}
              </ul>
            )}
          </div>
        </div>
      )}
    </>
  );
}

function Spinner({ size = 12 }: { size?: number }) {
  return (
    <span aria-hidden className="flex-none animate-spin rounded-full motion-reduce:animate-none"
      style={{ width: size, height: size, border: "2px solid var(--line)", borderTopColor: "var(--accent)" }} />
  );
}

function Check({ ok }: { ok: boolean }) {
  return (
    <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="3" strokeLinecap="round" strokeLinejoin="round" aria-hidden
      className="flex-none" style={{ color: ok ? "var(--good-text)" : "var(--reject-text)" }}>
      {ok ? <path d="M5 12.5l4.5 4.5L19 7.5" /> : <path d="M6 6l12 12M18 6L6 18" />}
    </svg>
  );
}

function StateIcon({ items, active, failed }: { items: RunItem[]; active: boolean; failed: boolean }) {
  if (active) return <Spinner size={14} />;
  return <Check ok={!failed && items.every((it) => !isFailure(it.status))} />;
}

function Row({ it, now, onNavigate }: { it: RunItem; now: number; onNavigate?: () => void }) {
  const failed = isFailure(it.status);
  const done = !isActive(it.status);
  const showPct = it.status === "running" && it.progress > 0;
  const time = done ? (failed ? "Failed" : it.status === "cancelled" ? "Stopped" : "Done") : it.status === "queued" ? "Waiting" : elapsed(it.startedAt, now);
  const detail = failed ? it.error : it.message;
  return (
    <li>
      <Link
        to={it.path}
        onClick={onNavigate}
        className="flex flex-col gap-0.5 px-2.5 py-1.5 text-xs hover:bg-[var(--line-soft)]"
        style={{ color: "var(--ink-dim)" }}
        title={failed && it.error ? it.error : undefined}
      >
        <span className="flex items-center gap-1.5">
          {done ? <Check ok={!failed && it.status !== "cancelled"} /> : it.status === "running" ? <Spinner size={10} /> : <span aria-hidden className="h-2.5 w-2.5 flex-none rounded-full" style={{ border: "2px solid var(--line)" }} />}
          <span className="min-w-0 flex-1 truncate font-semibold" style={{ color: "var(--ink)" }}>{it.label}</span>
          <span className="flex-none font-mono text-2xs text-ink-dim">{time}</span>
        </span>
        {it.title && <span className="truncate pl-[18px]">{it.title}</span>}
        {showPct && (
          <span className="flex items-center gap-1.5 pl-[18px]">
            <span className="h-1 flex-1 overflow-hidden rounded-full" style={{ background: "var(--line)" }}
              role="progressbar" aria-label={`${it.label} progress`} aria-valuemin={0} aria-valuemax={100} aria-valuenow={pct(it.progress)}>
              <span className="block h-full rounded-full" style={{ width: `${pct(it.progress)}%`, background: "var(--accent)" }} />
            </span>
            <span className="flex-none font-mono text-2xs text-ink-dim">{pct(it.progress)}%</span>
          </span>
        )}
        {detail && (
          <span className="truncate pl-[18px] text-2xs" style={{ color: failed ? "var(--reject-text)" : "var(--ink-dim)" }}>{detail}</span>
        )}
      </Link>
    </li>
  );
}

export default RunningJobs;
