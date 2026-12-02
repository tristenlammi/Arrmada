import { useEffect, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { debridSize } from "../../lib/debridApi";
import {
  agoWords, debridActivityApi, firstPassLine, inWords, nextDueWords, outcomeWords, overviewRows, sourceWords, unitHref, unitName,
  type DebridEquivFound, type DebridEquivSearch, type DebridEquivTitle,
} from "../../lib/debridActivity";
import { useQuery } from "../../lib/query";

// The search for other releases, working: its numbers, the last searches, what's next and
// what was found. Read only (nothing here changes anything), on the Debrid card only, and
// only while TorBox is on or paused (the card doesn't mount it while Off). It asks the
// server again every 45 seconds while the page is visible.
export const DEBRID_ACTIVITY_QUERY = "debrid-equiv-activity";

const POLL_MS = 45_000;
const FOUND_FIRST = 10;
const FOUND_MORE = 200;

function TitleLink({ t }: { t: DebridEquivTitle }) {
  const href = unitHref(t);
  const name = unitName(t);
  if (!href) return <span className="text-ink-faint">{name}</span>;
  return <Link to={href} className="font-semibold underline" style={{ color: "var(--accent-text)" }}>{name}</Link>;
}

function Section({ label, count, open, children, testId }: { label: string; count?: string; open?: boolean; children: ReactNode; testId: string }) {
  return (
    <details open={open} data-testid={testId} className="rounded-md" style={{ border: "1px solid var(--line)" }}>
      <summary className="cursor-pointer select-none px-2.5 py-1.5 text-xs font-semibold">
        {label}{count ? <span className="font-normal text-ink-faint"> · {count}</span> : null}
      </summary>
      <div className="px-2.5 pb-2.5">{children}</div>
    </details>
  );
}

function RecentRow({ r, now }: { r: DebridEquivSearch; now: number }) {
  const due = nextDueWords(r, now);
  const tone = r.outcome === "failed" ? "var(--reject-text)" : r.outcome === "found" ? "var(--good-text)" : "var(--ink-dim)";
  return (
    <li className="flex flex-col gap-0.5 py-1.5" style={{ borderTop: "1px solid var(--line)" }}>
      <div className="flex flex-wrap items-baseline justify-between gap-x-2">
        <TitleLink t={r} />
        <span className="text-xs text-ink-faint">{sourceWords(r.source)} · {agoWords(r.at, now)}</span>
      </div>
      <span className="text-xs" style={{ color: tone }}>{outcomeWords(r)}</span>
      {r.error && <span className="break-words text-xs text-ink-faint">{r.error}</span>}
      {due && <span className="text-xs text-ink-faint">{due}</span>}
    </li>
  );
}

function FoundRow({ f }: { f: DebridEquivFound }) {
  return (
    <li className="flex flex-col gap-0.5 py-1.5" style={{ borderTop: "1px solid var(--line)" }}>
      <div className="flex flex-wrap items-baseline justify-between gap-x-2">
        <TitleLink t={f} />
        <span className="text-xs text-ink-faint">{f.files.toLocaleString()} file{f.files === 1 ? "" : "s"}, {debridSize(f.bytes)}</span>
      </div>
      {f.release && (
        <span className="break-all font-mono text-xs text-ink-dim">
          {f.release}{f.releases > 1 ? ` (+${(f.releases - 1).toLocaleString()} other release${f.releases === 2 ? "" : "s"})` : ""}
        </span>
      )}
    </li>
  );
}

export function DebridSearchActivity() {
  const [more, setMore] = useState(false);
  const limit = more ? FOUND_MORE : FOUND_FIRST;
  const q = useQuery(`${DEBRID_ACTIVITY_QUERY}:${limit}`, () => debridActivityApi.activity(limit), { staleMs: 0 });
  const { refetch } = q;
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const tick = () => {
      if (document.visibilityState === "hidden") return;
      setNow(Date.now());
      void refetch();
    };
    const id = window.setInterval(tick, POLL_MS);
    const onVisible = () => { if (document.visibilityState === "visible") tick(); };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      window.clearInterval(id);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [refetch]);

  // While "Show more" loads, the shorter list stays on screen.
  const last = useRef(q.data);
  useEffect(() => { if (q.data) last.current = q.data; }, [q.data]);
  const a = q.data ?? last.current;
  if (!a) {
    return q.error ? <p role="alert" className="m-0 text-xs" style={{ color: "var(--reject-text)" }}>Couldn&apos;t load the search&apos;s details: {q.error.message}</p> : null;
  }
  const o = a.overview;
  return (
    <div aria-label="What the search for other releases is doing" data-testid="debrid-search-activity" className="flex flex-col gap-2">
      <Section label="Overview" open testId="debrid-activity-overview">
        <dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-xs">
          {overviewRows(o).map((r) => (
            <div key={r.label} className="contents">
              <dt className="text-ink-faint">{r.label}</dt>
              <dd className="m-0">{r.value}</dd>
            </div>
          ))}
        </dl>
        <p data-testid="debrid-activity-eta" role={o.waiting ? "alert" : undefined} className="m-0 mt-1.5 text-xs" style={{ color: o.waiting ? "var(--reject-text)" : "var(--ink-dim)" }}>
          {firstPassLine(o)}
          {o.next_at && !o.waiting ? ` Next search ${inWords(o.next_at, now)}.` : ""}
        </p>
        {o.state === "paused" && (
          <p className="m-0 mt-1 text-xs text-ink-faint">TorBox is paused. This search still runs: it only notes what TorBox has, and nothing goes to TorBox.</p>
        )}
        {o.last_check_at ? <p className="m-0 mt-1 text-xs text-ink-faint">What was found was last checked with TorBox {agoWords(o.last_check_at, now)} (the daily library check).</p> : null}
      </Section>

      <Section label="Recent searches" count={a.recent.length ? `last ${a.recent.length}` : undefined} open testId="debrid-activity-recent">
        {a.recent.length === 0
          ? <p className="m-0 text-xs text-ink-faint">No searches yet.</p>
          : <ul className="m-0 list-none p-0">{a.recent.map((r, i) => <RecentRow key={`${r.at}-${r.media}-${r.title_id}-${r.season}-${i}`} r={r} now={now} />)}</ul>}
      </Section>

      <Section label="Up next" testId="debrid-activity-next">
        {a.next.length === 0
          ? <p className="m-0 text-xs text-ink-faint">Nothing is waiting to be searched.</p>
          : (
            <ol className="m-0 list-none p-0">
              {a.next.map((u) => (
                <li key={`${u.media}-${u.title_id}-${u.season}`} className="flex flex-wrap items-baseline justify-between gap-x-2 py-1.5" style={{ borderTop: "1px solid var(--line)" }}>
                  <TitleLink t={u} />
                  <span className="text-xs text-ink-faint">
                    {debridSize(u.bytes)} · {u.searched_at ? `last searched ${agoWords(u.searched_at, now)}` : "never searched"} · {inWords(u.at, now) === "now" ? "next" : inWords(u.at, now)}
                  </span>
                </li>
              ))}
            </ol>
          )}
        {a.next.length > 0 && <p className="m-0 mt-1 text-xs text-ink-faint">In the order the search picks them; a title&apos;s Check TorBox can take a turn first.</p>}
      </Section>

      <Section label="Found" count={a.found_total.toLocaleString()} testId="debrid-activity-found">
        {a.found.length === 0
          ? <p className="m-0 text-xs text-ink-faint">No other releases found yet.</p>
          : <ul className="m-0 list-none p-0">{a.found.map((f) => <FoundRow key={`${f.media}-${f.title_id}-${f.season}`} f={f} />)}</ul>}
        {a.found_total > a.found.length && (
          <button type="button" className="mt-1 text-xs underline" style={{ color: "var(--accent-text)" }} onClick={() => setMore(true)} disabled={more}>
            {more ? `Showing the biggest ${a.found.length.toLocaleString()}` : `Show more (${(a.found_total - a.found.length).toLocaleString()} more)`}
          </button>
        )}
      </Section>
    </div>
  );
}
