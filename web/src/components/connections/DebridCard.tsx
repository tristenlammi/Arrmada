import { useEffect, useState } from "react";
import { ApiError } from "../../lib/api";
import {
  EQUIV_RATE_MAX, EQUIV_RATE_MIN, debridApi, debridSize, equivalentsLine, type DebridCheck, type DebridEquivalents, type DebridKeeper,
  type DebridMount, type DebridState, type DebridStatus, type DebridTurnOff, type DebridTurnOffMode, type DebridUnavailable,
  type DebridUnfinishedDelete,
} from "../../lib/debridApi";
import { useMe } from "../../lib/me";
import { setQueryData, useQuery } from "../../lib/query";
import { Button, ConfirmDialog, useToast } from "../../ui";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";
import { DebridSearchActivity } from "./DebridSearchActivity";

// Debrid (TorBox), admin only, under Download clients on Settings → Connections. It's off
// by default; this card is the only place it shows while off. Turning it on checks the
// account first (a paid plan is needed). The key is write-only: it's never shown back,
// only whether one is saved.
export const DEBRID_QUERY = "debrid-status";

// The setup guide: the rclone mounts and container paths TorBox playback needs.
export const DEBRID_GUIDE = "https://github.com/tristenlammi/Arrmada/blob/main/docs/debrid.md";

function GuideLink({ children = "setup guide" }: { children?: string }) {
  return <a href={DEBRID_GUIDE} target="_blank" rel="noreferrer" className="underline" style={{ color: "var(--accent-text)" }}>{children}</a>;
}

const STATES: { key: DebridState; label: string; hint: string }[] = [
  { key: "off", label: "Off", hint: "Arrmada doesn't use TorBox at all." },
  { key: "on", label: "On", hint: "Shows which of your files TorBox has cached, and lets new requests and Delete (Locally) use TorBox. Playback needs the setup guide done first." },
  { key: "paused", label: "Paused", hint: "Keeps what's there; nothing new goes to TorBox." },
];

function CheckLine({ c }: { c: DebridCheck }) {
  if (!c.ok) {
    return <p role="alert" className="m-0 text-sm" style={{ color: "var(--reject-text)" }}>{c.error || "The check failed."}</p>;
  }
  const a = c.account;
  if (!a) return null;
  const parts = [`${a.plan_name} plan`, `${a.slots} download slot${a.slots === 1 ? "" : "s"}`];
  if (a.permanent_bytes > 0) parts.push(`${debridSize(a.permanent_bytes)} permanent storage`);
  return <p role="status" className="m-0 text-sm" style={{ color: "var(--good-text)" }}>Connected: {parts.join(" · ")}</p>;
}

function plural(n: number, one: string, many = `${one}s`): string {
  return `${n.toLocaleString()} ${n === 1 ? one : many}`;
}

function when(unix: number): string {
  return new Date(unix * 1000).toLocaleString();
}

// KeeperLine is the keeper's last run: TorBox removes items nobody has read for 30 days,
// and the keeper adds them back.
function KeeperLine({ k }: { k?: DebridKeeper }) {
  if (!k) return <p className="m-0 text-xs text-ink-faint">Keeper: hasn&apos;t run yet. It checks every hour that TorBox still has your files.</p>;
  const parts = [`Keeper: last checked ${when(k.at)}.`];
  if (k.readded > 0 || k.found > 0) parts.push(`Added back ${plural(k.readded + k.found, "item")} TorBox had removed.`);
  parts.push(`${plural(k.readded_total, "item")} added back so far.`);
  if (k.waiting > 0) parts.push(`${plural(k.waiting, "item")} left for the next check.`);
  return (
    <div className="flex flex-col gap-0.5" aria-label="TorBox keeper">
      <p className="m-0 text-xs text-ink-faint">{parts.join(" ")}</p>
      {k.error && <p role="alert" className="m-0 text-xs" style={{ color: "var(--reject-text)" }}>Last check failed: {k.error}</p>}
    </div>
  );
}

