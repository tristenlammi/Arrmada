import { useId, useState } from "react";
import { type Indexer, type NewIndexer } from "../../lib/api";
import { indexerApi } from "../../lib/indexerApi";
import { usenetIndexerLine } from "../../lib/indexerStatus";
import { secretMoved } from "../../lib/sameEndpoint";
import { useUnsavedGuard } from "../../lib/useUnsavedGuard";
import { useOptionalSettings } from "../../lib/useSettings";
import { describeGoal } from "../../lib/seedingApi";
import { Field } from "../../ui/Field";
import { Switch } from "../../ui/Switch";
import { categoryChoice, categoryState, SearchCategories, type CategoryState } from "./SearchCategories";

// The indexer forms, moved from the old Indexers page into the cards on Settings →
// Connections: editing one (with its seed rules), testing settings before they are saved,
// and the "Used for" pills. INT-04's fixes stay: the pills read "searched for this area",
// and the grids are one column on a phone. Adding one is the preset catalogue in
// AddIndexerModal, which shares the pieces exported here.

export type TestState = { loading?: boolean; ok?: boolean; error?: string; caps?: string };

// Priority only orders results that are otherwise level, so say so wherever it shows.
export const TIE_BREAK_HELP = "Only breaks ties between equally seeded results, such as the same release from two indexers. 1 = preferred.";

