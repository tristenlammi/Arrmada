import { useState } from "react";
import { type Indexer, type IndexerCategories, type IndexerCategoryOption, type SearchCategoryChoice } from "../../lib/api";
import { indexerApi } from "../../lib/indexerApi";
import { useQuery } from "../../lib/query";

// The indexer editor's "Search categories" (issue #139): for each kind of search the
// indexer is used for, which of its categories are asked. Automatic (the default) asks the
// kind's standard category, its subcategories and the indexer's own categories whose names
// say they hold it; Choose asks exactly the ticked ones; Every category sends no filter.

export type CategoryMode = "auto" | "choose" | "every";
export type CategoryKind = "movie" | "series" | "book" | "music";

export const CATEGORY_KINDS: { key: CategoryKind; label: string }[] = [
  { key: "movie", label: "Movies" },
  { key: "series", label: "TV" },
  { key: "book", label: "Books" },
  { key: "music", label: "Music" },
];

/** The picker's state: a mode per kind, and the ticked categories kept even while on another mode. */
export interface CategoryState {
  mode: Record<CategoryKind, CategoryMode>;
  picks: Record<CategoryKind, number[]>;
}

/** categoryState reads an indexer's saved choice into the picker's state. */
export function categoryState(saved: SearchCategoryChoice | undefined): CategoryState {
  const mode = {} as Record<CategoryKind, CategoryMode>;
  const picks = {} as Record<CategoryKind, number[]>;
  for (const { key } of CATEGORY_KINDS) {
    const v = saved?.[key];
    mode[key] = v === undefined || v === null ? "auto" : v.length === 0 ? "every" : "choose";
    picks[key] = v ?? [];
  }
  return { mode, picks };
}

/**
 * categoryChoice is the state as the indexer's search_categories. Choose with nothing
 * ticked saves as Automatic: an empty list would mean every category.
 */
export function categoryChoice(s: CategoryState): SearchCategoryChoice {
  const out: SearchCategoryChoice = {};
  for (const { key } of CATEGORY_KINDS) {
    if (s.mode[key] === "every") out[key] = [];
    else if (s.mode[key] === "choose" && s.picks[key].length > 0) out[key] = [...s.picks[key]].sort((a, b) => a - b);
  }
  return out;
}

const MODES: { v: CategoryMode; l: string }[] = [
  { v: "auto", l: "Automatic" },
  { v: "choose", l: "Choose" },
  { v: "every", l: "Every category" },
];

function nameOf(o: IndexerCategoryOption | undefined, id: number): string {
  return o?.name ? o.name : `Category ${id}`;
}

// listNames is "Movies (2000), Movies/HD (2040) and 4 more".
function listNames(ids: number[], byId: Map<number, IndexerCategoryOption>, max = 6): string {
  const shown = ids.slice(0, max).map((id) => `${nameOf(byId.get(id), id)} (${id})`);
  const rest = ids.length - shown.length;
  return rest > 0 ? `${shown.join(", ")} and ${rest} more` : shown.join(", ");
}