// EquivalentsSearch is the paced search for other releases TorBox has cached, for files it
// doesn't have exactly (most of a library Radarr or Sonarr imported has no recorded
// torrent), with its pace. It only records what it finds; Delete (Locally) is still the
// admin's, file by file.
function EquivalentsSearch({ e, busy, onRate }: { e: DebridEquivalents; busy: boolean; onRate: (n: number) => void }) {
  const [rate, setRate] = useState(String(e.per_hour));
  useEffect(() => setRate(String(e.per_hour)), [e.per_hour]);
  const n = Number(rate);
  const valid = Number.isInteger(n) && n >= EQUIV_RATE_MIN && n <= EQUIV_RATE_MAX;
  return (
    <div aria-label="Search for other releases" className="flex flex-col gap-1.5">
      <p data-testid="debrid-equivalents" className="m-0 text-xs text-ink-faint">
        {equivalentsLine(e)}
        {(e.failed ?? 0) > 0 ? ` ${plural(e.failed ?? 0, "search", "searches")} failed; each is tried again in a day.` : ""}
      </p>
      <DebridSearchActivity />
      <p className="m-0 text-xs text-ink-faint">
        For files TorBox doesn&apos;t have exactly, Arrmada searches your indexers for another release your quality profile accepts, biggest first, a few an hour. Torrent indexers only. Each search may also fetch a few .torrent files from your indexers. Everything is searched once before anything is searched again. Where nothing was found it looks again after 30 days, then 60, then every 90 (new titles: a day later). Where another release was found it doesn&apos;t search again; the daily library check asks TorBox if it still has it. Keep local titles are skipped. It only notes what it finds.
      </p>
      <div className="flex flex-wrap items-end gap-2">
        <Field label="Searches an hour" hint={`${EQUIV_RATE_MIN} to ${EQUIV_RATE_MAX}. Lower is gentler on your indexers.`}>
          <Input type="number" min={EQUIV_RATE_MIN} max={EQUIV_RATE_MAX} step={1} value={rate} onChange={(ev) => setRate(ev.target.value)}
            aria-label="Searches an hour" className="w-24" />
        </Field>
        <Button size="sm" variant="secondary" onClick={() => onRate(n)} disabled={!valid || n === e.per_hour} busy={busy} busyLabel="Saving…">Save</Button>
      </div>
    </div>
  );
}

// UnavailableList is the TorBox items the keeper can't add back. Their films and episodes
// are searched for again; the links stay until something replaces them.
function UnavailableList({ items }: { items: DebridUnavailable[] }) {
  return (
    <div role="alert" aria-label="Not available on TorBox" className="flex flex-col gap-1 text-sm" style={{ color: "var(--reject-text)" }}>
      <span className="font-semibold">No longer available on TorBox</span>
      <p className="m-0 text-xs text-ink-faint">These are searched for again and download the usual way. They show as missing until then.</p>
      <ul className="m-0 list-disc pl-5 text-xs">
        {items.map((u) => (
          <li key={`${u.torrent_id ?? ""}-${u.name}`}>
            {u.name} ({plural(u.files, "file")}): {u.reason}.
          </li>
        ))}
      </ul>
    </div>
  );
}

