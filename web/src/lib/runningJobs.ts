import { req, type Job, type JobStatus } from "./api";
import { LINKS } from "./links";

// What the sidebar's running-jobs list shows (components/RunningJobs.tsx): the background
// jobs queued or running now (a TorBox pick, a Delete (Locally), a scan, a search…), the
// scheduled tasks running now, and what finished in the last minute. Kept apart from the
// component so the rules are plain functions with tests of their own.
//
// Where it comes from:
//  - GET /api/v1/jobs?status=queued,running&tasks=1 once on load and each time the live
//    socket comes back: every job named (label, title, title_path) and the tasks running;
//  - job.updated, task.started and task.finished on the socket move it on from there;
//  - a job first heard of on the socket has its label from the event; the list is read
//    again (once for a burst) for its title.

// A job as the list and GET /api/v1/jobs/{id} send it: the row, named.
export interface NamedJob extends Job {
  label: string;
  title?: string;
  title_path?: string;
}

// A scheduled task running now (not a Run now: that is a job).
export interface RunningTask {
  name: string;
  label: string;
  started_at: string | null;
}

export interface RunningList {
  jobs: NamedJob[];
  tasks?: RunningTask[];
}

export const fetchRunning = () => req<RunningList>("/api/v1/jobs?status=queued,running&tasks=1&limit=200");

// A finished job stays this long, with its ✓ or ✗, then drops off.
export const FINISHED_SHOW_MS = 60_000;
// A scheduled task shows once it has run this long: most ticks are over in a blink.
export const TASK_SHOW_AFTER_MS = 3000;
// The expanded list shows at most this many rows; the rest are counted.
export const MAX_ROWS = 8;

export interface RunItem {
  key: string; // "job:12" | "task:refresh-books"
  task: boolean;
  label: string; // the kind of work in words
  title: string; // what it's for, "" when nothing readable
  path: string; // where a click goes
  status: JobStatus;
  progress: number; // 0..1
  message: string;
  error: string;
  startedAt: number | null; // epoch ms
  finishedAt: number | null;
}

export type RunState = Record<string, RunItem>;

export function isActive(s: JobStatus): boolean {
  return s === "queued" || s === "running";
}

export function isFailure(s: JobStatus): boolean {
  return s === "failed" || s === "panicked" || s === "interrupted";
}

// tidyKind spells out a kind with no words of its own: "movie.media-backfill" → "Movie
// media backfill" (the server's own fallback).
export function tidyKind(kind: string): string {
  const s = kind.replace(/[._-]+/g, " ").trim();
  return s ? s[0].toUpperCase() + s.slice(1) : "Background work";
}

function ms(v: string | null | undefined): number | null {
  if (!v) return null;
  const t = Date.parse(v);
  return Number.isNaN(t) || t <= 0 ? null : t;
}

export function fromJob(j: NamedJob): RunItem {
  return {
    key: `job:${j.id}`,
    task: false,
    label: j.label || tidyKind(j.kind),
    title: j.title ?? "",
    path: j.title_path || LINKS.tasks,
    status: j.status,
    progress: j.progress || 0,
    message: j.message || "",
    error: j.error || "",
    startedAt: ms(j.started_at),
    finishedAt: ms(j.finished_at),
  };
}

function fromTask(t: RunningTask, now: number): RunItem {
  return {
    key: `task:${t.name}`,
    task: true,
    label: t.label || t.name,
    title: "",
    path: LINKS.tasks,
    status: "running",
    progress: 0,
    message: "",
    error: "",
    startedAt: ms(t.started_at) ?? now,
    finishedAt: null,
  };
}

// mergeList takes a fresh read of what's running: it's the truth for everything active.
// Something shown as running that the read doesn't list ended while the socket was away,
// with an outcome nobody heard, so it goes rather than claim a ✓. What already finished
// stays out its minute.
export function mergeList(state: RunState, list: RunningList, now: number): RunState {
  const next: RunState = {};
  for (const [k, it] of Object.entries(state)) {
    if (!isActive(it.status)) next[k] = it;
  }
  for (const j of list.jobs ?? []) {
    const it = fromJob(j);
    if (isActive(it.status)) next[it.key] = it;
  }
  for (const t of list.tasks ?? []) {
    const it = fromTask(t, now);
    const was = state[it.key];
    next[it.key] = was && isActive(was.status) ? { ...it, startedAt: was.startedAt ?? it.startedAt } : it;
  }
  return next;
}

// What job.updated carries.
export interface JobEvent {
  id: number;
  kind: string;
  label?: string;
  target?: string;
  status: JobStatus;
  progress?: number;
  message?: string;
  error?: string;
}

