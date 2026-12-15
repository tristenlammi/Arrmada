import { useEffect, useId, useRef, useState } from "react";
import type { RankedRelease } from "../lib/api";
import { debridSize } from "../lib/debridApi";
import { jobFailed, jobToast, useJob } from "../lib/useJob";
import {
  COMPARE_LABEL, normalizeSummary, pickSummaryLine, pickerApi, planLine, planRows, rowCounts, toleranceWords,
  type PickPlan, type PickSummary, type PickerKind, type PickerList, type PickerRow,
} from "../lib/torboxPicker";
import { Button, Modal, StatusChip } from "../ui";

// The TorBox section of Choose release (docs/debrid.md, "Choosing a TorBox release
// yourself"): the releases of this very search that TorBox has cached right now, apart
// from the normal list. Admin only, while TorBox is on; paused, read only. Picking one
// asks first, listing exactly what happens to each file, and runs as a job.
//
// Loaded on its own (lazy) only when it can show: TorBox off or a non-admin never fetch it.

const PICK_GIVE_UP_MS = 4 * 60 * 60 * 1000; // a whole show runs file by file

const AMBER = "var(--avoid-text)";

export default function TorBoxSection({ kind, id, releases, onPicked }: { kind: PickerKind; id: number; releases: RankedRelease[]; onPicked?: () => void }) {
  const [list, setList] = useState<PickerList | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [checking, setChecking] = useState<string | null>(null);
  const [picking, setPicking] = useState<PickerRow | null>(null);
  const [jobId, setJobId] = useState<number | null>(null);
  const [summary, setSummary] = useState<PickSummary | null>(null);
  const [jobError, setJobError] = useState<string | null>(null);
  const [notCached, setNotCached] = useState(0);
  const [round, setRound] = useState(0); // a finished pick changes what every row would do
  const tokens = releases.filter((r) => r.token && r.transport !== "usenet").map((r) => r.token as string);
  const key = tokens.join(",");

  useEffect(() => {
    let live = true;
    setList(null);
    setError(null);
    if (!tokens.length) {
      setList({ rows: [], checked: 0 });
      return;
    }
    pickerApi.list(kind, id, tokens)
      .then((l) => { if (live) setList(l); })
      .catch((e: Error) => { if (live) setError(e.message); });
    return () => { live = false; };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [kind, id, key, round]);

  const job = useJob(jobId, {
    giveUpMs: PICK_GIVE_UP_MS,
    onDone: (j) => {
      setJobId(null);
      if (jobFailed(j)) setJobError(jobToast(j));
      else setSummary(normalizeSummary(j.result as PickSummary));
      setRound((n) => n + 1);
      onPicked?.();
    },
  });

  const check = async (token: string) => {
    setChecking(token);
    try {
      const one = await pickerApi.check(kind, id, token);
      setList((cur) => cur && {
        ...cur,
        rows: [...cur.rows, ...one.rows.filter((r) => !cur.rows.some((x) => x.token === r.token))],
        unchecked: (cur.unchecked ?? []).filter((u) => u.token !== token),
        checked: cur.checked + one.checked,
      });
      if (!one.rows.length) setNotCached((n) => n + 1);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setChecking(null);
    }
  };

  const running = job.running || jobId !== null;

  return (
    <section data-testid="torbox-section" aria-label="TorBox" className="mb-3 rounded-xl p-3" style={{ border: "1px solid var(--accent-line)", background: "var(--panel-2)" }}>
      <div className="flex flex-wrap items-center gap-2">
        <StatusChip tone="accent" size="md">TorBox</StatusChip>
        <span className="text-sm font-semibold">Cached on TorBox now</span>
        {list && <span className="font-mono text-xs text-ink-faint">{list.rows.length} of {list.checked} checked</span>}
      </div>
      {list?.read_only && (
        <p data-testid="torbox-readonly" className="m-0 mt-1.5 text-sm text-ink-dim">TorBox is paused: you can look, but nothing is taken from TorBox until it&apos;s on again.</p>
      )}
      {error && <p className="m-0 mt-1.5 text-sm" style={{ color: "var(--reject-text)" }}>{error}</p>}
      {!list && !error && <p className="m-0 mt-1.5 text-sm text-ink-dim">Asking TorBox…</p>}
      {list && list.rows.length === 0 && (
        <p className="m-0 mt-1.5 text-sm text-ink-dim">None of these releases is cached on TorBox right now.</p>
      )}
      {list && list.rows.length > 0 && (
        <div className="mt-2 flex flex-col gap-2">
          {list.rows.map((r) => (
            <PickerRowView key={r.token} row={r} readOnly={!!list.read_only} disabled={running} onPick={() => setPicking(r)} />
          ))}
        </div>
      )}
      {list && (list.unchecked?.length ?? 0) > 0 && (
        <details className="mt-2 text-sm">
          <summary className="cursor-pointer text-ink-dim">{list.unchecked!.length} more release{list.unchecked!.length === 1 ? "" : "s"} couldn&apos;t be checked without fetching {list.unchecked!.length === 1 ? "its" : "their"} .torrent</summary>
          <ul className="m-0 mt-1 list-none space-y-1 p-0">
            {list.unchecked!.map((u) => (
              <li key={u.token} className="flex items-center gap-2">
                <span className="min-w-0 flex-1 truncate font-mono text-xs" title={u.title}>{u.title}</span>
                <Button size="sm" onClick={() => void check(u.token)} busy={checking === u.token} busyLabel="Checking…" disabled={checking !== null}>Check</Button>
              </li>
            ))}
          </ul>
        </details>
      )}
      {notCached > 0 && <p className="m-0 mt-1 text-xs text-ink-faint">{notCached} checked: not cached on TorBox.</p>}
      {running && <p className="m-0 mt-2 text-sm text-ink-dim" role="status">Taking it from TorBox, file by file…</p>}
      {jobError && <p className="m-0 mt-2 text-sm" style={{ color: "var(--reject-text)" }}>{jobError}</p>}
      {summary && <PickResults summary={summary} onClose={() => setSummary(null)} />}
      {picking && (
        <PickDialog
          kind={kind}
          id={id}
          row={picking}
          onClose={() => setPicking(null)}
          onStarted={(jid) => { setPicking(null); setSummary(null); setJobError(null); setJobId(jid); }}
        />
      )}
    </section>
  );
}

function compareTone(c?: string): "good" | "accent" | "avoid" | "faint" {
  if (c === "better") return "good";
  if (c === "same") return "accent";
  if (c === "lower" || c === "mixed") return "avoid";
  return "faint";
}

function PickerRowView({ row, readOnly, disabled, onPick }: { row: PickerRow; readOnly: boolean; disabled: boolean; onPick: () => void }) {
  return (
    <div data-testid="torbox-row" className="rounded-lg p-2.5" style={{ border: `1px solid ${row.amber ? AMBER : "var(--line)"}`, background: "var(--panel)" }}>
      <div className="flex items-start gap-3">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-sm font-semibold">{row.quality || "Unknown quality"}</span>
            <span className="font-mono text-xs text-ink-dim">{debridSize(row.size_bytes)}</span>
            <StatusChip tone="faint" size="xs">{row.pack_label}</StatusChip>
            {row.compare && <StatusChip tone={compareTone(row.compare)} size="xs">{COMPARE_LABEL[row.compare]}</StatusChip>}
          </div>
          <div className="mt-0.5 truncate font-mono text-xs text-ink-faint" title={row.title}>{row.title}</div>
          <div className="mt-1 flex flex-wrap gap-x-3 font-mono text-xs text-ink-dim">
            <span data-testid="torbox-coverage">{row.coverage ? row.coverage.label : "Coverage unknown: TorBox didn't list its files"}</span>
            {rowCounts(row) && <span>{rowCounts(row)}</span>}
          </div>
          {row.warnings?.map((w) => <div key={w} className="mt-0.5 text-xs" style={{ color: AMBER }}>{w}</div>)}
          {!row.usable && row.why && <div className="mt-0.5 text-xs text-ink-dim">{row.why}</div>}
        </div>
        {row.usable && <Button size="sm" onClick={onPick} disabled={disabled || readOnly} title={readOnly ? "TorBox is paused" : undefined}>Use this…</Button>}
      </div>
    </div>
  );
}

/** The confirm: exactly what happens to each file, then the job. */
function PickDialog({ kind, id, row, onClose, onStarted }: { kind: PickerKind; id: number; row: PickerRow; onClose: () => void; onStarted: (jobId: number | null) => void }) {
  const titleId = useId();
  const cancelRef = useRef<HTMLButtonElement>(null);
  const [plan, setPlan] = useState<PickPlan | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let live = true;
    pickerApi.plan(kind, id, row.token)
      .then((p) => { if (live) setPlan(p); })
      .catch((e: Error) => { if (live) setError(e.message); });
    return () => { live = false; };
  }, [kind, id, row.token]);

  const confirm = async () => {
    if (!plan) return;
    setBusy(true);
    setError(null);
    try {
      const r = await pickerApi.pick(kind, id, row.token, planRows(plan));
      onStarted(r.job_id ?? null);
    } catch (e) {
      setError((e as Error).message);
      setBusy(false);
    }
  };

  const swaps = plan?.swap ?? [];
  const switches = plan?.switch ?? [];
  const canGo = !!plan && plan.usable && !plan.read_only && !busy;
  return (
    <Modal onClose={onClose} labelledBy={titleId} size="lg" dismissible={!busy} initialFocus={cancelRef}>
      <div data-testid="torbox-pick-dialog">
        <h2 id={titleId} className="m-0 text-lg font-bold">Take this release from TorBox?</h2>
        <p className="m-0 mt-0.5 break-all font-mono text-xs text-ink-faint">{row.title}</p>
        {!plan && !error && <p className="m-0 mt-3 text-sm text-ink-dim">Working out what happens to each file…</p>}
        {plan && (
          <>
            <p data-testid="torbox-plan-line" className="m-0 mt-3 text-sm font-semibold">{planLine(plan)}.</p>
            {plan.coverage && <p className="m-0 mt-0.5 text-xs text-ink-dim">{plan.pack_label}: {plan.coverage.label}</p>}
            {plan.keep_local && <Note>This title is set to Keep local. Picking a TorBox release is your choice, so it still works; Keep local stays set for new downloads.</Note>}
            {plan.notes?.filter((n) => !n.startsWith("This title is set to Keep local")).map((n) => <Note key={n}>{n}</Note>)}
            {swaps.length > 0 && (
              <Group title="Replaced: your file goes to the recycle bin, TorBox's plays instead" testid="torbox-plan-swap">
                {swaps.map((s) => (
                  <li key={s.label} className="rounded-md p-1.5" style={{ border: `1px solid ${s.compare === "lower" || s.lost_langs?.length || s.edition ? AMBER : "var(--line)"}` }}>
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-mono text-xs font-bold">{s.label}</span>
                      <StatusChip tone={compareTone(s.compare)} size="xs">{COMPARE_LABEL[s.compare]}</StatusChip>
                    </div>
                    <div className="mt-0.5 break-all font-mono text-xs text-ink-dim">
                      {s.local} ({debridSize(s.local_size)}) → {s.file ? `${s.file.split("/").pop()} (${debridSize(s.file_size ?? 0)})` : "matched by SxxEyy once it's added"}
                    </div>
                    {s.compare === "lower" && s.why && <div className="text-xs" style={{ color: AMBER }}>Lower quality: {s.why}</div>}
                    {s.edition && <div className="text-xs" style={{ color: AMBER }}>A different cut: {s.edition}</div>}
                    {s.lost_langs?.length ? <div className="text-xs" style={{ color: AMBER }}>May lose {s.lost_langs.map((l) => l.toUpperCase()).join(", ")} audio (going by the release name)</div> : null}
                  </li>
                ))}
              </Group>
            )}
            {switches.length > 0 && (
              <Group title="Switched: plays from this release instead of the TorBox copy it uses now" testid="torbox-plan-switch">
                {switches.map((s) => (
                  <li key={s.label} className="rounded-md p-1.5" style={{ border: `1px solid ${s.compare === "lower" || s.edition ? AMBER : "var(--line)"}` }}>
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-mono text-xs font-bold">{s.label}</span>
                      <StatusChip tone={compareTone(s.compare)} size="xs">{COMPARE_LABEL[s.compare]}</StatusChip>
                    </div>
                    <div className="mt-0.5 break-all font-mono text-xs text-ink-dim">
                      {s.from} → {s.file ? `${s.file.split("/").pop()} (${debridSize(s.file_size ?? 0)})` : "matched once it's added"}
                    </div>
                    {s.compare === "lower" && s.why && <div className="text-xs" style={{ color: AMBER }}>Lower quality: {s.why}</div>}
                    {s.edition && <div className="text-xs" style={{ color: AMBER }}>A different cut: {s.edition}</div>}
                  </li>
                ))}
              </Group>
            )}
            {plan.fill.length > 0 && (
              <Group title="Filled: no file yet, linked from TorBox" testid="torbox-plan-fill">
                {plan.fill.map((f) => (
                  <li key={f.label} className="font-mono text-xs">
                    <span className="font-bold">{f.label}</span> {f.file ? `← ${f.file.split("/").pop()}` : "(if the release holds it)"}
                  </li>
                ))}
              </Group>
            )}
            {plan.stay.length > 0 && (
              <Group title="Stays as it is" testid="torbox-plan-stay">
                {plan.stay.map((s) => <li key={s.label} className="text-xs"><span className="font-mono font-bold">{s.label}</span> — {s.reason}</li>)}
              </Group>
            )}
            {swaps.length > 0 && (
              <p data-testid="torbox-plan-gates" className="m-0 mt-3 text-xs text-ink-dim">
                Each replaced file is checked first: TorBox&apos;s copy must show up in the mount and be read by ffprobe, and run within {toleranceWords(plan.tolerance_seconds)} of
                your file. A file that fails stays on disk, untouched. Frees {debridSize(plan.freed_bytes)}. If TorBox ever loses the release, those files need downloading again.
              </p>
            )}
            {!plan.usable && plan.why && <Note tone="reject">{plan.why}</Note>}
          </>
        )}
        {error && <div role="alert" className="mt-3 rounded-lg p-2.5 text-sm" style={{ color: "var(--reject-text)", background: "var(--reject-soft)" }}>{error}</div>}
        <div className="mt-4 flex justify-end gap-2.5">
          <button ref={cancelRef} onClick={onClose} disabled={busy} className="rounded-lg px-4 py-2 text-base font-semibold" style={{ border: "1px solid var(--line)", color: "var(--ink-dim)" }}>Cancel</button>
          <button onClick={() => void confirm()} disabled={!canGo} className="rounded-lg px-4 py-2 text-base font-semibold disabled:opacity-50"
            style={{ background: swaps.length ? "var(--reject)" : "linear-gradient(150deg, var(--accent), var(--accent-deep))", color: "var(--accent-ink)" }}>
            {busy ? "Starting…" : "Take from TorBox"}
          </button>
        </div>
      </div>
    </Modal>
  );
}