// TurnOffProgress is turning off, as it goes.
function TurnOffProgress({ t, busy, onDrop }: { t: DebridTurnOff; busy: boolean; onDrop: () => void }) {
  const done = Math.max(0, t.total - t.left);
  return (
    <div role="status" aria-label="Turning off" className="flex flex-col gap-1.5 rounded-lg p-3 text-sm" style={{ background: "var(--panel-2)" }}>
      <span className="font-semibold">
        {t.mode === "bring_back" ? "Turning off: bringing files back locally" : "Turning off: dropping TorBox files"}
      </span>
      <span className="text-xs text-ink-dim">
        {done.toLocaleString()} of {plural(t.total, "file")} done, {t.left.toLocaleString()} left.
        {t.mode === "drop" && (t.items ?? 0) > 0 ? ` Removing ${plural(t.items ?? 0, "item")} from your TorBox account.` : ""}
      </span>
      {t.mode === "bring_back" && (
        <span className="text-xs text-ink-faint">
          Each one keeps playing from TorBox until its download arrives. TorBox turns off by itself when nothing is left.
          {(t.not_searched ?? 0) > 0 ? ` ${plural(t.not_searched ?? 0, "file")} won't come back because ${t.not_searched === 1 ? "it isn't" : "they aren't"} monitored: turn monitoring on, or drop the rest.` : ""}
        </span>
      )}
      {(t.stuck?.length ?? 0) > 0 && (
        <div role="alert" aria-label="Files that can't be dropped yet" className="flex flex-col gap-1 text-xs" style={{ color: "var(--reject-text)" }}>
          <span className="font-semibold">Can&apos;t drop these yet. Fix the cause; Arrmada tries again every 5 minutes.</span>
          <ul className="m-0 list-disc pl-5">
            {t.stuck!.map((s) => <li key={s.path}><span className="break-all font-mono">{s.path}</span>: {s.error}</li>)}
          </ul>
        </div>
      )}
      {t.mode === "bring_back" && (
        <div>
          <Button size="sm" variant="secondary" onClick={onDrop} busy={busy} busyLabel="Starting…">Drop the rest</Button>
        </div>
      )}
    </div>
  );
}

// UnfinishedDeletes is the Delete (Locally)s a crash or a failure left unsettled. TorBox
// can't turn off until each is settled; one whose original can't be found anywhere can be
// forgotten (only the record goes, never a file).
function UnfinishedDeletes({ items, busy, onForget }: { items: DebridUnfinishedDelete[]; busy: boolean; onForget: (path: string) => void }) {
  return (
    <div role="alert" aria-label="Unfinished Delete (Locally)" className="flex flex-col gap-1 text-sm" style={{ color: "var(--reject-text)" }}>
      <span className="font-semibold">Unfinished Delete (Locally)</span>
      <p className="m-0 text-xs text-ink-faint">Arrmada puts these right by itself every 5 minutes. TorBox can&apos;t turn off until they&apos;re done.</p>
      <ul className="m-0 list-disc pl-5 text-xs">
        {items.map((u) => (
          <li key={u.path}>
            <span className="break-all font-mono">{u.path}</span>{u.error ? `: ${u.error}.` : ""}{" "}
            {u.forgettable && (
              <button type="button" className="underline" style={{ color: "var(--ink)" }} disabled={busy} aria-label={`Forget the unfinished delete of ${u.path}`} onClick={() => onForget(u.path)}>
                Forget it
              </button>
            )}
          </li>
        ))}
      </ul>
    </div>
  );
}

const TURN_OFF_CHOICES = [
  {
    value: "bring_back" as const,
    label: "Bring them back locally",
    hint: "Each one downloads again, a few at a time, and keeps playing from TorBox until it arrives. TorBox turns off when nothing is left.",
  },
  {
    value: "drop" as const,
    label: "Drop them",
    hint: "The links are removed now and those films and episodes show as missing. Monitored ones are searched for again. Only items Arrmada added are removed from your TorBox account.",
    danger: true,
  },
];