export const field = "w-full rounded-lg px-3 py-2 text-md";
export const fieldStyle = { background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" } as const;

// TestLine is a Test's answer: connected (with what the indexer supports) or why not.
export function TestLine({ state }: { state: TestState }) {
  return (
    <div className="mt-2.5 break-words font-mono text-xs" style={{ color: state.ok ? "var(--good-text)" : "var(--reject-text)" }}>
      {state.ok ? `✓ Connected${state.caps ? ` · ${state.caps}` : ""}` : `✕ ${state.error ?? "failed"}`}
    </div>
  );
}

// TestSettings checks what's in a form without saving it. A typed key or password goes
// out for this one check only; with an id, blanks mean the saved ones.
function TestSettings({ body }: { body: () => NewIndexer & { id?: number } }) {
  const [state, setState] = useState<TestState>({});
  const run = async () => {
    setState({ loading: true });
    try {
      const r = await indexerApi.testIndexerSettings(body());
      setState({ ok: r.ok, error: r.error, caps: r.caps_summary });
    } catch (e) {
      setState({ ok: false, error: (e as Error).message });
    }
  };
  return (
    <div className="mt-3">
      <button type="button" onClick={run} disabled={state.loading} className="rounded-lg px-3 py-1.5 text-sm" style={{ border: "1px solid var(--line)", color: "var(--ink-dim)" }}>
        {state.loading ? "Testing…" : "Test these settings"}
      </button>
      {!state.loading && state.ok !== undefined && <TestLine state={state} />}
    </div>
  );
}

// IndexerEditor opens inside an indexer's card: what it says it supports, its tie-break,
// the "Used for" pills (saved at once) and the full form.
export function IndexerEditor({ idx, usenet = false, onSaved, onChanged }: { idx: Indexer; usenet?: boolean; onSaved: () => void; onChanged: () => void | Promise<void> }) {
  return (
    <div className="mt-1 flex flex-col gap-1">
      {idx.kind === "newznab" && (
        // Usenet: without SABnzbd nothing could download what it finds, so searches skip it.
        <div className="text-sm text-ink-dim">{usenetIndexerLine(usenet)}</div>
      )}
      {idx.caps_summary && <div className="break-words text-xs text-ink-faint" title="What this indexer says it supports">{idx.caps_summary}</div>}
      <div className="font-mono text-xs text-ink-faint" title={TIE_BREAK_HELP}>tie-break {idx.priority}</div>
      <MediaPills idx={idx} onChange={onChanged} />
      <EditForm idx={idx} onSaved={onSaved} />
    </div>
  );
}

function EditForm({ idx, onSaved }: { idx: Indexer; onSaved: () => void }) {
  const isTL = idx.kind === "torrentleech";
  const is1337 = idx.kind === "1337x";
  const isMAM = idx.kind === "myanonamouse";
  const isNewznab = idx.kind === "newznab";
  const managed = Boolean(idx.prowlarr_id);
  const [name, setName] = useState(idx.name);
  const [url, setUrl] = useState(idx.url ?? "");
  const [username, setUsername] = useState(idx.username ?? "");
  const [password, setPassword] = useState("");
  const [apiKey, setApiKey] = useState("");
  const [priority, setPriority] = useState(idx.priority);
  const [minSeeders, setMinSeeders] = useState(idx.min_seeders ?? 0);
  const initHours = idx.seed_hours ?? 0;
  const initRatio = idx.seed_ratio ?? 0;
  const [seedEnabled, setSeedEnabled] = useState(idx.seed_enabled ?? true);
  const [seedMode, setSeedMode] = useState<SeedMode>(seedModeOf(idx));
  const [seedRatio, setSeedRatio] = useState(initRatio || 0);
  const [seedTime, setSeedTime] = useState(initHours % 24 === 0 && initHours > 0 ? initHours / 24 : initHours);
  const [seedUnit, setSeedUnit] = useState<"hours" | "days">(initHours % 24 === 0 && initHours > 0 ? "days" : "hours");
  const [enabled, setEnabled] = useState(idx.enabled);
  // Torznab/Newznab only: the native trackers search their own categories.
  const hasCategories = idx.kind === "torznab" || isNewznab;
  const [cats, setCats] = useState<CategoryState>(() => categoryState(idx.search_categories));
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  // A saved key is only sent to the address it was saved for: a changed URL needs it again.
  // (The page doesn't know whether a key is saved; the server only refuses when one is.)
  const keyMoved = !managed && !isTL && !isMAM && secretMoved({ saved: true, typed: apiKey, url, savedUrl: idx.url ?? "" });

  const body = (): NewIndexer => ({
    name,
    kind: idx.kind,
    url: isTL ? undefined : url,
    username: isTL ? username : undefined,
    password: isTL ? password : undefined,
    api_key: apiKey, // blank = keep existing
    categories: idx.categories,
    // Left out for the native trackers, which keep whatever is saved.
    ...(hasCategories ? { search_categories: categoryChoice(cats) } : {}),
    media_types: idx.media_types, // scoping is edited via the pills; preserve it here
    priority,
    min_seeders: minSeeders,
    ...seedBody(seedEnabled, seedMode, seedRatio, seedUnit === "days" ? seedTime * 24 : seedTime),
    enabled,
  });
  // Dirty once the form differs from how it opened.
  const [opened] = useState(() => JSON.stringify(body()));
  const markClean = useUnsavedGuard(JSON.stringify(body()) !== opened);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setSaving(true);
    setError(null);
    try {
      await indexerApi.updateIndexer(idx.id, body());
      markClean();
      onSaved();
    } catch (err) {
      setError((err as Error).message);
    } finally {
      setSaving(false);
    }
  };

  return (
    <form onSubmit={submit} aria-label={`Edit ${idx.name}`} className="mt-3 rounded-lg p-3.5" style={{ background: "var(--panel-2)", border: "1px solid var(--line)" }}>
      {managed && (
        <p className="mb-3 mt-0 text-sm text-ink-dim">
          Managed by Prowlarr: its name, URL and key come from Prowlarr. Change them in Prowlarr; it syncs hourly. Scope, search categories, seeding, minimum seeders, tie-break and on/off below stay yours.
        </p>
      )}
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <Labeled label="Name" hint={managed ? "Change this in Prowlarr; it syncs hourly" : undefined}>
          <input className={field} style={{ ...fieldStyle, ...(managed ? { opacity: 0.6, cursor: "not-allowed" } : {}) }} value={name} onChange={(e) => setName(e.target.value)} required readOnly={managed} aria-readonly={managed} />
        </Labeled>
        <Labeled label="Tie-break priority (1–50)" hint={TIE_BREAK_HELP}>
          <input type="number" min={1} max={50} className={field} style={fieldStyle} value={priority} onChange={(e) => setPriority(Number(e.target.value))} />
        </Labeled>
        {!isNewznab && (
          <Labeled label="Min seeders (0 = off)">
            <input type="number" min={0} className={field} style={fieldStyle} value={minSeeders} onChange={(e) => setMinSeeders(Math.max(0, Number(e.target.value)))} />
          </Labeled>
        )}
        {isTL ? (
          <>
            <Labeled label="Username">
              <input className={field} style={fieldStyle} value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="off" />
            </Labeled>
            <Labeled label="Password (blank = keep)">
              <input type="password" className={field} style={fieldStyle} value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="new-password" />
            </Labeled>
          </>
        ) : is1337 ? (
          <Labeled label="Site URL (optional mirror)" span2>
            <input className={field} style={fieldStyle} value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://1337x.to" />
          </Labeled>
        ) : isMAM ? (
          <Labeled label="mam_id session (blank = keep)" span2>
            <input className={field} style={fieldStyle} value={apiKey} onChange={(e) => setApiKey(e.target.value)} placeholder="paste a fresh mam_id to replace the stored session" autoComplete="off" />
          </Labeled>
        ) : managed ? null : (
          <>
            <Labeled label="API URL" span2>
              <input className={field} style={fieldStyle} value={url} onChange={(e) => setUrl(e.target.value)} required />
            </Labeled>
            <Labeled label="API key (blank = keep)" hint={keyMoved ? "New address: enter its API key. A saved key is only sent to the address it was saved for." : undefined}>
              <input className={field} style={fieldStyle} value={apiKey} onChange={(e) => setApiKey(e.target.value)} placeholder={keyMoved ? "enter the key for the new address" : "leave blank to keep current"} />
            </Labeled>
          </>
        )}
      </div>

      {/* Nothing from Usenet seeds: there are no seed rules to set. */}
      {!isNewznab && <SeedingRules enabled={seedEnabled} mode={seedMode} ratio={seedRatio} time={seedTime} unit={seedUnit} onEnabled={setSeedEnabled} onMode={setSeedMode} onRatio={setSeedRatio} onTime={setSeedTime} onUnit={setSeedUnit} />}

      {hasCategories && <SearchCategories idx={idx} state={cats} onChange={setCats} />}

      <label className="mt-3 flex items-center gap-2 text-base">
        <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
        Enabled
      </label>
      <TestSettings body={() => ({ ...body(), id: idx.id })} />
      {error && <div className="mt-2 text-sm" style={{ color: "var(--reject-text)" }}>{error}</div>}
      <button
        type="submit"
        disabled={saving}
        className="mt-3 rounded-lg px-4 py-2 text-base font-semibold"
        style={{ background: "linear-gradient(150deg, var(--accent), var(--accent-deep))", color: "var(--accent-ink)", opacity: saving ? 0.6 : 1 }}
      >
        {saving ? "Saving…" : "Save changes"}
      </button>
    </form>
  );
}

