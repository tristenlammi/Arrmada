import { useState } from "react";
import { debridApi, debridSize, type DebridCheck, type DebridMount, type DebridState, type DebridStatus } from "../../lib/debridApi";
import { useMe } from "../../lib/me";
import { setQueryData, useQuery } from "../../lib/query";
import { Button, useToast } from "../../ui";
import { Field } from "../../ui/Field";
import { Input } from "../../ui/Input";

// Debrid (TorBox), admin only, under Download clients on Settings → Connections. It's off
// by default; this card is the only place it shows while off. Turning it on checks the
// account first (a paid plan is needed). The key is write-only: it's never shown back,
// only whether one is saved.
export const DEBRID_QUERY = "debrid-status";

const STATES: { key: DebridState; label: string; hint: string }[] = [
  { key: "off", label: "Off", hint: "Arrmada doesn't use TorBox at all." },
  { key: "on", label: "On", hint: "Shows which of your files TorBox has cached." },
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
        your media server&apos;s containers. The setup guide has the steps.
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
  const [busy, setBusy] = useState<"" | "key" | "test" | "clear" | "sweep" | "dismiss" | DebridState>("");
  const [error, setError] = useState<string | null>(null);
  const [check, setCheck] = useState<DebridCheck | null>(null);

  const data = q.data;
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
    toast("Checking your library against TorBox. The badges update when it's done.");
  });
  const setState = (to: DebridState) => run(to, async () => {
    const s = await debridApi.setState(to);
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
          {STATES.find((s) => s.key === data.state)?.label ?? "Off"}
        </span>
      </div>
      <p className="m-0 text-xs text-ink-faint">
        Optional. TorBox keeps a large cache of torrents. With this on, Arrmada shows which of your films and
        episodes TorBox has cached. It never deletes or changes a local file. Needs a paid TorBox plan.
      </p>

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
              disabled={on || blocked || busy !== ""}
              title={blocked ? "Save a key first" : s.hint}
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
      {data.state !== "off" && (
        <div>
          <Button size="sm" variant="secondary" onClick={() => void sweepNow()} busy={busy === "sweep"} busyLabel="Starting…"
            title="Ask TorBox now about every film and episode, instead of waiting for the daily check">
            Check library now
          </Button>
        </div>
      )}
      {data.state !== "off" && data.mount_problem && (
        <p role="alert" className="m-0 text-sm" style={{ color: "var(--reject-text)" }}>{data.mount_problem}</p>
      )}
      {data.state !== "off" && <MountLogin />}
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
          {sweep.no_hash > 0 ? ` ${sweep.no_hash.toLocaleString()} have no recorded torrent, so they can't be checked.` : ""}
        </p>
      )}
    </div>
  );
}