export function SearchCategories({ idx, state, onChange }: { idx: Indexer; state: CategoryState; onChange: (s: CategoryState) => void }) {
  const q = useQuery<IndexerCategories>(`indexer-categories-${idx.id}`, () => indexerApi.indexerCategories(idx.id), { staleMs: 0 });
  const [reading, setReading] = useState(false);
  const [readError, setReadError] = useState<string | null>(null);
  const data = q.data;
  const kinds = idx.media_types && idx.media_types.length > 0 ? CATEGORY_KINDS.filter((k) => idx.media_types!.includes(k.key)) : CATEGORY_KINDS;
  const byId = new Map((data?.categories ?? []).map((c) => [c.id, c]));

  // Reading again is a Test of the saved indexer: a pass stores what it supports.
  const readAgain = async () => {
    setReading(true);
    setReadError(null);
    try {
      const r = await indexerApi.testIndexer(idx.id);
      if (!r.ok) setReadError(r.error ?? "The indexer didn't answer");
      await q.refetch();
    } catch (e) {
      setReadError((e as Error).message);
    } finally {
      setReading(false);
    }
  };

  const setMode = (kind: CategoryKind, mode: CategoryMode) => {
    const picks = { ...state.picks };
    // Choosing starts from what Automatic asks, so a tweak is one tick away.
    if (mode === "choose" && picks[kind].length === 0) picks[kind] = [...(data?.automatic[kind] ?? [])];
    onChange({ mode: { ...state.mode, [kind]: mode }, picks });
  };
  const toggle = (kind: CategoryKind, id: number) => {
    const cur = state.picks[kind];
    const next = cur.includes(id) ? cur.filter((x) => x !== id) : [...cur, id];
    onChange({ ...state, picks: { ...state.picks, [kind]: next } });
  };

  return (
    <section aria-label="Search categories" className="mt-3 rounded-lg p-3" style={{ background: "var(--panel)", border: "1px solid var(--line)" }}>
      <div className="text-base font-semibold">Search categories</div>
      <p className="mb-0 mt-1 text-xs text-ink-faint">
        Which of this indexer's categories each search asks for. Automatic asks the standard category for that kind of search, all of its subcategories, and the indexer's own categories whose names say they hold it (such as "Movies-DE" or "Filme"). Choose to pick them yourself.
      </p>
      {data && !data.default_categories_on && (
        <p className="mb-0 mt-2 text-xs text-ink-dim" data-testid="categories-setting-off">
          "Search the usual categories" is off in Settings → Downloads, so Automatic asks every category right now. Chosen categories still apply.
        </p>
      )}
      {data?.legacy && data.legacy.length > 0 && (
        <p className="mb-0 mt-2 text-xs text-ink-dim">
          Set for every kind of search (an older setting): {listNames(data.legacy, byId)}. Kinds on Automatic still use it.
        </p>
      )}
      <div className="mt-2 flex flex-wrap items-center gap-2 text-xs text-ink-faint" data-testid="categories-read">
        {q.loading && !data ? (
          <span>Reading its categories…</span>
        ) : q.error && !data ? (
          <span style={{ color: "var(--reject-text)" }}>Couldn't load its categories: {q.error.message}</span>
        ) : !data?.read ? (
          <span>Its categories haven't been read yet. Until they are, Automatic asks every category.</span>
        ) : !data.names_read ? (
          <span>Read before category names were kept: read them again to see its own categories by name.</span>
        ) : (
          <span>{data.categories.length} categories{data.read_at ? `, read ${new Date(data.read_at).toLocaleDateString(undefined, { day: "numeric", month: "short" })}` : ""}.</span>
        )}
        <button type="button" onClick={() => void readAgain()} disabled={reading} className="rounded-md px-2 py-0.5 text-xs" style={{ border: "1px solid var(--line)", color: "var(--ink-dim)" }}>
          {reading ? "Reading…" : data?.read ? "Read them again" : "Read them now"}
        </button>
        {readError && <span role="alert" style={{ color: "var(--reject-text)" }}>{readError}</span>}
      </div>

      {kinds.map((k) => {
        const mode = state.mode[k.key];
        const auto = data?.automatic[k.key] ?? [];
        return (
          <div key={k.key} role="group" aria-label={`${k.label} categories`} className="mt-3 border-t pt-3" style={{ borderColor: "var(--line)" }}>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-sm font-semibold">{k.label}</span>
              <div className="inline-flex rounded-lg p-0.5" style={{ background: "var(--panel-2)", border: "1px solid var(--line)" }}>
                {MODES.map((m) => (
                  <button
                    key={m.v}
                    type="button"
                    aria-pressed={mode === m.v}
                    onClick={() => setMode(k.key, m.v)}
                    className="rounded-md px-2.5 py-0.5 text-xs font-semibold"
                    style={{ background: mode === m.v ? "var(--accent)" : "transparent", color: mode === m.v ? "var(--accent-ink)" : "var(--ink-faint)" }}
                  >
                    {m.l}
                  </button>
                ))}
              </div>
            </div>
            {mode === "auto" && (
              <p className="mb-0 mt-1.5 text-xs text-ink-dim" data-testid={`categories-auto-${k.key}`}>
                {data?.legacy && data.legacy.length > 0
                  ? "Asks the older list above."
                  : !data?.read || !data.default_categories_on
                  ? "Asks every category."
                  : auto.length > 0
                    ? `Asks ${listNames(auto, byId)}.`
                    : "It lists none of these, so every category is asked."}
              </p>
            )}
            {mode === "every" && <p className="mb-0 mt-1.5 text-xs text-ink-dim">Asks every category: no filter, whatever the indexer files releases under.</p>}
            {mode === "choose" && (
              <>
                {(data?.categories.length ?? 0) === 0 ? (
                  <p className="mb-0 mt-1.5 text-xs text-ink-dim">No categories to choose from until they've been read.</p>
                ) : (
                  <ul aria-label={`${k.label}: categories to ask`} className="m-0 mt-1.5 max-h-56 list-none overflow-y-auto rounded-md p-1.5" style={{ background: "var(--panel-2)", border: "1px solid var(--line)" }}>
                    {data!.categories.map((c) => (
                      <li key={c.id} style={{ paddingLeft: c.parent ? 18 : 0 }}>
                        <label className="flex items-center gap-2 py-0.5 text-sm">
                          <input type="checkbox" checked={state.picks[k.key].includes(c.id)} onChange={() => toggle(k.key, c.id)} />
                          <span>{nameOf(c, c.id)}</span>
                          <span className="font-mono text-2xs text-ink-faint">{c.id}</span>
                          {c.kinds?.includes(k.key) && <span className="text-2xs text-ink-faint">· Automatic</span>}
                        </label>
                      </li>
                    ))}
                  </ul>
                )}
                {state.picks[k.key].some((id) => data?.read && !byId.has(id)) && (
                  <p className="mb-0 mt-1.5 text-xs text-ink-dim">
                    Some chosen categories aren't offered any more ({state.picks[k.key].filter((id) => !byId.has(id)).join(", ")}); searches leave them out.
                  </p>
                )}
                {state.picks[k.key].length === 0 && <p className="mb-0 mt-1.5 text-xs" style={{ color: "var(--avoid-text)" }}>Nothing ticked: it saves as Automatic.</p>}
              </>
            )}
          </div>
        );
      })}
    </section>
  );
}