function Segmented<T extends string>({ value, options, onChange }: { value: T; options: { v: T; l: string }[]; onChange: (v: T) => void }) {
  return (
    <div className="inline-flex rounded-lg p-0.5" style={{ background: "var(--panel-2)", border: "1px solid var(--line)" }}>
      {options.map((o) => (
        <button key={o.v} type="button" onClick={() => onChange(o.v)} className="rounded-md px-3 py-1 text-sm font-semibold transition-colors" style={{ background: value === o.v ? "var(--accent)" : "transparent", color: value === o.v ? "var(--accent-ink)" : "var(--ink-faint)" }}>
          {o.l}
        </button>
      ))}
    </div>
  );
}

// SeedMode is what an indexer seeds to: the global seed goal (Settings → Downloads), a goal
// of its own, or forever. "Use the global default" is its own choice, never a reading of
// 0/0: an indexer at 0/0 is one its owner set to seed forever.
export type SeedMode = "global" | "own" | "forever";

// seedModeOf is the mode an indexer's saved settings are in.
export function seedModeOf(idx: Pick<Indexer, "seed_use_global" | "seed_ratio" | "seed_hours">): SeedMode {
  if (idx.seed_use_global) return "global";
  return (idx.seed_ratio ?? 0) > 0 || (idx.seed_hours ?? 0) > 0 ? "own" : "forever";
}

