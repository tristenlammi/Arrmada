import { useState } from "react";
import { DEBRID_POLICY_HINT, DEBRID_POLICY_LABEL, debridActive, debridApi, type DebridPolicy } from "../lib/debridApi";
import { isAdmin, useMe } from "../lib/me";
import { setQueryData, useQuery } from "../lib/query";

// A quality profile's TorBox policy for requests: Prefer cached (the default), Best only
// or Never. Saved as soon as it's changed. Only while TorBox is on or paused, and only for
// admins; off, nothing renders and nothing is fetched.

const KEY = "debrid.policies";
const POLICIES: DebridPolicy[] = ["prefer", "best", "never"];

export function DebridPolicySelect({ profile, className }: { profile: string; className?: string }) {
  const { debrid, user } = useMe();
  const on = debridActive(debrid) && isAdmin(user) && profile !== "";
  const q = useQuery(KEY, debridApi.policies, { enabled: on, staleMs: 60_000 });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  if (!on || !q.data) return null;
  const value: DebridPolicy = q.data.policies?.[profile] ?? q.data.default;
  const change = async (next: DebridPolicy) => {
    setBusy(true);
    setError(null);
    try {
      setQueryData(KEY, await debridApi.setPolicy(profile, next));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className={className} data-testid="debrid-policy">
      <label className="flex flex-wrap items-center gap-2 text-sm text-ink-dim">
        TorBox
        <select value={value} disabled={busy} onChange={(e) => void change(e.target.value as DebridPolicy)} aria-label="TorBox policy"
          className="rounded-lg px-2 py-1 text-sm" style={{ background: "var(--panel-2)", border: "1px solid var(--line)", color: "var(--ink)" }}>
          {POLICIES.map((p) => <option key={p} value={p}>{DEBRID_POLICY_LABEL[p]}</option>)}
        </select>
      </label>
      <p className="m-0 mt-1 text-xs text-ink-faint">{DEBRID_POLICY_HINT[value]} Shows only take whole seasons from TorBox. Saved at once.</p>
      {error && <p role="alert" className="m-0 mt-1 text-xs" style={{ color: "var(--reject-text)" }}>{error}</p>}
    </div>
  );
}