// TurnOffDialog asks how to turn off while films or episodes play from TorBox.
function TurnOffDialog({ served, initial, onlyDrop, busy, error, onConfirm, onCancel }: {
  served: number; initial: DebridTurnOffMode; onlyDrop: boolean; busy: boolean; error: string | null;
  onConfirm: (m: DebridTurnOffMode) => void; onCancel: () => void;
}) {
  const [mode, setMode] = useState<DebridTurnOffMode>(initial);
  return (
    <ConfirmDialog<DebridTurnOffMode>
      title="Turn TorBox off"
      body={served > 0
        ? `${plural(served, "film or episode", "films and episodes")} ${served === 1 ? "plays" : "play"} from TorBox. Choose what happens to ${served === 1 ? "it" : "them"}. Local files are never touched.`
        : "Arrmada is still tidying up TorBox items. Choose what happens to anything left. Local files are never touched."}
      choices={TURN_OFF_CHOICES.map((c) => ({ ...c, disabled: onlyDrop && c.value !== "drop" }))}
      choice={mode}
      onChoice={setMode}
      confirmLabel={mode === "drop" ? "Drop them" : "Bring them back"}
      busyLabel="Starting…"
      tone={mode === "drop" ? "danger" : "accent"}
      busy={busy}
      error={error}
      onConfirm={() => onConfirm(mode)}
      onCancel={onCancel}
    />
  );
}