// seedBody is the seed part of an indexer's save for a mode: only an own goal sends its
// numbers, and only "global" turns the global goal on.
export function seedBody(enabled: boolean, mode: SeedMode, ratio: number, hours: number): Pick<NewIndexer, "seed_enabled" | "seed_ratio" | "seed_hours" | "seed_use_global"> {
  const own = enabled && mode === "own";
  return { seed_enabled: enabled, seed_use_global: enabled && mode === "global", seed_ratio: own ? ratio : 0, seed_hours: own ? hours : 0 };
}

// globalGoalText is the global goal as the indexer form names it: "ratio 2 or 14 days",
// or what a torrent on it gets while none is set.
export function globalGoalText(global: { ratio: number; hours: number } | null): string {
  if (!global) return "set in Settings → Downloads";
  if (global.ratio > 0 || global.hours > 0) return describeGoal(global.ratio, global.hours);
  return "none set yet — the standard 14 days until one is";
}

export function SeedingRules({ enabled, mode, ratio, time, unit, creating, onEnabled, onMode, onRatio, onTime, onUnit }: {
  enabled: boolean; mode: SeedMode; ratio: number; time: number; unit: "hours" | "days";
  /** A new indexer: "seed forever" isn't offered (a new one always gets a goal). */
  creating?: boolean;
  onEnabled: (v: boolean) => void; onMode: (v: SeedMode) => void; onRatio: (v: number) => void; onTime: (v: number) => void; onUnit: (v: "hours" | "days") => void;
}) {
  const timeId = useId();
  const shared = useOptionalSettings();
  const global = globalGoalText(shared ? { ratio: shared.downloads_seed_ratio ?? 0, hours: shared.downloads_seed_hours ?? 0 } : null);
  const modes: { v: SeedMode; l: string }[] = [{ v: "global", l: "Global default" }, { v: "own", l: "Own goal" }];
  if (!creating || mode === "forever") modes.push({ v: "forever", l: "Seed forever" });
  return (
    <div className="mt-3 rounded-lg p-3" style={{ background: "var(--panel)", border: "1px solid var(--line)" }}>
      <div className="flex items-center justify-between">
        <div>
          <div className="text-base font-semibold">Seed rules</div>
          <div className="text-xs text-ink-faint">{enabled ? "Keep seeding until a ratio or time limit" : "Off — remove the download as soon as it's imported"}</div>
        </div>
        <Switch size="sm" checked={enabled} onChange={onEnabled} label="Seed rules" />
      </div>
      {enabled && (
        <>
          <div className="mt-3" role="group" aria-label="Seed to">
            <Segmented value={mode} options={modes} onChange={onMode} />
          </div>
          {mode === "global" && <p className="mt-2 text-xs text-ink-dim" data-testid="seed-mode-note">Uses the global default ({global}). A change to it reaches torrents already seeding from this indexer.</p>}
          {mode === "forever" && <p className="mt-2 text-xs text-ink-dim" data-testid="seed-mode-note">Seeds until you remove it. The global default never applies.</p>}
          {mode === "own" && (
            <>
              <div className="mt-3 grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Labeled label="Seed ratio (0 = none)">
                  <input type="number" min={0} max={100} step={0.1} className={field} style={fieldStyle} value={ratio} onChange={(e) => onRatio(Math.min(100, Math.max(0, Number(e.target.value))))} placeholder="e.g. 2.5" />
                </Labeled>
                <Labeled label="Or after time (0 = none)" controlId={timeId}>
                  <div className="flex items-center gap-2">
                    <input id={timeId} type="number" min={0} className={field} style={fieldStyle} value={time} onChange={(e) => onTime(Math.max(0, Number(e.target.value)))} />
                    <Segmented value={unit} options={[{ v: "hours", l: "Hours" }, { v: "days", l: "Days" }]} onChange={onUnit} />
                  </div>
                </Labeled>
              </div>
              <p className="mt-2 text-xs text-ink-faint">Removed when either limit is hit, so a ratio can end the seed before the time. For a tracker's minimum seeding time, set the time alone. The library keeps its own copy, so removing the torrent never touches your media.</p>
            </>
          )}
        </>
      )}
    </div>
  );
}

