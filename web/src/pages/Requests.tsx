import { Suspense, useCallback, useEffect, useMemo, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { PageHeader } from "../components/PageHeader";
import { RequestSheet } from "../components/RequestSheet";
import { api, type MediaRequest, type RequestCounts, type RequestSection, type StoppedTitle } from "../lib/api";
import { stopLookingSummary } from "../lib/stopLooking";
import { isStaff, useMe } from "../lib/me";
import { posterThumb } from "../lib/img";
import { useRequestsFeed } from "../lib/useRequestsFeed";
import { pickTab } from "../lib/useTabParam";
import { formatSeasons, mediaLabel, requestAge, requestStage } from "../lib/requestStage";
import { BookFormatBadge } from "../components/BookFormats";
import { approvedSearch } from "../lib/movieAvailability";
import { firstWatch } from "../components/brand/servers";
import { DECLINE_REASON_MAX, ReRequestFlag, decisionLine } from "../components/DeclineReason";
import { refreshAttention } from "../lib/useAttention";
import { quotaLine, useQuota } from "../lib/quota";
import { TabPanel, Tabs } from "../ui/Tabs";
import { lazyPage } from "../lib/lazyPage";
import { ISSUE_TOPICS, issuesApi, type IssueCounts } from "../lib/issuesApi";
import { useLiveRefresh } from "../lib/useLiveRefresh";
import { Button, EmptyState, ErrorState, StatusChip, useConfirm, useToast } from "../ui";
import { Page } from "../ui/Page";

// The Requests page: every request in sections, for staff to decide and for requesters to
// follow their own (and the ones they joined). Everything that shapes the view lives in the
// address so a reload, Back or a link lands on the same thing:
//
//   ?tab=needs|active|ready|declined   the section (needs = waiting for approval)
//   ?type=movie|series|book            a media filter
//   ?q=                                a title search
//   ?id=<request id>                   the RequestSheet open on one request
//   ?tab=issues                        reported problems (IssuesPanel: ?show=, ?issue=)
//
// Links from elsewhere (the Needs-you feed, notifications) use /requests?tab=needs for
// what's waiting, or /requests?id=<id> for one request. ?section=pending (or the API's own
// section names) is accepted as a synonym for the tab.

// The Issues tab: problems people reported with titles in the library. Its own chunk.
const IssuesPanel = lazyPage(() => import("../components/IssuesPanel"), "IssuesPanel");
// What approving a waiting request would grab: staff only, so its own chunk too.
const RequestPreviewLine = lazyPage(() => import("../components/RequestPreview"), "RequestPreviewLine");

type Tab = "needs" | "active" | "ready" | "declined" | "issues";
const TAB_SECTION: Record<Exclude<Tab, "issues">, RequestSection> = { needs: "needs_approval", active: "in_progress", ready: "ready", declined: "declined" };
const SECTION_TAB: Record<string, Tab> = {
  needs_approval: "needs", pending: "needs", needs: "needs",
  in_progress: "active", active: "active", approved: "active",
  ready: "ready", available: "ready", declined: "declined", issues: "issues",
};
const TABS: Tab[] = ["needs", "active", "ready", "declined", "issues"];
const PAGE = 50;
// Selecting every matching request reads them this many at a time (the server's page cap),
// and a bulk action sends at most BULK_MAX per call (requests.BulkMax).
const SELECT_PAGE = 200;
const BULK_MAX = 100;
const TYPES = [
  { key: "", label: "All" },
  { key: "movie", label: "Movies" },
  { key: "series", label: "TV" },
  { key: "book", label: "Books" },
] as const;

export function Requests({ chrome = true }: { chrome?: boolean }) {
  const { user, booksEnabled } = useMe();
  const staff = isStaff(user);
  const toast = useToast();
  const confirm = useConfirm();
  const [params, setParams] = useSearchParams();

  const [counts, setCounts] = useState<RequestCounts | null>(null);
  const [items, setItems] = useState<MediaRequest[] | null>(null);
  const [total, setTotal] = useState(0);
  const [queueKnown, setQueueKnown] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [selected, setSelected] = useState<Set<number>>(new Set());
  const [rowErrors, setRowErrors] = useState<Record<number, string>>({});
  const [busy, setBusy] = useState<string | null>(null);
  // The request whose sheet opens on the decline reason box (a row's Decline).
  const [declineID, setDeclineID] = useState(0);
  // A bulk decline's reason, told to every requester.
  const [bulkReason, setBulkReason] = useState("");
  // How many reported problems are open, for the Issues tab's count.
  const [issueCounts, setIssueCounts] = useState<IssueCounts | null>(null);

  // The tab: ?tab=, or a ?section= synonym; without either, staff land on what's waiting
  // when anything is (once the counts are in), everyone else on what's in progress.
  const asked = params.get("tab") ?? params.get("section");
  const fallback: Tab = staff && (counts?.needs_approval ?? 0) > 0 ? "needs" : "active";
  const tab = pickTab(asked ? (SECTION_TAB[asked] ?? asked) : null, TABS, fallback);
  const type = params.get("type") ?? "";
  const q = params.get("q") ?? "";
  const openID = Number(params.get("id")) || 0;
  const [qInput, setQInput] = useState(q);
  useEffect(() => { setQInput(q); }, [q]);

  const setParam = (key: string, value: string, replace = false) =>
    setParams((p) => {
      const next = new URLSearchParams(p);
      if (value) next.set(key, value); else next.delete(key);
      if (key === "tab") next.delete("section");
      return next;
    }, { replace });

  // How many rows are showing: grows with Load more, back to one page on a new view.
  const view = `${tab}|${type}|${q}`;
  const [more, setMore] = useState({ view, n: PAGE });
  const limit = more.view === view ? more.n : PAGE;
  const loadMore = () => setMore({ view, n: limit + PAGE });
  useEffect(() => { setSelected(new Set()); setRowErrors({}); }, [view]);

  const issuesTab = tab === "issues";
  const load = useCallback(async () => {
    // The Issues tab lists problems, not requests; it loads its own (IssuesPanel).
    if (tab === "issues") return;
    try {
      const r = await api.requests({ section: TAB_SECTION[tab], limit, media_type: type || undefined, q: q || undefined });
      setItems(r.requests);
      setTotal(r.total ?? r.requests.length);
      setCounts(r.counts ?? null);
      setQueueKnown(r.client_health?.ok ?? true);
      setError(null);
    } catch (e) {
      setError((e as Error).message);
    }
  }, [tab, limit, type, q]);
  // The effect loads each new view at once; the live feed refreshes it when a request it
  // could show changes, with a backstop poll (quick only while something is moving on its
  // own, never in a hidden tab).
  useRequestsFeed(load, items, !issuesTab);
  useEffect(() => { void load(); }, [load]);
  // The Issues tab's count, kept current by the same live events the tab reloads on. On
  // the tab itself the panel reports it with every load instead.
  const loadIssueCounts = useCallback(async () => {
    if (issuesTab) return;
    try { setIssueCounts((await issuesApi.list({ status: "open", limit: 1 })).counts); } catch { /* the count just stays */ }
  }, [issuesTab]);
  useEffect(() => { void loadIssueCounts(); }, [loadIssueCounts]);
  useLiveRefresh(loadIssueCounts, { topics: ISSUE_TOPICS, fallbackMs: 5 * 60_000, enabled: !issuesTab });

  // Staff tick requests on every tab: on Needs approval to approve, decline or delete them,
  // elsewhere to delete them.
  const selectable = staff && !issuesTab;
  const deciding = tab === "needs";
  const pageIDs = useMemo(() => (items ?? []).filter((rq) => !deciding || rq.status === "pending").map((rq) => rq.id), [items, deciding]);
  const allSelected = selectable && pageIDs.length > 0 && pageIDs.every((id) => selected.has(id));
  const toggle = (id: number) => setSelected((s) => { const n = new Set(s); if (n.has(id)) n.delete(id); else n.add(id); return n; });
  const toggleAll = () => setSelected(allSelected ? new Set() : new Set(pageIDs));
  // Every request this tab, type and search would list, not only the rows loaded so far.
  const selectEvery = async () => {
    setBusy("select-all");
    try {
      const ids = new Set<number>();
      for (let offset = 0; ; offset += SELECT_PAGE) {
        const r = await api.requests({ section: TAB_SECTION[tab as Exclude<Tab, "issues">], limit: SELECT_PAGE, offset, media_type: type || undefined, q: q || undefined });
        for (const rq of r.requests) if (!deciding || rq.status === "pending") ids.add(rq.id);
        if (r.requests.length < SELECT_PAGE || offset + SELECT_PAGE >= (r.total ?? 0)) break;
      }
      setSelected(ids);
    } catch (e) {
      toast((e as Error).message, { tone: "error" });
    } finally {
      setBusy(null);
    }
  };

  // One approve or decline, from a row. A decline opens the request's sheet on its reason
  // box, which is where it's confirmed.
  const decide = async (rq: MediaRequest, action: "approve" | "decline") => {
    if (action === "decline") {
      setDeclineID(rq.id);
      setParam("id", String(rq.id));
      return;
    }
    setBusy(`approve:${rq.id}`);
    setRowErrors((e) => { const n = { ...e }; delete n[rq.id]; return n; });
    try {
      const r = await api.approveRequest(rq.id);
      toast(`Approved “${rq.title}” — ${approvedSearch(r?.approve_grab)}`); // a movie not out yet: "searches from 12 Dec"
      refreshAttention(); // the sidebar's waiting count follows at once
      await load();
    } catch (e) {
      setRowErrors((errs) => ({ ...errs, [rq.id]: (e as Error).message }));
    } finally {
      setBusy(null);
    }
  };

  // Bulk: each request is handled on its own server-side; a failure stays on its row. The
  // server takes BULK_MAX at a time, so a bigger selection goes in turns.
  const bulk = async (action: "approve" | "decline" | "delete") => {
    const ids = [...selected];
    if (ids.length === 0) return;
    const n = `${ids.length} request${ids.length === 1 ? "" : "s"}`;
    if (action === "decline") {
      const yes = await confirm({ title: `Decline ${n}?`, body: "Each requester is told.", confirmLabel: `Decline ${ids.length}`, tone: "danger" });
      if (!yes) return;
    }
    // A delete leaves the library as it is unless the box is ticked (off by default).
    const stop = { on: false };
    if (action === "delete") {
      const yes = await confirm({
        title: `Delete ${n}?`,
        body: (
          <>
            <p>They’re removed for everyone following them. Anything downloading carries on, and files already downloaded are kept. Unless you tick the box, nothing in the library changes: titles they added stay in Movies and Series and are still looked for.</p>
            <label className="mt-3 flex items-start gap-2 text-ink">
              <input type="checkbox" className="mt-0.5 h-4 w-4 shrink-0 accent-[var(--accent)]" onChange={(e) => { stop.on = e.target.checked; }} />
              <span>
                Also stop looking for these titles
                <span className="mt-0.5 block text-xs text-ink-faint">Movies are unmonitored and shows have searching turned off — the same as Unmonitor in Movies and Searching off in Series. Files are kept. A title someone else still has a request open for is left as it is.</span>
              </span>
            </label>
          </>
        ),
        confirmLabel: `Delete ${ids.length}`,
        tone: "danger",
      });
      if (!yes) return;
    }
    setBusy(`bulk:${action}`);
    try {
      const results: { id: number; ok: boolean; error?: string }[] = [];
      const titles: StoppedTitle[] = [];
      for (let i = 0; i < ids.length; i += BULK_MAX) {
        const chunk = ids.slice(i, i + BULK_MAX);
        const r = await api.bulkRequests({
          action, ids: chunk,
          ...(action === "decline" && bulkReason.trim() ? { reason: bulkReason.trim() } : {}),
          ...(action === "delete" && stop.on ? { stop_looking: true } : {}),
        });
        results.push(...r.results);
        titles.push(...(r.titles ?? []));
      }
      if (action === "decline") setBulkReason("");
      const failed: Record<number, string> = {};
      for (const res of results) if (!res.ok) failed[res.id] = res.error || "Didn’t go through";
      const ok = results.length - Object.keys(failed).length;
      setRowErrors(failed);
      setSelected(new Set(Object.keys(failed).map(Number)));
      const done = action === "approve" ? "Approved" : action === "decline" ? "Declined" : "Deleted";
      const stopped = action === "delete" && stop.on ? `; ${stopLookingSummary(titles)}` : "";
      toast(`${done} ${ok} of ${ids.length}${stopped}`, Object.keys(failed).length ? { tone: "error" } : undefined);
      refreshAttention();
      await load();
    } catch (e) {
      toast((e as Error).message, { tone: "error" });
    } finally {
      setBusy(null);
    }
  };

  // The middle tab names a request section, not a library status (lib/status).
  const active = "In progress"; // copy-ok: a request section, not a library status
  const tabLabel: Record<Tab, string> = staff
    ? { needs: "Needs approval", active, ready: "Ready", declined: "Declined", issues: "Issues" }
    : { needs: "Waiting", active, ready: "Ready", declined: "Declined", issues: "Problems" };
  const countOf: Record<Tab, number | undefined> = {
    needs: counts?.needs_approval, active: counts?.in_progress, ready: counts?.ready, declined: counts?.declined,
    issues: issueCounts?.open,
  };
  const types = booksEnabled ? TYPES : TYPES.filter((t) => t.key !== "book");
  const open = openID ? (items ?? []).find((rq) => rq.id === openID) : undefined;

  return (
    <>
      {chrome && <PageHeader title="Requests" />}
      <Page className="py-5">
        {!chrome && <h1 className="m-0 mb-3 text-xl font-bold">{staff ? "Requests" : "Your requests"}</h1>}
        {!staff && <QuotaSummary />}
        <Tabs
          tabs={TABS.map((t) => ({ key: t, label: tabLabel[t], count: countOf[t] }))}
          value={tab}
          onChange={(t) => setParam("tab", t)}
          idPrefix="requests"
          label="Request sections"
          className="mb-4 border-b"
        />

        {!issuesTab && <div className="mb-4 flex flex-wrap items-center gap-2">
          <div className="inline-flex rounded-lg p-0.5" style={{ background: "var(--panel-2)", border: "1px solid var(--line)" }} role="group" aria-label="Media type">
            {types.map((t) => (
              <button
                key={t.key}
                onClick={() => setParam("type", t.key)}
                aria-pressed={type === t.key}
                className="min-h-[32px] rounded-md px-3 text-sm font-semibold"
                style={{ background: type === t.key ? "var(--accent)" : "transparent", color: type === t.key ? "var(--accent-ink)" : "var(--ink-faint)" }}
              >
                {t.label}
              </button>
            ))}
          </div>
          <form className="min-w-0 flex-1 sm:max-w-[280px]" onSubmit={(e) => { e.preventDefault(); setParam("q", qInput.trim()); }}>
            <input
              type="search"
              value={qInput}
              onChange={(e) => { setQInput(e.target.value); if (!e.target.value) setParam("q", "", true); }}
              placeholder="Search titles"
              aria-label="Search requests by title"
              className="min-h-[34px] w-full rounded-lg px-3 text-base"
              style={{ background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" }}
            />
          </form>
        </div>}

        <TabPanel idPrefix="requests" value={tab}>
          {issuesTab ? (
            <Suspense fallback={<div className="py-10 text-center text-base text-ink-dim">Loading…</div>}>
              <IssuesPanel staff={staff} onCounts={setIssueCounts} />
            </Suspense>
          ) : error && !items ? (
            <ErrorState what="requests" message={error} onRetry={() => { void load(); }} />
          ) : !items ? (
            <div className="py-10 text-center text-base text-ink-dim">Loading…</div>
          ) : items.length === 0 ? (
            <EmptyState title={emptyTitle(tab, staff, !!(q || type))} body={emptyBody(tab, staff, !!(q || type))} />
          ) : (
            <>
              {selectable && pageIDs.length > 0 && (
                <div className="mb-2 flex flex-wrap items-center gap-x-3 gap-y-1">
                  <label className="flex min-h-[36px] w-fit items-center gap-2 text-sm text-ink-dim">
                    <input type="checkbox" checked={allSelected} onChange={toggleAll} className="h-4 w-4" />
                    Select all on this page
                  </label>
                  {total > items.length && (
                    <Button variant="ghost" size="sm" className="min-h-[36px]" onClick={() => { void selectEvery(); }} busy={busy === "select-all"} busyLabel="Selecting…" disabled={!!busy}>
                      Select all {total}
                    </Button>
                  )}
                </div>
              )}
              <ul className="m-0 flex list-none flex-col gap-2 p-0">
                {items.map((rq) => (
                  <RequestRow
                    key={rq.id}
                    rq={rq}
                    staff={staff}
                    own={!!user && rq.requested_by === user.id}
                    queueKnown={queueKnown}
                    selectable={selectable && (!deciding || rq.status === "pending")}
                    selected={selected.has(rq.id)}
                    onSelect={() => toggle(rq.id)}
                    busy={busy}
                    error={rowErrors[rq.id]}
                    onOpen={() => setParam("id", String(rq.id))}
                    onDecide={(a) => decide(rq, a)}
                  />
                ))}
              </ul>
              {items.length < total && (
                <div className="mt-4 flex justify-center">
                  <Button onClick={loadMore}>Load more ({total - items.length} more)</Button>
                </div>
              )}
            </>
          )}
        </TabPanel>
      </Page>

      {/* The bulk bar sits at the bottom of the screen while anything is ticked. */}
      {selectable && selected.size > 0 && (
        <div className="sticky bottom-0 z-20 flex flex-wrap items-center justify-center gap-2 px-4 py-3" style={{ background: "var(--panel)", borderTop: "1px solid var(--line)", boxShadow: "var(--shadow)" }}>
          <span className="text-sm text-ink-dim">{selected.size} selected</span>
          {deciding && (
            <>
              <Button variant="primary" className="min-h-[40px]" onClick={() => bulk("approve")} busy={busy === "bulk:approve"} busyLabel="Approving…" disabled={!!busy}>Approve {selected.size}</Button>
              <input
                value={bulkReason}
                onChange={(e) => setBulkReason(e.target.value.slice(0, DECLINE_REASON_MAX))}
                maxLength={DECLINE_REASON_MAX}
                placeholder="Decline reason (optional)"
                aria-label="Reason for declining the selected requests"
                className="min-h-[40px] w-full rounded-lg px-3 text-base sm:w-[220px]"
                style={{ background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" }}
              />
              <Button className="min-h-[40px]" onClick={() => bulk("decline")} busy={busy === "bulk:decline"} busyLabel="Declining…" disabled={!!busy}>Decline {selected.size}</Button>
            </>
          )}
          <Button variant="danger" className="min-h-[40px]" onClick={() => bulk("delete")} busy={busy === "bulk:delete"} busyLabel="Deleting…" disabled={!!busy}>Delete {selected.size}</Button>
          <Button variant="ghost" className="min-h-[40px]" onClick={() => setSelected(new Set())} disabled={!!busy}>Clear</Button>
        </div>
      )}

      {openID > 0 && (
        <RequestSheet
          key={openID}
          requestId={openID}
          initial={open}
          startDeclining={declineID === openID}
          closeOnBack={false}
          onChanged={() => { void load(); }}
          onClose={() => { setDeclineID(0); setParam("id", ""); }}
        />
      )}
    </>
  );
}

function RequestRow({ rq, staff, own, queueKnown, selectable, selected, onSelect, busy, error, onOpen, onDecide }: {
  rq: MediaRequest; staff: boolean; own: boolean; queueKnown: boolean;
  selectable: boolean; selected: boolean; onSelect: () => void;
  busy: string | null; error?: string;
  onOpen: () => void; onDecide: (a: "approve" | "decline") => void;
}) {
  const stage = requestStage(rq, queueKnown);
  const pending = rq.status === "pending";
  const watch = firstWatch(rq);
  return (
    <li className="rounded-xl p-3" style={{ background: "var(--panel)", border: `1px solid ${error ? "var(--reject)" : "var(--line)"}` }}>
      <div className="flex items-start gap-3">
        {selectable && (
          <input type="checkbox" checked={selected} onChange={onSelect} aria-label={`Select ${rq.display_title || rq.title}`} className="mt-1 h-4 w-4 flex-none" />
        )}
        <button onClick={onOpen} className="flex min-w-0 flex-1 items-start gap-3 text-left" aria-label={`Open the request for ${rq.display_title || rq.title}`}>
          <div className="h-[72px] w-[48px] flex-none overflow-hidden rounded-lg" style={{ background: "var(--panel-2)" }}>
            {rq.poster_url && <img src={posterThumb(rq.poster_url)} alt="" className="h-full w-full object-cover" loading="lazy" decoding="async" />}
          </div>
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
              <span className="rounded px-1.5 py-0.5 font-mono text-2xs uppercase" style={{ background: "var(--panel-2)", color: "var(--ink-faint)" }}>{mediaLabel(rq.media_type)}</span>
              <span className="min-w-0 truncate text-md font-semibold" style={{ color: "var(--ink)" }}>{rq.display_title || rq.title}</span>
              <span className="font-mono text-xs text-ink-faint">{rq.year || ""}</span>
              {rq.author && <span className="min-w-0 truncate text-xs text-ink-dim">{rq.author}</span>}
              {rq.media_type === "book" && <BookFormatBadge formats={rq.formats} />}
              {rq.media_type === "series" && rq.seasons && rq.seasons.length > 0 && (
                <span className="font-mono text-xs text-ink-dim">{formatSeasons(rq.seasons)}</span>
              )}
              {rq.relation === "subscriber" && <StatusChip tone="faint">Following</StatusChip>}
            </div>
            <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
              <StatusChip tone={stage.tone}>{stage.badge}</StatusChip>
              {staff && rq.from_torbox && <StatusChip tone="faint" title="Served from TorBox, not a local download">From TorBox</StatusChip>}
              <span style={{ color: stage.detailTone ?? "var(--ink-dim)" }}>{stage.detail}</span>
            </div>
            <div className="mt-1 truncate font-mono text-xs text-ink-faint">
              {staff && rq.requested_by_name ? `${rq.requested_by_name} · ` : own && !staff ? "" : ""}{requestAge(rq.created_at)}
              {staff && decisionLine(rq) ? ` · ${decisionLine(rq)}` : ""}
            </div>
            {staff && rq.rerequest ? <div className="mt-1"><ReRequestFlag rq={rq} /></div> : null}
            {staff && pending && rq.preview?.result && <Suspense fallback={null}><RequestPreviewLine preview={rq.preview} /></Suspense>}
            {rq.note && (staff || own) && <div className="mt-1 line-clamp-1 text-sm italic text-ink-dim">“{rq.note}”</div>}
          </div>
        </button>
        {staff && pending && (
          <div className="flex flex-none flex-col gap-1.5 sm:flex-row">
            <Button variant="primary" size="sm" className="min-h-[36px]" onClick={() => onDecide("approve")} busy={busy === `approve:${rq.id}`} disabled={!!busy}>Approve</Button>
            <Button size="sm" className="min-h-[36px]" onClick={() => onDecide("decline")} busy={busy === `decline:${rq.id}`} disabled={!!busy}>Decline</Button>
          </div>
        )}
        {/* The viewer's own server's Watch button; the sheet has one per server. */}
        {watch && (
          <a href={watch.href} target="_blank" rel="noopener noreferrer" className="inline-flex min-h-[36px] flex-none items-center rounded-md bg-accent-grad px-2.5 text-sm font-semibold text-accent-ink">▶ Watch on {watch.label}</a>
        )}
      </div>
      {error && <div className="mt-2 text-sm font-medium" style={{ color: "var(--reject-text)" }} role="alert">{error}</div>}
    </li>
  );
}

// QuotaSummary tells a requester what's left of their request limits, one line per kind
// that has a limit; nothing when there are none.
function QuotaSummary() {
  const q = useQuota();
  const lines = (["movie", "season", "book"] as const).map((k) => quotaLine(q, k)).filter(Boolean);
  if (lines.length === 0) return null;
  return <p className="m-0 mb-3 text-sm text-ink-dim" data-testid="quota-summary">{lines.join(" · ")}</p>;
}

function emptyTitle(tab: Tab, staff: boolean, filtered: boolean): string {
  if (filtered) return "Nothing matches";
  switch (tab) {
    case "needs": return staff ? "Nothing waiting for approval" : "Nothing waiting";
    case "active": return "Nothing in progress";
    case "ready": return "Nothing ready yet";
    case "declined": return "Nothing declined";
    case "issues": return "No problems reported";
  }
}

function emptyBody(tab: Tab, staff: boolean, filtered: boolean): string {
  if (filtered) return "Try another type or search.";
  if (staff) return tab === "needs" ? "New requests show up here for you to approve or decline." : "";
  return tab === "needs" || tab === "active" ? "Find something on Discover and request it — it shows up here." : "";
}
