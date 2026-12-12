import { describe, expect, it } from "vitest";
import {
  applyJobEvent, applyTaskFinished, applyTaskStarted, elapsed, FINISHED_SHOW_MS, headline, mergeList, prune,
  summarize, TASK_SHOW_AFTER_MS, tidyKind, visible, type NamedJob, type RunState,
} from "./runningJobs";

const now = Date.parse("2026-12-12T12:00:00Z");
const iso = (ms: number) => new Date(ms).toISOString();

function job(over: Partial<NamedJob>): NamedJob {
  return {
    id: 1, kind: "debrid.torbox_pick", target: "series:12", trigger: "user:1", status: "running", progress: 0, message: "",
    error: "", created_at: iso(now - 60_000), started_at: iso(now - 60_000), finished_at: null, label: "Take from TorBox",
    title: "Lights", title_path: "/series/12", ...over,
  };
}

describe("mergeList", () => {
  it("takes the read as the truth for what's active, and keeps what just finished", () => {
    let s: RunState = {};
    s = mergeList(s, { jobs: [job({ id: 1, progress: 0.125, message: "File 41 of 327" }), job({ id: 2, status: "queued", started_at: null })] }, now);
    expect(Object.keys(s).sort()).toEqual(["job:1", "job:2"]);
    expect(s["job:1"]).toMatchObject({ label: "Take from TorBox", title: "Lights", path: "/series/12", progress: 0.125, message: "File 41 of 327" });
    // Job 1 finished (heard on the socket); job 2 vanished while the socket was away.
    s = applyJobEvent(s, { id: 1, kind: "debrid.torbox_pick", status: "succeeded", progress: 1 }, now).state;
    s = mergeList(s, { jobs: [] }, now);
    expect(Object.keys(s)).toEqual(["job:1"]);
    expect(s["job:1"].status).toBe("succeeded");
  });

  it("links a job with no title to the Tasks list, and names an unnamed kind from its key", () => {
    const s = mergeList({}, { jobs: [job({ id: 3, label: "", kind: "movie.media-backfill", title: "", title_path: "" })] }, now);
    expect(s["job:3"]).toMatchObject({ label: "Movie media backfill", title: "", path: "/settings/status#tasks" });
  });

  it("lists the scheduled tasks running now", () => {
    const s = mergeList({}, { jobs: [], tasks: [{ name: "refresh-books", label: "Refresh books", started_at: iso(now - 10_000) }] }, now);
    expect(s["task:refresh-books"]).toMatchObject({ task: true, label: "Refresh books", status: "running", startedAt: now - 10_000 });
  });
});

describe("applyJobEvent", () => {
  it("moves a known job on and asks for a new one's title", () => {
    let r = applyJobEvent({}, { id: 7, kind: "debrid.delete_local", label: "Delete (Locally)", status: "queued" }, now);
    expect(r.unnamed).toBe(true);
    expect(r.state["job:7"]).toMatchObject({ label: "Delete (Locally)", status: "queued", startedAt: null });
    r = applyJobEvent(r.state, { id: 7, kind: "debrid.delete_local", status: "running", progress: 0.5, message: "File 2 of 4" }, now + 1000);
    expect(r.unnamed).toBe(false);
    expect(r.state["job:7"]).toMatchObject({ status: "running", progress: 0.5, message: "File 2 of 4", startedAt: now + 1000 });
    r = applyJobEvent(r.state, { id: 7, kind: "debrid.delete_local", status: "failed", error: "TorBox is switched off" }, now + 2000);
    expect(r.state["job:7"]).toMatchObject({ status: "failed", error: "TorBox is switched off", finishedAt: now + 2000 });
  });

  it("ignores what isn't a job event", () => {
    const s: RunState = {};
    expect(applyJobEvent(s, null as never, now).state).toBe(s);
    expect(applyJobEvent(s, { id: "x" } as never, now).state).toBe(s);
  });

  it("names a kind the event didn't", () => {
    expect(applyJobEvent({}, { id: 1, kind: "movie.search", status: "running" }, now).state["job:1"].label).toBe("Movie search");
  });
});

