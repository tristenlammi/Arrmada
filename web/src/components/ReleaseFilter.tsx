import type { RankedRelease } from "../lib/api";

// matchesWords: every word typed is somewhere in the release's name, summary or indexer,
// so "flux 2160p" finds FLUX's 4K release. Dots, dashes and underscores count as spaces.
export function matchesWords(rel: Pick<RankedRelease, "title" | "summary" | "indexer" | "narrator" | "author" | "format">, words: string): boolean {
  const flat = (s: string) => s.toLowerCase().replace(/[._\-[\]()]+/g, " ");
  const want = flat(words).split(/\s+/).filter(Boolean);
  if (want.length === 0) return true;
  const hay = flat([rel.title, rel.summary, rel.indexer, rel.narrator, rel.author, rel.format].filter(Boolean).join(" "));
  return want.every((w) => hay.includes(w));
}

/** The box above a release search's results that narrows them as you type. */
export function ReleaseFilter({ value, onChange, placeholder = "Filter these results: a release group, codec, language…" }: { value: string; onChange: (v: string) => void; placeholder?: string }) {
  return (
    <input
      type="search" value={value} onChange={(e) => onChange(e.target.value)}
      aria-label="Filter these results" placeholder={placeholder}
      className="w-full rounded-lg px-3 py-1.5 text-base"
      style={{ background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" }}
    />
  );
}