function Group({ title, testid, children }: { title: string; testid: string; children: React.ReactNode }) {
  return (
    <div data-testid={testid} className="mt-3">
      <div className="text-xs font-bold uppercase tracking-wide text-ink-faint">{title}</div>
      <ul className="thin-scroll m-0 mt-1 max-h-56 list-none space-y-1 overflow-y-auto p-0">{children}</ul>
    </div>
  );
}

function Note({ children, tone }: { children: React.ReactNode; tone?: "reject" }) {
  return <p className="m-0 mt-2 rounded-md p-2 text-xs" style={{ border: "1px solid var(--line)", color: tone === "reject" ? "var(--reject-text)" : "var(--ink-dim)" }}>{children}</p>;
}

function PickResults({ summary, onClose }: { summary: PickSummary; onClose: () => void }) {
  return (
    <div data-testid="torbox-pick-results" className="mt-2 rounded-lg p-2.5 text-sm" style={{ border: "1px solid var(--line)", background: "var(--panel)" }}>
      <div className="flex items-center gap-2">
        <span className="font-semibold">{pickSummaryLine(summary)}</span>
        <button className="ml-auto text-xs text-ink-faint" onClick={onClose}>Dismiss</button>
      </div>
      <ul className="m-0 mt-1 list-none p-0">
        {summary.results.map((r, i) => (
          <li key={i} className="flex flex-wrap items-center gap-2">
            <span className="font-mono text-xs">{r.label}</span>
            {r.done
              ? <span style={{ color: "var(--good-text)" }}>{r.action === "linked" ? "Linked from TorBox" : r.action === "switched" ? "Switched to this release" : `Replaced${r.bytes ? ` · ${debridSize(r.bytes)} freed` : ""}`}{r.note ? `. ${r.note}` : ""}</span>
              : <span className="text-ink-dim">Stayed as it was: {r.reason}</span>}
            {r.warnings?.map((w) => <span key={w} className="text-xs" style={{ color: AMBER }}>{w}</span>)}
          </li>
        ))}
      </ul>
    </div>
  );
}