describe("tasks", () => {
  it("shows a task once it has run a while, and its outcome for a minute", () => {
    let s = applyTaskStarted({}, { name: "rss-sync", label: "Check RSS feeds", started_at: iso(now) }, now);
    expect(visible(s, now)).toHaveLength(0);
    expect(visible(s, now + TASK_SHOW_AFTER_MS)).toHaveLength(1);
    s = applyTaskFinished(s, { name: "rss-sync", ok: true }, now + 5000);
    expect(visible(s, now + 6000)[0]).toMatchObject({ status: "succeeded" });
    s = applyTaskFinished(applyTaskStarted({}, { name: "x", label: "X", started_at: iso(now) }, now), { name: "x", ok: false }, now + 4000);
    expect(s["task:x"].status).toBe("failed");
  });

  it("drops a quick tick at once: it was never shown", () => {
    const s = applyTaskStarted({}, { name: "issues-check", label: "Check issues", started_at: iso(now) }, now);
    expect(applyTaskFinished(s, { name: "issues-check", ok: true }, now + 200)).toEqual({});
    expect(applyTaskFinished(s, { name: "unknown" }, now)).toBe(s);
  });
});

describe("visible and prune", () => {
  it("orders running (longest first), waiting, then finished (newest first), and lets go after a minute", () => {
    let s: RunState = mergeList({}, {
      jobs: [
        job({ id: 1, started_at: iso(now - 5000) }),
        job({ id: 2, started_at: iso(now - 50_000) }),
        job({ id: 3, status: "queued", started_at: null }),
      ],
    }, now);
    s = applyJobEvent(s, { id: 4, kind: "movie.search", status: "succeeded" }, now - 1000).state;
    s = applyJobEvent(s, { id: 5, kind: "movie.search", status: "failed", error: "no indexers" }, now - 500).state;
    expect(visible(s, now).map((i) => i.key)).toEqual(["job:2", "job:1", "job:3", "job:5", "job:4"]);
    const later = now - 1000 + FINISHED_SHOW_MS;
    expect(visible(s, later).map((i) => i.key)).toEqual(["job:2", "job:1", "job:3", "job:5"]);
    const pruned = prune(s, later);
    expect(Object.keys(pruned)).not.toContain("job:4");
    expect(prune(pruned, later)).toBe(pruned); // nothing more to drop: the same object
  });
});

describe("summary", () => {
  it("counts, and combines the bars that report", () => {
    const s = mergeList({}, { jobs: [job({ id: 1, progress: 0.2 }), job({ id: 2, progress: 0.6 }), job({ id: 3 }), job({ id: 4, status: "queued" })] }, now);
    const sum = summarize(visible(s, now));
    expect(sum).toMatchObject({ running: 3, queued: 1, done: 0, failed: 0 });
    expect(sum.progress).toBeCloseTo(0.4);
    expect(headline(sum)).toBe("3 running · 1 waiting");
    expect(summarize([]).progress).toBeNull();
  });

  it("says how things ended once nothing is running", () => {
    expect(headline({ running: 0, queued: 0, done: 1, failed: 0, progress: null })).toBe("Finished");
    expect(headline({ running: 0, queued: 0, done: 2, failed: 0, progress: null })).toBe("2 finished");
    expect(headline({ running: 0, queued: 0, done: 2, failed: 1, progress: null })).toBe("1 failed · 2 finished");
    expect(headline({ running: 2, queued: 0, done: 2, failed: 1, progress: null })).toBe("2 running");
  });
});

describe("words", () => {
  it("spells out time so far", () => {
    expect(elapsed(null, now)).toBe("");
    expect(elapsed(now - 12_000, now)).toBe("12s");
    expect(elapsed(now - 4 * 60_000, now)).toBe("4 min");
    expect(elapsed(now - (2 * 60 + 5) * 60_000, now)).toBe("2 h 5 min");
    expect(elapsed(now - 3 * 3600_000, now)).toBe("3 h");
  });

  it("tidies a kind", () => {
    expect(tidyKind("debrid.delete_local_bulk")).toBe("Debrid delete local bulk");
    expect(tidyKind("")).toBe("Background work");
  });
});
