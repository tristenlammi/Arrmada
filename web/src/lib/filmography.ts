// A person's filmography on their Discover page (#142): every credit TMDB lists, which for
// a busy actor runs to hundreds, so the page shows a first screenful and the rest behind
// "Show all".

// FILMOGRAPHY_FIRST is how many filmography cards show before "Show all".
export const FILMOGRAPHY_FIRST = 60;

// sortByDate orders a filmography newest first by release date (the year when that's all
// there is); undated credits go last, keeping the server's popularity order among ties.
export function sortByDate<T extends { release_date?: string; year: number }>(credits: T[]): T[] {
  const key = (c: T) => c.release_date || (c.year ? `${c.year}` : "");
  return [...credits].sort((a, b) => {
    const ka = key(a), kb = key(b);
    if (!ka || !kb) return ka ? -1 : kb ? 1 : 0;
    return kb.localeCompare(ka);
  });
}