// applyJobEvent moves a job on. unnamed is true for an active job the list hasn't named
// yet (its title comes with the next read).
export function applyJobEvent(state: RunState, ev: JobEvent, now: number): { state: RunState; unnamed: boolean } {
  if (!ev || typeof ev.id !== "number" || !ev.status) return { state, unnamed: false };
  const key = `job:${ev.id}`;
  const was = state[key];
  const it: RunItem = was
    ? { ...was }
    : {
        key, task: false, label: ev.label || tidyKind(ev.kind || ""), title: "", path: LINKS.tasks,
        status: ev.status, progress: 0, message: "", error: "", startedAt: null, finishedAt: null,
      };
  it.status = ev.status;
  if (typeof ev.progress === "number") it.progress = ev.progress;
  if (typeof ev.message === "string") it.message = ev.message;
  if (typeof ev.error === "string") it.error = ev.error;
  if (ev.status === "running" && it.startedAt === null) it.startedAt = now;
  if (!isActive(ev.status) && it.finishedAt === null) it.finishedAt = now;
  return { state: { ...state, [key]: it }, unnamed: !was && isActive(ev.status) };
}

export function applyTaskStarted(state: RunState, ev: RunningTask, now: number): RunState {
  if (!ev?.name) return state;
  const it = fromTask(ev, now);
  return { ...state, [it.key]: it };
}

// applyTaskFinished ends a task's row: ✓ or ✗ for its minute, or gone at once when it never
// ran long enough to be shown.
export function applyTaskFinished(state: RunState, ev: { name: string; ok?: boolean }, now: number): RunState {
  const key = `task:${ev?.name}`;
  const was = state[key];
  if (!was) return state;
  const next = { ...state };
  if (was.startedAt === null || now - was.startedAt < TASK_SHOW_AFTER_MS) {
    delete next[key];
    return next;
  }
  next[key] = { ...was, status: ev.ok === false ? "failed" : "succeeded", finishedAt: now, progress: ev.ok === false ? was.progress : 1 };
  return next;
}

// prune drops what finished more than a minute ago.
export function prune(state: RunState, now: number): RunState {
  let changed = false;
  const next: RunState = {};
  for (const [k, it] of Object.entries(state)) {
    if (it.finishedAt !== null && !isActive(it.status) && now - it.finishedAt >= FINISHED_SHOW_MS) {
      changed = true;
      continue;
    }
    next[k] = it;
  }
  return changed ? next : state;
}

const order: Record<string, number> = { running: 0, queued: 1 };

// visible is what the list shows now, in order: running (longest-running first), then
// waiting, then what just finished (newest first). A task shows once it has run a while.
export function visible(state: RunState, now: number): RunItem[] {
  return Object.values(state)
    .filter((it) => {
      if (!isActive(it.status)) return it.finishedAt !== null && now - it.finishedAt < FINISHED_SHOW_MS;
      if (it.task) return it.startedAt !== null && now - it.startedAt >= TASK_SHOW_AFTER_MS;
      return true;
    })
    .sort((a, b) => {
      const oa = order[a.status] ?? 2, ob = order[b.status] ?? 2;
      if (oa !== ob) return oa - ob;
      if (oa === 2) return (b.finishedAt ?? 0) - (a.finishedAt ?? 0);
      return (a.startedAt ?? Infinity) - (b.startedAt ?? Infinity) || a.key.localeCompare(b.key);
    });
}

export interface RunSummary {
  running: number;
  queued: number;
  done: number;
  failed: number;
  // The running jobs' combined progress (0..1), over those that report one; null when none do.
  progress: number | null;
}

export function summarize(items: RunItem[]): RunSummary {
  const s: RunSummary = { running: 0, queued: 0, done: 0, failed: 0, progress: null };
  let sum = 0, n = 0;
  for (const it of items) {
    if (it.status === "running") {
      s.running++;
      if (it.progress > 0) { sum += it.progress; n++; }
    } else if (it.status === "queued") s.queued++;
    else if (isFailure(it.status)) s.failed++;
    else s.done++;
  }
  if (n > 0) s.progress = sum / n;
  return s;
}

// headline is the collapsed line: "2 running", "1 running · 3 waiting", "Finished", "1 failed".
export function headline(s: RunSummary): string {
  const parts: string[] = [];
  if (s.running) parts.push(`${s.running} running`);
  if (s.queued) parts.push(`${s.queued} waiting`);
  if (parts.length === 0) {
    if (s.failed) parts.push(`${s.failed} failed`);
    if (s.done) parts.push(s.failed ? `${s.done} finished` : s.done === 1 ? "Finished" : `${s.done} finished`);
  }
  return parts.join(" · ");
}

// elapsed is how long something has been going: "12s", "4 min", "2 h 5 min".
export function elapsed(from: number | null, now: number): string {
  if (from === null) return "";
  const sec = Math.max(0, Math.floor((now - from) / 1000));
  if (sec < 60) return `${sec}s`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min} min`;
  const h = Math.floor(min / 60);
  const m = min % 60;
  return m ? `${h} h ${m} min` : `${h} h`;
}

export function pct(p: number): number {
  return Math.max(0, Math.min(100, Math.round(p * 100)));
}
