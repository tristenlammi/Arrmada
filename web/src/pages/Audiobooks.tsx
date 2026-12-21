import { Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link, Navigate, useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { LINKS } from "../lib/links";
import { appsFor, devicePlatform, newDevice, type AudioApp, type DevicePlatform } from "../lib/audioApps";
import { usePoll } from "../lib/usePoll";
import { ApiError, api, type AudioListening, type AudioPlace, type AudioRemoved, type AudioShelf, type MyAudio } from "../lib/api";
import { useMe } from "../lib/me";
import { posterThumb } from "../lib/img";
import { lazyPage } from "../lib/lazyPage";
import { useTabParam } from "../lib/useTabParam";
import { TabPanel, Tabs, type TabItem } from "../ui/Tabs";
import { useConfirm } from "../ui/Confirm";
import { PageHeader } from "../components/PageHeader";
import { ShelfRow } from "../components/audiobooks/ShelfRow";
import { AllAudiobooks } from "../components/audiobooks/AllAudiobooks";
import { BookSheet } from "../components/audiobooks/BookSheet";
import { Cover } from "../components/audiobooks/BookCard";
import { Card, DailyBars, DaysPicker, Field, Loading, Sessions, Totals, addresses, danger, fmtAgo, fmtClock, ghost, primary } from "./audiobooks/shared";
import { Page } from "../ui/Page";

// The admin tabs are their own chunk: requesters never download them.
const AudiobooksAdmin = lazyPage(() => import("./AudiobooksAdmin"), "AudiobooksAdmin");
// So is "Read on your e-reader" (the OPDS catalogue), shared with My shelf.
const EReaderPanel = lazyPage(() => import("../components/EReaderPanel"), "EReaderPanel");

// Audiobooks is where people listen. Everyone gets Listen — their shelves, the whole
// library and a sheet for each book, played right here in the mini-player — and Apps &
// devices: how to connect a listening app (Lissen, or anything that speaks
// Audiobookshelf), the password it takes and their devices. Admins also get who may
// connect and everyone's listening (how much and when — never what); the server's own
// settings are in Settings → Book server, and the Audiobookshelf import in Settings →
// Import & migrate. Nobody sees anyone else's places.

type Tab = "listen" | "apps" | "people" | "listening";
const TABS: TabItem<Tab>[] = [
  { key: "listen", label: "Listen" },
  { key: "apps", label: "Apps & devices" },
  { key: "people", label: "People" },
  { key: "listening", label: "Listening" },
];
const ALL_TABS = TABS.map((t) => t.key);
const EVERYONE: readonly Tab[] = ["listen", "apps"];

export function Audiobooks({ chrome = true }: { chrome?: boolean }) {
  const { user } = useMe();
  const admin = user?.role === "admin";
  // The old Server tab's address (bookmarks, health links) opens Settings → Book server.
  const [params] = useSearchParams();
  if (admin && params.get("tab") === "server") return <Navigate to={LINKS.audiobookServer} replace />;
  // So does the old Import tab's, for the Audiobookshelf import in Settings → Import & migrate.
  if (admin && params.get("tab") === "import") return <Navigate to={LINKS.audiobookshelfImport} replace />;
  return <AudiobooksPage chrome={chrome} admin={admin} />;
}

function AudiobooksPage({ chrome, admin }: { chrome: boolean; admin: boolean }) {
  // A link to an admin tab from anyone else lands on Listen.
  const allowed = admin ? ALL_TABS : EVERYONE;
  const [tab, setTab] = useTabParam(allowed, "listen");
  const tabs = TABS.filter((t) => allowed.includes(t.key));
  return (
    <>
      {chrome && <PageHeader title="Audiobooks" />}
      <Page>
        {!chrome && <h1 className="m-0 mb-1 text-xl font-bold">Audiobooks</h1>}
        <div className="mb-4 flex flex-wrap items-start justify-between gap-3">
          <p className="m-0 max-w-[70ch] text-base text-ink-dim">
            Listen right here, or in a listening app. Your place follows you between them.
          </p>
          {admin && <Link to={LINKS.audiobookServer} className="flex-none rounded-lg px-3 py-1.5 text-sm font-semibold" style={{ border: "1px solid var(--line)", background: "var(--panel-2)", color: "var(--ink)" }}>Configure →</Link>}
        </div>
        <Tabs tabs={tabs} value={tab} onChange={setTab} idPrefix="audiobooks" label="Audiobooks sections" />
        <TabPanel idPrefix="audiobooks" value={tab}>
          {tab === "listen" ? <ListenView /> : tab === "apps" ? <AppsView /> : (
            <Suspense fallback={<Loading />}>
              <AudiobooksAdmin tab={tab} />
            </Suspense>
          )}
        </TabPanel>
      </Page>
    </>
  );
}

// --- Listen -----------------------------------------------------------------------

function ListenView() {
  const [params, setParams] = useSearchParams();
  const location = useLocation();
  const navigate = useNavigate();
  const book = params.get("book") ?? "";
  const [data, setData] = useState<MyAudio | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [shelves, setShelves] = useState<AudioShelf[] | null>(null);
  const [blocked, setBlocked] = useState<string | null>(null);
  const loadMine = useCallback(() => api.myAudio().then((d) => { setData(d); setError(null); }).catch((e) => setError((e as Error).message)), []);
  const loadShelves = useCallback(() => api.audioShelves().then((r) => { setShelves(r.shelves); setBlocked(null); }).catch((e) => {
    // 403: switched off, or this account isn't allowed — said in words below.
    if (e instanceof ApiError && e.status === 403) setBlocked(e.message);
    else setShelves([]);
  }), []);
  useEffect(() => { void loadMine(); void loadShelves(); }, [loadMine, loadShelves]);

  // The sheet lives in the address (?book=), so Back closes it and a link opens it. Closing
  // one this page opened steps back over its entry, so Back afterwards leaves the page
  // rather than opening the sheet again.
  const openBook = (key: string) => setParams((p) => { const n = new URLSearchParams(p); n.set("book", key); return n; }, { state: { bookSheet: true } });
  // A sheet closing (its button or Back): whatever was just played moves up the shelves.
  const hadBook = useRef(book);
  useEffect(() => {
    if (hadBook.current && !book) void loadShelves();
    hadBook.current = book;
  }, [book, loadShelves]);
  const closeBook = () => {
    if ((location.state as { bookSheet?: boolean } | null)?.bookSheet) navigate(-1);
    else setParams((p) => { const n = new URLSearchParams(p); n.delete("book"); return n; }, { replace: true });
  };
  const changed = () => { void loadMine(); void loadShelves(); };

  if (!data) return <Loading error={error} />;
  if (!data.allowed) {
    return <Card title="Not available">
      <p className="m-0 text-base text-ink-dim">Your account isn't set up for audiobooks. Ask an admin.</p>
    </Card>;
  }
  if (!data.enabled || blocked) {
    return <Card title="Switched off">
      <p className="m-0 text-base text-ink-dim">Audiobooks are switched off at the moment, so there's nothing to listen to yet.</p>
    </Card>;
  }
  const places = new Map(data.places.map((p) => [p.item_key, p]));
  return (
    <div className="flex flex-col gap-6">
      <CheckPlaces places={data.places} onOpen={openBook} />
      {shelves === null ? <Loading /> : shelves.map((s) => <ShelfRow key={s.id} shelf={s} onOpen={openBook} />)}
      <AllAudiobooks onOpen={openBook} />
      {data.removed?.length > 0 && <RemovedCard removed={data.removed} onChange={changed} />}
      <MyListeningCard />
      {book && (
        <BookSheet key={book} itemKey={book} place={places.get(book)} onClose={closeBook} onOpenBook={openBook} onChanged={changed} />
      )}
    </div>
  );
}

// CheckPlaces lists books whose place needs a look: a later spot an app sent that wasn't
// used, or a jump that's held until listening carries on. The book sheet has the actions.
function CheckPlaces({ places, onOpen }: { places: AudioPlace[]; onOpen: (key: string) => void }) {
  const list = places.filter((p) => p.offer || (p.pending_position != null && !p.finished));
  if (list.length === 0) return null;
  return (
    <Card title="Check your place" note="Something sent a different spot for these. Open one to keep the right place.">
      {list.map((p) => (
        <button key={p.item_key} onClick={() => onOpen(p.item_key)} className="flex w-full items-center gap-3 py-2 text-left" style={{ borderTop: "1px solid var(--line-soft)" }}>
          <Cover src={p.cover_url ? posterThumb(p.cover_url) : undefined} title={p.title} className="w-[44px] flex-none" small />
          <span className="min-w-0 flex-1">
            <span className="block truncate text-md font-semibold">{p.title}</span>
            <span className="block truncate text-sm text-ink-dim">
              {p.offer
                ? <>A later spot (<b>{fmtClock(p.offer.position)}</b>) wasn't used — use it?</>
                : <>A jump to <b>{fmtClock(p.pending_position ?? 0)}</b> is waiting to be kept</>}
            </span>
          </span>
          <span className="flex-none text-sm font-semibold" style={{ color: "var(--accent-text)" }}>Open</span>
        </button>
      ))}
    </Card>
  );
}

// --- Apps & devices -----------------------------------------------------------------

function AppsView() {
  const { external, booksEnabled } = useMe();
  const [data, setData] = useState<MyAudio | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [pick, setPick] = useState<AudioApp["id"] | null>(null);
  const load = () => api.myAudio().then(setData).catch((e) => setError((e as Error).message));
  useEffect(() => { load(); }, []);
  if (!data) return <Loading error={error} />;

  if (!data.allowed) {
    return <Card title="Not available">
      <p className="m-0 text-base text-ink-dim">Your account isn't set up to use the audiobook server. Ask an admin.</p>
    </Card>;
  }
  return (
    <div className="flex max-w-form flex-col gap-4">
      <AppSetup data={data} external={external} onData={setData} pick={pick} onPick={setPick} />
      {data.devices.length > 0 && <DevicesCard data={data} onChange={load} />}
      {booksEnabled && (
        <Suspense fallback={null}>
          <EReaderPanel password={{ has: hasAccountPassword(data), allowed: data.allowed }} />
        </Suspense>
      )}
      <div className="rounded-xl px-4 py-2.5 text-sm text-ink-dim" style={{ background: "var(--panel-2)", border: "1px solid var(--line-soft)" }}>
        Your places moved to Listen: open a book there to see where you're up to and put back an earlier place.
      </div>
    </div>
  );
}

// AppSetup walks someone through listening: pick how (this page, or an app for their
// phone — only apps actually tried with Arrmada are called working), then for an app the
// password it takes, the exact fields to type in, and a wait for the phone to sign in,
// which ticks green on its own.
function AppSetup({ data, external, onData, pick, onPick }: {
  data: MyAudio; external: boolean; onData: (d: MyAudio) => void; pick: AudioApp["id"] | null; onPick: (id: AudioApp["id"] | null) => void;
}) {
  const [platform, setPlatform] = useState<DevicePlatform>(() => {
    try { return devicePlatform(navigator.userAgent, navigator.maxTouchPoints > 1); } catch { return "other"; }
  });
  const apps = appsFor(platform);
  const chosen = apps.find((a) => a.id === pick) ?? null;
  const servers = addresses(data, external);
  return (
    <Card title="Set up listening" note="Your place is kept in Arrmada, so you can switch between this page and an app any time.">
      <div role="radiogroup" aria-label="Your device" className="mb-3 flex flex-wrap gap-1.5">
        {([["ios", "iPhone or iPad"], ["android", "Android"], ["other", "Computer"]] as const).map(([k, label]) => (
          <button key={k} role="radio" aria-checked={platform === k} onClick={() => { setPlatform(k); onPick(null); }}
            className="rounded-full px-3 py-1 text-sm font-semibold"
            style={platform === k ? { background: "var(--accent-soft)", color: "var(--accent-text)", border: "1px solid var(--accent-line)" } : ghost}>
            {label}
          </button>
        ))}
      </div>
      <ol className="m-0 flex list-none flex-col gap-4 p-0">
        <Step n={1} title="Pick how you'll listen" done={!!chosen}>
          <div role="radiogroup" aria-label="How you'll listen" className="flex flex-col gap-1.5">
            {apps.map((a, i) => (
              <button key={a.id} role="radio" aria-checked={pick === a.id} onClick={() => onPick(a.id)}
                className="flex items-start justify-between gap-3 rounded-lg px-3 py-2 text-left"
                style={pick === a.id ? { background: "var(--accent-soft)", border: "1px solid var(--accent-line)" } : { background: "var(--panel-2)", border: "1px solid var(--line-soft)" }}>
                <span className="min-w-0">
                  <span className="block text-md font-semibold">{a.name}{i === 0 && a.status === "verified" ? <span className="font-normal text-ink-faint"> · recommended</span> : null}</span>
                  <span className="block text-sm text-ink-dim">{a.blurb}</span>
                </span>
                <span className="flex-none rounded-full px-2 py-0.5 text-xs font-bold"
                  style={a.status === "verified" ? { background: "var(--good-soft)", color: "var(--good-text)" } : { background: "var(--avoid-soft)", color: "var(--avoid-text)" }}>
                  {a.status === "verified" ? "Works" : "Not tested yet"}
                </span>
              </button>
            ))}
          </div>
        </Step>

        {chosen?.id === "web" && (
          <Step n={2} title="Open Listen and press play" done={false}>
            <p className="m-0 text-sm text-ink-dim">
              Nothing to install and no password: pick a book on the <Link to="/audiobooks" className="font-semibold" style={{ color: "var(--accent-text)" }}>Listen</Link> tab.
              {platform === "ios" && <> On an iPhone, add Arrmada to your Home Screen first (Share → Add to Home Screen) and listen from there: it keeps playing with the screen locked, with the controls on the lock screen.</>}
              {platform === "android" && <> On Android, Add to Home screen from the browser's menu gives you an app icon and lock-screen controls.</>}
            </p>
          </Step>
        )}

        {chosen && chosen.id !== "web" && (
          <>
            {chosen.status === "untested" && (
              <li className="rounded-lg px-3 py-2 text-sm" style={{ background: "var(--avoid-soft)", border: "1px solid var(--avoid)" }}>
                {chosen.name} hasn't been tried with Arrmada on a phone yet. It speaks the same language as the apps that work, so it may well — if it does (or doesn't), tell your admin.
                {platform === "ios" && <> Listening right here works on an iPhone today.</>}
              </li>
            )}
            <Step n={2} title="Your password" done={data.has_password}>
              <PasswordNote data={data} onSaved={onData} />
            </Step>
            <Step n={3} title={`Enter these in ${chosen.name}`} done={false}>
              {!data.enabled && <div className="mb-2 text-sm" style={{ color: "var(--avoid-text)" }}>The audiobook server is switched off at the moment, so apps can't connect yet.</div>}
              {data.enabled && !data.running && <div className="mb-2 text-sm" style={{ color: "var(--avoid-text)" }}>The server is switched on but not running{data.error ? `: ${data.error}` : ""}.</div>}
              {chosen.url && <p className="m-0 mb-2 text-sm text-ink-dim">Get it from <a href={chosen.url} target="_blank" rel="noreferrer" className="underline" style={{ color: "var(--accent-text)" }}>{chosen.url.replace(/^https?:\/\//, "")}</a>, then sign in with:</p>}
              <Field label="Server type" value="Audiobookshelf" />
              {servers.map((s, i) => <Field key={i} label={s.label} value={s.value} note={s.note} />)}
              {external && !data.public_url && <div className="mb-2 text-sm text-ink-dim">The server address works on the home network. Open this page at home to see it.</div>}
              <Field label="Username" value={data.username} />
              <div className="text-sm text-ink-faint">Password: {hasAccountPassword(data) ? "your Arrmada password." : "the Arrmada password you set in step 2."}</div>
            </Step>
            {data.has_password && <WaitForDevice data={data} onData={onData} />}
          </>
        )}
      </ol>
    </Card>
  );
}

function Step({ n, title, done, children }: { n: number; title: string; done: boolean; children: React.ReactNode }) {
  return (
    <li className="flex gap-3">
      <span aria-hidden className="mt-0.5 grid h-6 w-6 flex-none place-items-center rounded-full text-sm font-bold"
        style={done ? { background: "var(--good)", color: "var(--accent-ink)" } : { background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink-dim)" }}>
        {done ? "✓" : n}
      </span>
      <div className="min-w-0 flex-1">
        <h3 className="m-0 mb-1.5 text-md font-bold">{title}{done && <span className="sr-only"> (done)</span>}</h3>
        {children}
      </div>
    </li>
  );
}

// WaitForDevice is "Waiting for your phone…": it checks every few seconds while the page
// is visible, for up to ten minutes, and ticks green naming the device that signed in.
const WAIT_MS = 4000;
const WAIT_FOR = 10 * 60_000;
function WaitForDevice({ data, onData }: { data: MyAudio; onData: (d: MyAudio) => void }) {
  const [known] = useState(() => new Set(data.devices.map((d) => d.id)));
  const [since, setSince] = useState(() => performance.now());
  const [now, setNow] = useState(since);
  const found = newDevice(data.devices, known);
  const waiting = !found && now - since < WAIT_FOR;
  usePoll(async () => {
    setNow(performance.now());
    onData(await api.myAudio());
  }, waiting ? WAIT_MS : null, { immediate: false });
  return (
    <Step n={4} title={found ? "Signed in" : "Waiting for your phone…"} done={!!found}>
      {found ? (
        <div role="status" className="text-base font-semibold" style={{ color: "var(--good-text)" }}>
          {[found.device, found.client].filter(Boolean).join(" · ") || "An app"} signed in ✓
        </div>
      ) : waiting ? (
        <div role="status" className="text-sm text-ink-dim">Sign in from the app; this ticks green as soon as it connects.</div>
      ) : (
        <div className="text-sm text-ink-dim">
          Nothing signed in yet. <button onClick={() => { const t = performance.now(); setSince(t); setNow(t); }} className="font-semibold" style={{ color: "var(--accent-text)" }}>Keep waiting</button>
        </div>
      )}
    </Step>
  );
}

function DevicesCard({ data, onChange }: { data: MyAudio; onChange: () => void }) {
  return (
    <Card title="Your devices" note="Apps signed in as you. Sign one out if you lose the phone or stop using it.">
      {data.devices.map((d) => (
        <div key={d.id} className="flex items-center justify-between gap-3 py-1.5 text-base" style={{ borderTop: "1px solid var(--line-soft)" }}>
          <div className="min-w-0">
            <div className="truncate font-semibold">{d.device || d.client || "App"}{d.client && d.device && d.device !== d.client ? <span className="font-normal text-ink-faint"> · {d.client}</span> : null}</div>
            <div className="text-xs text-ink-faint">Signed in {fmtAgo(d.created_at)} · last used {fmtAgo(d.last_used_at)}</div>
          </div>
          <button onClick={() => api.revokeMyDevice(d.id).then(onChange)} className="flex-none rounded-lg px-2.5 py-1 text-sm font-semibold" style={danger}>Sign out</button>
        </div>
      ))}
    </Card>
  );
}

// PasswordNote says which password apps take: the Arrmada one. Someone who only signs in
// with Plex or Jellyfin has none yet and is sent to Me to set it. An audiobook password
// set before apps used the Arrmada one still works, and can be removed here.
function PasswordNote({ data, onSaved }: { data: MyAudio; onSaved: (d: MyAudio) => void }) {
  const confirm = useConfirm();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const remove = async () => {
    const ok = await confirm({ title: "Remove your old audiobook password?", body: "Your listening apps will be signed out. Sign them in again with your Arrmada password.", confirmLabel: "Remove", tone: "danger" });
    if (!ok) return;
    setBusy(true); setError(null);
    try { onSaved(await api.removeAudioPassword()); } catch (e) { setError((e as Error).message); } finally { setBusy(false); }
  };
  return (
    <div className="flex flex-col gap-1.5 text-sm text-ink-dim">
      {hasAccountPassword(data) ? (
        <p className="m-0">Apps sign in with your <b>Arrmada username and password</b>, the ones you use on this site.</p>
      ) : (
        <p className="m-0">
          Apps sign in with an Arrmada password, and your account doesn't have one yet because you sign in with Plex or Jellyfin.{" "}
          <Link to="/me" className="font-semibold" style={{ color: "var(--accent-text)" }}>Set a password on your Me page</Link>, then use it in the app. You can keep signing in here the way you do now.
        </p>
      )}
      {data.old_password && (
        <p className="m-0">
          Your old audiobook password still works too.{" "}
          <button type="button" onClick={remove} disabled={busy} className="font-semibold disabled:opacity-60" style={{ color: "var(--reject-text)" }}>Remove it</button>
        </p>
      )}
      {error && <div style={{ color: "var(--reject-text)" }}>{error}</div>}
    </div>
  );
}

/** Whether the person has an Arrmada password of their own (older servers only say has_password). */
function hasAccountPassword(d: MyAudio): boolean {
  return d.account_password ?? d.has_password;
}

// RemovedCard lists places an app removed ("discard progress" in the app). They're kept
// for 90 days, and Restore puts one back exactly where it was.
function RemovedCard({ removed, onChange }: { removed: AudioRemoved[]; onChange: () => void }) {
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const restore = async (key: string) => {
    setBusy(key); setError(null);
    try { await api.undiscardAudio(key); onChange(); } catch (e) { setError((e as Error).message); } finally { setBusy(null); }
  };
  return (
    <Card title="Recently removed" note="Places an app removed in the last 90 days. Restore one to put it back where it was.">
      {removed.map((r) => (
        <div key={r.item_key} className="flex items-center gap-3 py-2" style={{ borderTop: "1px solid var(--line-soft)" }}>
          <div className="h-[40px] w-[40px] flex-none overflow-hidden rounded-md" style={{ background: "var(--panel-2)" }}>
            {r.cover_url && <img src={posterThumb(r.cover_url)} alt="" className="h-full w-full object-cover" loading="lazy" />}
          </div>
          <div className="min-w-0 flex-1">
            <div className="truncate text-md font-semibold">{r.title}</div>
            <div className="text-xs text-ink-faint">{r.finished ? "Finished" : fmtClock(r.position)} · removed {fmtAgo(r.discarded_at)}{r.device ? ` in ${r.device}` : ""}</div>
          </div>
          <button onClick={() => restore(r.item_key)} disabled={busy !== null} className="flex-none rounded-lg px-2.5 py-1 text-sm font-semibold disabled:opacity-60" style={primary}>{busy === r.item_key ? "Restoring…" : "Restore"}</button>
        </div>
      ))}
      {error && <div className="mt-1 text-sm" style={{ color: "var(--reject-text)" }}>{error}</div>}
    </Card>
  );
}

function MyListeningCard() {
  const [days, setDays] = useState(30);
  const [data, setData] = useState<AudioListening | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => { api.myAudioListening(days).then(setData).catch((e) => setError((e as Error).message)); }, [days]);
  const perDay = useMemo(() => new Map((data?.daily ?? []).map((d) => [d.day, d.seconds])), [data]);
  return (
    <Card title="Your listening" right={<DaysPicker days={days} setDays={setDays} />}>
      {!data ? <Loading error={error} /> : (
        <>
          <Totals t={data.totals[0]} />
          <DailyBars since={data.since} days={data.days} perDay={perDay} />
          <div className="mb-1 mt-4 text-base font-bold">Sessions</div>
          <Sessions list={data.sessions} />
        </>
      )}
    </Card>
  );
}