// MountLogin is what rclone needs to mount Arrmada's WebDAV at /mnt/debrid/arrmada. It's
// fetched only when asked for, and the password is shown only then.
function MountLogin() {
  const [m, setM] = useState<DebridMount | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const show = async () => {
    setBusy(true);
    setError(null);
    try {
      setM(await debridApi.mount());
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="flex flex-col gap-1.5">
      <span className="text-sm font-semibold">Playing files from TorBox</span>
      <p className="m-0 text-xs text-ink-faint">
        Films and episodes served from TorBox are links into two rclone mounts, at the same paths in Arrmada&apos;s and
        your media server&apos;s containers. Until you&apos;ve followed the <GuideLink />, nothing plays from TorBox.
      </p>
      {!m ? (
        <div>
          <Button size="sm" variant="secondary" onClick={() => void show()} busy={busy} busyLabel="Loading…">Show mount login</Button>
        </div>
      ) : (
        <dl className="m-0 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs" aria-label="Mount login">
          <dt className="text-ink-faint">WebDAV address</dt>
          <dd className="m-0 break-all font-mono">{`${window.location.origin}${m.path}`}</dd>
          <dt className="text-ink-faint">User</dt>
          <dd className="m-0 font-mono">{m.user}</dd>
          <dt className="text-ink-faint">Password</dt>
          <dd className="m-0 break-all font-mono">{m.password}</dd>
          <dt className="text-ink-faint">Arrmada&apos;s mount</dt>
          <dd className="m-0 break-all font-mono">{m.arrmada_root}</dd>
          <dt className="text-ink-faint">TorBox&apos;s mount</dt>
          <dd className="m-0 break-all font-mono">{m.torbox_root}</dd>
        </dl>
      )}
      {error && <p role="alert" className="m-0 text-sm" style={{ color: "var(--reject-text)" }}>{error}</p>}
    </div>
  );
}

export function DebridCard() {
  const q = useQuery(DEBRID_QUERY, debridApi.status, { staleMs: 0 });
  const { setDebrid } = useMe();
  const toast = useToast();
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState<"" | "key" | "test" | "clear" | "sweep" | "dismiss" | "turnoff" | "forget" | "rate" | DebridState>("");
  // The "forget this unfinished delete" confirmation: its path, or null.
  const [forgetting, setForgetting] = useState<string | null>(null);
  const [forgetError, setForgetError] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [check, setCheck] = useState<DebridCheck | null>(null);
  // The turn-off dialog: which way it opens on, or null when it's closed.
  const [asking, setAsking] = useState<DebridTurnOffMode | null>(null);
  const [askError, setAskError] = useState<string | null>(null);
  const [confirmOn, setConfirmOn] = useState(false);

  const data = q.data;
  const turning = !!data?.turn_off;
  const { refetch } = q;
  // While turning off, the progress (and reaching Off) shows without a reload.
  useEffect(() => {
    if (!turning) return;
    const id = window.setInterval(() => void refetch(), 15_000);
    return () => window.clearInterval(id);
  }, [turning, refetch]);
  const shownState = data?.state;
  useEffect(() => {
    if (shownState) setDebrid(shownState);
  }, [shownState, setDebrid]);

  if (!data) {
    return q.error ? <p role="alert" className="m-0 text-sm" style={{ color: "var(--reject-text)" }}>{q.error.message}</p> : null;
  }

  const apply = (s: DebridStatus) => {
    setQueryData(DEBRID_QUERY, s);
    setDebrid(s.state);
  };
  const run = async (what: typeof busy, fn: () => Promise<void>) => {
    setBusy(what);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy("");
    }
  };

  const saveKey = () => run("key", async () => {
    const r = await debridApi.setKey(key.trim());
    setCheck(r.check);
    apply(r.status);
    if (r.saved) {
      setKey("");
      toast("TorBox key saved");
    }
  });
  const test = () => run("test", async () => setCheck(await debridApi.test()));
  const clear = () => run("clear", async () => { apply(await debridApi.clearKey()); setCheck(null); });
  const sweepNow = () => run("sweep", async () => {
    await debridApi.sweep();
    toast("Checking your library against TorBox. The badges update when it's done. The search for other releases carries on with the next film or season.");
  });
  const setRate = (n: number) => run("rate", async () => {
    apply(await debridApi.setEquivRate(n));
    toast(`Searching for other releases at ${plural(n, "search", "searches")} an hour`);
  });
  const ask = () => {
    setAskError(null);
    setAsking("bring_back");
  };
  const setState = (to: DebridState) => {
    if (to === "off" && ((data.traces ?? 0) > 0 || (data.served ?? 0) > 0)) {
      // Something is still on TorBox: ask what happens to it first.
      ask();
      return Promise.resolve();
    }
    if (to === "on" && data.state !== "on") {
      // On sends new requests to TorBox: make sure the mounts are set up first.
      setConfirmOn(true);
      return Promise.resolve();
    }
    return switchTo(to);
  };
  const forget = async (path: string) => {
    setBusy("forget");
    setForgetError(null);
    try {
      apply(await debridApi.forgetUnfinished(path));
      setForgetting(null);
      toast("Unfinished delete forgotten");
    } catch (e) {
      setForgetError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy("");
    }
  };
  const turnOff = async (mode: DebridTurnOffMode) => {
    setBusy("turnoff");
    setAskError(null);
    try {
      const s = await debridApi.turnOff(mode);
      apply(s);
      setAsking(null);
      toast(s.state === "off" ? "TorBox is off" : mode === "drop" ? "Dropping TorBox files" : "Bringing files back locally");
    } catch (e) {
      setAskError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy("");
    }
  };
  const switchTo = (to: DebridState) => run(to, async () => {
    let s: DebridStatus;
    try {
      s = await debridApi.setState(to);
    } catch (e) {
      if (e instanceof ApiError && e.body?.turn_off_choice === true) {
        // The server found something still on TorBox: ask how to turn off.
        void q.refetch();
        ask();
        return;
      }
      throw e;
    }
    apply(s);
    setCheck(s.check ?? null);
    toast(to === "off" ? "TorBox is off" : to === "on" ? "TorBox is on" : "TorBox is paused");
  });

  const shown = check ?? data.check;
  const sweep = data.last_sweep;
  return (
    <div id="debrid" className="flex scroll-mt-20 flex-col gap-3 rounded-xl p-4" style={{ border: "1px solid var(--line)", background: "var(--panel)" }}>
      <div className="flex items-center justify-between gap-2">
        <span className="text-md font-semibold">Debrid (TorBox)</span>
        <span className="rounded-full px-2 py-0.5 text-xs font-semibold" style={{ background: "var(--panel-2)", color: data.state === "off" ? "var(--ink-faint)" : "var(--accent-text)" }}>
          {turning ? "Turning off" : STATES.find((s) => s.key === data.state)?.label ?? "Off"}
        </span>
      </div>
      <p className="m-0 text-xs text-ink-faint">
        Optional. TorBox keeps a large cache of torrents. With this on, Arrmada shows which of your films and
        episodes TorBox has cached. It never deletes or changes a local file. Needs a paid TorBox plan.
      </p>
      <div role="note" aria-label="TorBox setup needed" className="rounded-md p-2.5 text-xs" style={{ border: "1px solid var(--accent)", background: "var(--panel-2)" }}>
        <span className="font-semibold">Setup needed.</span> A key alone isn&apos;t enough. To play anything from TorBox you
        must follow the <GuideLink />: it sets up two rclone mounts and adds them to Arrmada&apos;s and your media
        server&apos;s containers. Without them, films and episodes from TorBox won&apos;t play.
      </div>

      <Field label="API key" hint={data.key_set ? "A key is saved. It's never shown; type a new one to replace it." : "From torbox.app → Settings → API key."}>
        <Input type="password" value={key} onChange={(e) => setKey(e.target.value)} placeholder={data.key_set ? "••••••••" : "Paste your TorBox API key"} autoComplete="off" spellCheck={false} aria-label="TorBox API key" />
      </Field>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="primary" onClick={() => void saveKey()} disabled={!key.trim()} busy={busy === "key"} busyLabel="Checking…">Save key</Button>
        {data.key_set && <Button size="sm" variant="secondary" onClick={() => void test()} busy={busy === "test"} busyLabel="Testing…">Test</Button>}
        {data.key_set && data.state === "off" && <Button size="sm" variant="secondary" onClick={() => void clear()} busy={busy === "clear"} busyLabel="Removing…">Remove key</Button>}
      </div>
      {shown && <CheckLine c={shown} />}

      <div role="radiogroup" aria-label="TorBox" className="flex flex-wrap gap-2">
        {STATES.map((s) => {
          const on = data.state === s.key;
          const blocked = s.key !== "off" && !data.key_set;
          return (
            <button
              key={s.key}
              role="radio"
              aria-checked={on}
              disabled={on || blocked || turning || busy !== ""}
              title={turning ? "TorBox is turning off" : blocked ? "Save a key first" : s.hint}
              onClick={() => void setState(s.key)}
              className="rounded-md px-3 py-1.5 text-sm font-semibold disabled:cursor-default"
              style={{ border: `1px solid ${on ? "var(--accent)" : "var(--line)"}`, color: on ? "var(--accent-text)" : blocked ? "var(--ink-faint)" : "var(--ink)", background: on ? "var(--panel-2)" : "transparent" }}
            >
              {busy === s.key ? "…" : s.label}
            </button>
          );
        })}
      </div>
      <p className="m-0 text-xs text-ink-faint">{STATES.find((s) => s.key === data.state)?.hint}</p>
      {error && <p role="alert" className="m-0 text-sm" style={{ color: "var(--reject-text)" }}>{error}</p>}
      {data.turn_off && <TurnOffProgress t={data.turn_off} busy={busy === "turnoff"} onDrop={() => { setAskError(null); setAsking("drop"); }} />}
      {asking && (
        <TurnOffDialog
          served={data.served ?? data.turn_off?.left ?? 0}
          initial={asking}
          onlyDrop={!!data.turn_off}
          busy={busy === "turnoff"}
          error={askError}
          onConfirm={(m) => void turnOff(m)}
          onCancel={() => setAsking(null)}
        />
      )}
      {data.state !== "off" && (
        <div>
          <Button size="sm" variant="secondary" onClick={() => void sweepNow()} busy={busy === "sweep"} busyLabel="Starting…"
            title="Ask TorBox now about every film and episode, instead of waiting for the daily check, and carry on searching for other releases">
            Check library now
          </Button>
        </div>
      )}
      {data.state !== "off" && data.mount_problem && (
        <p role="alert" className="m-0 text-sm" style={{ color: "var(--reject-text)" }}>{data.mount_problem}</p>
      )}
      {data.state !== "off" && (data.unfinished_deletes?.length ?? 0) > 0 && (
        <UnfinishedDeletes items={data.unfinished_deletes!} busy={busy !== ""} onForget={(p) => { setForgetError(null); setForgetting(p); }} />
      )}
      {confirmOn && (
        <ConfirmDialog
          title="Turn TorBox on?"
          body={<>New requests will come from TorBox when it has them cached, and Delete (Locally) becomes available. These only play if you&apos;ve followed the <GuideLink /> (rclone mounts plus a path in Arrmada&apos;s and your media server&apos;s containers). If you haven&apos;t, set it up first, or use Paused to just see what TorBox has.</>}
          tone="accent"
          confirmLabel="I've set it up, turn on"
          busyLabel="Turning on…"
          busy={busy === "on"}
          error={null}
          onConfirm={() => { setConfirmOn(false); void switchTo("on"); }}
          onCancel={() => setConfirmOn(false)}
        />
      )}
      {forgetting && (
        <ConfirmDialog
          title="Forget this unfinished delete?"
          body={<>Arrmada stops trying to finish the Delete (Locally) of <span className="break-all font-mono">{forgetting}</span>. Its original file can&apos;t be found, and another file is at that path. No file is touched: only Arrmada&apos;s record of the unfinished delete goes.</>}
          confirmLabel="Forget it"
          busyLabel="Forgetting…"
          busy={busy === "forget"}
          error={forgetError}
          onConfirm={() => void forget(forgetting)}
          onCancel={() => setForgetting(null)}
        />
      )}
      {data.state !== "off" && <MountLogin />}
      {data.state !== "off" && <KeeperLine k={data.keeper} />}
      {data.state !== "off" && (data.unavailable?.length ?? 0) > 0 && <UnavailableList items={data.unavailable!} />}
      {data.state !== "off" && (data.cleanup_failures?.length ?? 0) > 0 && (
        <div role="alert" aria-label="TorBox removals that failed" className="flex flex-col gap-1 text-sm" style={{ color: "var(--reject-text)" }}>
          <span className="font-semibold">Couldn&apos;t remove from your TorBox account</span>
          <ul className="m-0 list-disc pl-5 text-xs">
            {data.cleanup_failures!.map((f) => (
              <li key={f.torrent_id}>
                {f.name || f.torrent_id}: {f.error}.{" "}
                {f.dropped
                  ? "Arrmada stopped trying; remove it on torbox.app if it's still there."
                  : `Tried ${f.attempts} time${f.attempts === 1 ? "" : "s"}; trying again every 5 minutes.`}{" "}
                <button
                  type="button"
                  className="underline"
                  style={{ color: "var(--ink)" }}
                  aria-label={`Dismiss ${f.name || f.torrent_id}`}
                  disabled={busy !== ""}
                  onClick={() => void run("dismiss", async () => apply(await debridApi.dismissCleanup(f.torrent_id)))}
                >
                  Dismiss
                </button>
              </li>
            ))}
          </ul>
        </div>
      )}
      {data.state !== "off" && sweep && (
        <p className="m-0 text-xs text-ink-faint">
          Last library check: {sweep.exact.toLocaleString()} of {sweep.files.toLocaleString()} files cached exactly ({debridSize(sweep.exact_bytes)}).
          {sweep.no_hash > 0 ? ` ${sweep.no_hash.toLocaleString()} have no recorded torrent; the search below looks for another release of them.` : ""}
        </p>
      )}
      {data.state !== "off" && data.equivalents && <EquivalentsSearch e={data.equivalents} busy={busy === "rate"} onRate={(n) => void setRate(n)} />}
    </div>
  );
}