// Labeled is ui/Field in the editors' two-column grid: span2 takes both columns.
export function Labeled({ label, hint, span2, controlId, children }: { label: string; hint?: string; span2?: boolean; controlId?: string; children: React.ReactNode }) {
  return <Field label={label} hint={hint} controlId={controlId} className={span2 ? "sm:col-span-2" : ""}>{children}</Field>;
}

export const MEDIA_TYPES = [
  { key: "movie", label: "Movies" },
  { key: "series", label: "TV" },
  { key: "book", label: "Books" },
  { key: "music", label: "Music" },
] as const;
export const ALL_MEDIA = MEDIA_TYPES.map((m) => m.key as string);

// indexerBody is an indexer's saved settings as a PUT body, with what changes swapped in.
// Its key and password go back blank, which keeps the stored ones.
export function indexerBody(idx: Indexer, change: Partial<NewIndexer>): NewIndexer {
  return {
    name: idx.name,
    kind: idx.kind,
    url: idx.url,
    username: idx.username,
    categories: idx.categories,
    media_types: idx.media_types,
    priority: idx.priority,
    min_seeders: idx.min_seeders,
    seed_enabled: idx.seed_enabled,
    seed_ratio: idx.seed_ratio,
    seed_hours: idx.seed_hours,
    seed_use_global: idx.seed_use_global ?? false,
    enabled: idx.enabled,
    ...change,
  };
}

// MediaPills scopes an indexer to specific areas. A lit pill means "searched for
// this area": an unscoped indexer (empty media_types) is used for everything, so
// every pill is lit. Clicking a lit pill excludes that area; lighting them all
// again stores [] ("all areas"). The last lit pill can't be turned off — that
// would be an indexer used for nothing, which is what disabling it is for.
function MediaPills({ idx, onChange }: { idx: Indexer; onChange: () => void | Promise<void> }) {
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // The optimistic choice while a save is out; null = show what the server has.
  const [pending, setPending] = useState<string[] | null>(null);
  const scoped = Boolean(idx.media_types && idx.media_types.length > 0);
  const saved = scoped ? ALL_MEDIA.filter((k) => (idx.media_types as string[]).includes(k)) : ALL_MEDIA;
  const lit = pending ?? saved;
  const allLit = lit.length === ALL_MEDIA.length;

  const toggle = async (key: string) => {
    if (lit.includes(key) && lit.length === 1) {
      setError("An indexer has to search for something. Disable the indexer instead.");
      return;
    }
    const next = lit.includes(key) ? lit.filter((k) => k !== key) : [...lit, key];
    const ordered = ALL_MEDIA.filter((k) => next.includes(k));
    const media_types = ordered.length === ALL_MEDIA.length ? [] : ordered; // every area = unscoped
    setPending(ordered);
    setError(null);
    setSaving(true);
    try {
      await indexerApi.updateIndexer(idx.id, indexerBody(idx, { media_types }));
      await onChange();
    } catch (e) {
      setError(`Couldn't save: ${(e as Error).message}`);
    } finally {
      // Back to the server's answer: the refreshed row after a save, the old one after a failure.
      setPending(null);
      setSaving(false);
    }
  };

  return (
    <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
      <span className="font-mono text-2xs font-bold uppercase tracking-[0.1em] text-ink-faint">Used for</span>
      {MEDIA_TYPES.map((m) => {
        const active = lit.includes(m.key);
        return (
          <button
            key={m.key}
            type="button"
            disabled={saving}
            aria-pressed={active}
            title={active ? `Stop using it for ${m.label}` : `Use it for ${m.label} too`}
            onClick={() => toggle(m.key)}
            className="rounded-full px-2.5 py-0.5 text-xs font-semibold transition-colors disabled:opacity-50"
            style={{
              border: `1px solid ${active ? "var(--accent)" : "var(--line)"}`,
              background: active ? "var(--accent-soft)" : "var(--panel-2)",
              color: active ? "var(--accent-text)" : "var(--ink-faint)",
            }}
          >
            {m.label}
          </button>
        );
      })}
      {allLit && <span className="text-xs text-ink-faint">· all areas</span>}
      {error && <span role="alert" className="basis-full text-xs" style={{ color: "var(--reject-text)" }}>{error}</span>}
    </div>
  );
}
